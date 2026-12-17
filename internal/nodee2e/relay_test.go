package nodee2e

import (
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/nodeauth"
	"github.com/Silo-Server/silo-server/internal/nodecontrol"
	"github.com/Silo-Server/silo-server/internal/playback"
)

// playHLS fetches a session's playlist and every segment it lists from base,
// and requires the worker's bytes: the stand-in FFmpeg writes seg_N.m4s as
// "segN".
func playHLS(t *testing.T, base string, authorize func(*http.Request)) {
	t.Helper()
	get := func(url string) (int, []byte) {
		req := newRequest(t, http.MethodGet, url, nil)
		if authorize != nil {
			authorize(req)
		}
		status, _, body := do(t, req)
		return status, body
	}
	status, playlist := get(base + "/master.m3u8")
	if status != http.StatusOK || !strings.HasPrefix(string(playlist), "#EXTM3U") {
		t.Fatalf("playlist %s = %d %s", base, status, playlist)
	}
	entries := playlistEntries(string(playlist))
	if len(entries) == 0 {
		t.Fatalf("playlist lists no segments:\n%s", playlist)
	}
	for _, entry := range entries {
		status, segment := get(segmentURL(base, entry))
		if name := entry[strings.LastIndex(entry, "/")+1:]; status != http.StatusOK || string(segment) != strings.TrimSuffix(strings.ReplaceAll(name, "_", ""), ".m4s") {
			t.Fatalf("segment %s = %d %q", entry, status, segment)
		}
	}
}

// A key-only proxy relays HLS from the worker under relay permits the core
// issues over POST self/proxy/relay-permits, and across a worker restart:
//
//   - the playlist and segments of a /stream/v3 session and of a token-route
//     session reach the client byte for byte through the worker, every
//     request signed under one permit per transport (manifest, segment and
//     acknowledgement), which the worker accepts: it answers none with 401;
//   - a permit for one transport signs nothing else: the signer refuses a
//     request for the other transport, the worker answers 401 without a
//     signature, and the core issues a proxy no permit for a token bound to
//     its sibling (the worker's own scope check is transcodenode's test);
//   - a restarted worker holds no session; the next playlist request has it
//     rebuild the transport from the core (resolve), with the client's token
//     on the token route and the forward token of the core's relay answer on
//     the grant route, since a key-only proxy mints none.
//
// The permit's refresh at half its lifetime and the bounded re-minting after
// a node's 401 run on the relay's own clock and are covered where it is
// defined (corebackend's relay tests).
func TestKeyOnlyWorkerRelayAndRestart(t *testing.T) {
	c := newCluster(t, clusterOptions{})
	p := c.startProxy(t)
	sibling := c.startProxyAs(t, otherProxyID, 0)
	access := c.accessToken(userID, defaultLogin)
	withAccess := func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+access) }

	const grantSession, grantTransport = "relay-grant", "relay-grant-transport"
	const tokenSession, tokenTransport = "relay-token", "relay-token-transport"
	grantCard := c.hlsCard(grantSession, grantTransport, proxyID)
	tokenCard := c.hlsCard(tokenSession, tokenTransport, proxyID)
	c.putGrant(grantCard)
	// The complete recipes the core's playback API stores at plan time. The
	// grant and the token name the transport and its route only, so a node
	// that lost a session rebuilds it from the stored recipe.
	for transport, card := range map[string]playback.RecipeCard{grantTransport: grantCard, tokenTransport: tokenCard} {
		card.SourceVideoCodec, card.TargetCodecVideo, card.TargetCodecAudio, card.SegmentDuration = "h264", "h264", "aac", 2
		if err := c.recipes.Put(t.Context(), transport, card); err != nil {
			t.Fatal(err)
		}
		c.startTranscode(t, transport, card.SessionID)
	}
	token := c.mintToken(tokenCard.ToClaims(), time.Hour)
	grantBase := p.url() + "/stream/v3/" + grantSession
	tokenBase := p.url() + "/stream/transcode/" + token

	permits := c.calls.count(nodecontrol.PathProxyRelayPermits)
	playHLS(t, grantBase, withAccess)
	playHLS(t, tokenBase, nil)
	if got := c.calls.count(nodecontrol.PathProxyRelayPermits) - permits; got != 2 {
		t.Fatalf("two transports took %d relay permits, want one each", got)
	}
	waitFor(t, "a segment acknowledgement to reach the worker", func() bool { return len(c.worker.answers(http.MethodPost, "/downloaded")) > 0 })
	for _, route := range []struct{ method, suffix string }{
		{http.MethodGet, "/master.m3u8"}, {http.MethodGet, ".m4s"}, {http.MethodPost, "/downloaded"},
	} {
		if statuses := c.worker.answers(route.method, route.suffix); len(statuses) == 0 || slices.ContainsFunc(statuses, func(status int) bool { return status >= http.StatusBadRequest }) {
			t.Fatalf("the worker answered %s %s with %v, want every relay accepted", route.method, route.suffix, statuses)
		}
	}

	// A permit is for one transport on one node.
	answer, err := p.client.RelayPermit(t.Context(), nodecontrol.RelayPermitRequest{TransportID: tokenTransport, PlaybackSessionID: tokenSession, StreamToken: token})
	if err != nil {
		t.Fatalf("a permit for the proxy's own token: %v", err)
	}
	signingKey, err := nodeauth.UnwrapRelayKey(p.key, answer.Permit, answer.WrappedKey)
	if err != nil {
		t.Fatal(err)
	}
	own := newRequest(t, http.MethodGet, c.worker.url()+"/transcode/"+tokenTransport+"/master.m3u8", nil)
	if err := nodeauth.SignRelay(own, c.worker.url(), answer.Permit, signingKey); err != nil {
		t.Fatal(err)
	}
	if status, _, body := do(t, own); status != http.StatusOK {
		t.Errorf("the worker answered its permit's own transport with %d %s", status, body)
	}
	other := newRequest(t, http.MethodGet, c.worker.url()+"/transcode/"+grantTransport+"/master.m3u8", nil)
	if err := nodeauth.SignRelay(other, c.worker.url(), answer.Permit, signingKey); !errors.Is(err, nodeauth.ErrRelayScope) {
		t.Errorf("signing a request for %s under %s's permit: %v, want a scope refusal", grantTransport, tokenTransport, err)
	}
	// Unsigned, as a proxy with no credential for it would send it.
	if status, _, _ := do(t, other); status != http.StatusUnauthorized {
		t.Errorf("the worker answered an unsigned relay with %d, want 401", status)
	}
	if _, err := sibling.client.RelayPermit(t.Context(), nodecontrol.RelayPermitRequest{TransportID: tokenTransport, PlaybackSessionID: tokenSession, StreamToken: token}); nodecontrol.Status(err) != http.StatusForbidden {
		t.Errorf("a permit for a token bound to another proxy: %v, want 403", err)
	}
	if status, _, _ := do(t, newRequest(t, http.MethodGet, sibling.url()+"/stream/transcode/"+token+"/master.m3u8", nil)); status == http.StatusOK {
		t.Error("the sibling relayed a session routed through another proxy")
	}

	// The worker restarts and holds nothing; both sessions come back.
	resolves := c.calls.count(nodecontrol.PathResolve)
	c.restartWorker(t)
	playHLS(t, grantBase, withAccess)
	playHLS(t, tokenBase, nil)
	if got := c.calls.count(nodecontrol.PathResolve) - resolves; got < 2 {
		t.Fatalf("the restarted worker asked the core to resolve %d transports, want both", got)
	}
}

// TestWorkerMoveReplacesPermit must show a store-backed transport following
// its authoritative executor when the worker it ran on stops answering:
//
//   - a second worker row and process join the cluster;
//   - the first worker is stopped mid-session; the proxy's relay fails to
//     connect, asks the core for a permit naming failed_nodes, and the core
//     moves the transport (its recipe's executor) and answers a permit for
//     the second worker;
//   - the old permit is not reused for the new node (nid differs), and the
//     client's playlist and next segment are served from the second worker
//     without the client seeing an error beyond one retry;
//   - a transport that is not store-backed is not followed.
func TestWorkerMoveReplacesPermit(t *testing.T) {
	t.Skip("needs a second worker and a mover in the fixture: the core side that answers a transcode move request (jellycompat's HandleTranscodeMoveRequest) by starting the transport on another node and rewriting its recipe")
}
