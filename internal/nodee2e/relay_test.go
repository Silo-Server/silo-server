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
	// The grant and the token name the transport and its route only, so a
	// node that lost a session rebuilds it from the stored recipe.
	grantCard := c.storedHLS(t, grantSession, grantTransport)
	tokenCard := c.storedHLS(t, tokenSession, tokenTransport)
	c.putGrant(grantCard)
	c.startTranscode(t, grantTransport, grantSession)
	c.startTranscode(t, tokenTransport, tokenSession)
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
	own := newRequest(t, http.MethodGet, c.worker.url()+"/transcode/"+tokenTransport+"/master.m3u8", nil)
	if err := signRelayed(t, own, c.worker.url(), p.key, answer.Permit, answer.WrappedKey); err != nil {
		t.Fatal(err)
	}
	if status, _, body := do(t, own); status != http.StatusOK {
		t.Errorf("the worker answered its permit's own transport with %d %s", status, body)
	}
	other := newRequest(t, http.MethodGet, c.worker.url()+"/transcode/"+grantTransport+"/master.m3u8", nil)
	if err := signRelayed(t, other, c.worker.url(), p.key, answer.Permit, answer.WrappedKey); !errors.Is(err, nodeauth.ErrRelayScope) {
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

// secondWorkerID is the row of the transcode node a transport moves to.
const secondWorkerID = 8

// storedHLS writes the complete recipe of an HLS transport to the recipe
// store, as the core's playback API does at plan time, and returns the
// identity-only card a grant or a token carries for it. Such a transport is
// store-backed: its record, not its token, says which node it runs on.
func (c *cluster) storedHLS(t *testing.T, sessionID, transportID string) playback.RecipeCard {
	t.Helper()
	card := c.hlsCard(sessionID, transportID, proxyID)
	stored := card
	stored.SourceVideoCodec, stored.TargetCodecVideo, stored.TargetCodecAudio, stored.SegmentDuration = "h264", "h264", "aac", 2
	if err := c.recipes.Put(t.Context(), transportID, stored); err != nil {
		t.Fatal(err)
	}
	return card
}

// A store-backed transport follows its executor when the node it ran on
// stops answering, and its permit with it:
//
//   - a second transcode node joins the cluster; the first one's listener
//     closes mid-session, so the proxy's relay cannot connect;
//   - the proxy asks the core for a permit naming the node it could not
//     reach, the core has the transport moved and answers a permit for the
//     second node: another node id, so the first node's permit signs nothing
//     there;
//   - the client's same URL is served from the second node, playlist and
//     segments, with no error in between;
//   - a transport whose token carries its whole recipe is not store-backed
//     and is not followed: its relay fails and nothing is moved.
func TestWorkerMoveReplacesPermit(t *testing.T) {
	c := newCluster(t, clusterOptions{})
	p := c.startProxy(t)
	second := c.addWorker(t, secondWorkerID)

	const session, transport = "move-play", "move-transport"
	card := c.storedHLS(t, session, transport)
	c.startTranscode(t, transport, session)
	token := c.mintToken(card.ToClaims(), time.Hour)
	base := p.url() + "/stream/transcode/" + token
	permit := func(failed ...string) *nodecontrol.RelayPermitResponse {
		t.Helper()
		answer, err := p.client.RelayPermit(t.Context(), nodecontrol.RelayPermitRequest{
			TransportID: transport, PlaybackSessionID: session, StreamToken: token, FailedNodes: failed,
		})
		if err != nil {
			t.Fatalf("relay permit (failed nodes %v): %v", failed, err)
		}
		return answer
	}

	playHLS(t, base, nil)
	before := permit()
	if before.NodeID != workerID || len(second.answers(http.MethodGet, "/master.m3u8")) != 0 {
		t.Fatalf("before the move the permit names node %d and the second node served %v", before.NodeID, second.answers(http.MethodGet, "/master.m3u8"))
	}

	// A token that carries its whole recipe names its node for good.
	fixed := c.hlsCard("move-fixed", "move-fixed-transport", proxyID)
	fixed.SourceVideoCodec, fixed.TargetCodecVideo, fixed.TargetCodecAudio, fixed.SegmentDuration = "h264", "h264", "aac", 2
	c.startTranscode(t, "move-fixed-transport", "move-fixed")
	fixedBase := p.url() + "/stream/transcode/" + c.mintToken(fixed.ToClaims(), time.Hour)
	playHLS(t, fixedBase, nil)

	// The first node goes away: nothing listens at its address.
	c.worker.stop()
	c.worker.http.Close()

	playHLS(t, base, nil)
	if moved := c.mover.requests(); len(moved) != 1 || moved[0].TransportID != transport {
		t.Fatalf("move requests = %+v, want one for %s", moved, transport)
	}
	if statuses := second.answers(http.MethodGet, "/master.m3u8"); len(statuses) == 0 || slices.Contains(statuses, http.StatusUnauthorized) {
		t.Fatalf("the second node answered the playlist with %v", statuses)
	}
	after := permit(c.worker.url())
	if after.NodeID != secondWorkerID || after.NodeURL != second.url() || after.Permit == before.Permit {
		t.Fatalf("after the move the permit names node %d at %s", after.NodeID, after.NodeURL)
	}
	// The first node's permit does not sign for the second.
	stale := newRequest(t, http.MethodGet, second.url()+"/transcode/"+transport+"/master.m3u8", nil)
	if err := signRelayed(t, stale, second.url(), p.key, before.Permit, before.WrappedKey); err != nil {
		t.Fatal(err)
	}
	if status, _, _ := do(t, stale); status != http.StatusUnauthorized {
		t.Fatalf("the second node answered the first node's permit with %d, want 401", status)
	}

	if status, _, _ := do(t, newRequest(t, http.MethodGet, fixedBase+"/master.m3u8", nil)); status != http.StatusBadGateway {
		t.Fatalf("a transport that is not store-backed = %d after its node went away, want 502", status)
	}
	if moved := c.mover.requests(); len(moved) != 1 {
		t.Fatalf("a transport that is not store-backed was moved: %+v", moved)
	}
}

// signRelayed signs req for the transcode node at nodeURL under permit, as
// the proxy that holds proxyKey would, whichever node the permit names.
func signRelayed(t *testing.T, req *http.Request, nodeURL, proxyKey, permit, wrappedKey string) error {
	t.Helper()
	signer, err := nodeauth.NewPermitSigner(proxyKey, proxyID, nodeauth.RelayCredential{NodeURL: nodeURL, Permit: permit, WrappedKey: wrappedKey})
	if err != nil {
		t.Fatal(err)
	}
	return signer.SignRequest(req, nodeauth.TargetTranscode, nodeURL)
}
