package nodee2e

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/nodecontrol"
	"github.com/Silo-Server/silo-server/internal/noderouting"
	"github.com/Silo-Server/silo-server/internal/playback"
)

// hlsCard is the grant the core writes for a /stream/v3 HLS transcode that
// runs on the worker under transportID and egresses through proxy egress.
func (c *cluster) hlsCard(sessionID, transportID string, egress int) playback.RecipeCard {
	return playback.RecipeCard{
		SessionID: sessionID, UserID: userID, ProfileID: profileID, MediaFileID: mediaFileID,
		PlayMethod: playback.PlayTranscode, InputPath: c.media,
		TranscodeNodeURL: c.worker.url(), TranscodeTransportID: transportID,
		RoutingWorkload: string(noderouting.WorkloadVideoTranscode), RoutingExecution: string(noderouting.ExecutionTranscode),
		RoutingExecutionNodeID: workerID,
		RoutingEgress:          string(noderouting.EgressProxy), RoutingEgressNodeID: egress,
	}
}

// playlistEntries is the URIs a media playlist lists, tags excepted.
func playlistEntries(playlist string) []string {
	var entries []string
	for line := range strings.SplitSeq(playlist, "\n") {
		if line = strings.TrimSpace(line); line != "" && !strings.HasPrefix(line, "#") {
			entries = append(entries, line)
		}
	}
	return entries
}

// segmentURL is where a viewer fetches entry, as its player resolves the
// playlist's relative URI against the playlist's own URL.
func segmentURL(base, entry string) string {
	if strings.HasPrefix(entry, "http://") || strings.HasPrefix(entry, "https://") {
		return entry
	}
	if strings.HasPrefix(entry, "/") {
		scheme, rest, _ := strings.Cut(base, "://")
		host, _, _ := strings.Cut(rest, "/")
		return scheme + "://" + host + entry
	}
	return base + "/" + entry
}

// A header-authenticated HLS session asks the core once: the playlist and
// every segment fetched within the grant's lifetime share one authorize
// decision, relayed to the worker under a relay permit, and the next
// request after the lifetime asks again.
func TestHeaderHLSUsesOneCachedAuthorization(t *testing.T) {
	c := newCluster(t, clusterOptions{})
	p := c.startProxy(t)
	const session, transport = "play-hls", "hls-transport"
	c.startTranscode(t, transport, session)
	c.putGrant(c.hlsCard(session, transport, proxyID))
	access := c.accessToken(userID, defaultLogin)
	base := p.url() + "/stream/v3/" + session

	before, permits := c.calls.count(nodecontrol.PathProxyAuthorize), c.calls.count(nodecontrol.PathProxyRelayPermits)
	status, _, body := do(t, grantRequest(t, http.MethodGet, base+"/master.m3u8", access))
	if status != http.StatusOK || !strings.HasPrefix(string(body), "#EXTM3U") {
		t.Fatalf("playlist = %d %s", status, body)
	}
	entries := playlistEntries(string(body))
	if len(entries) == 0 {
		t.Fatalf("playlist lists no segments:\n%s", body)
	}
	for _, entry := range entries {
		status, _, segment := do(t, grantRequest(t, http.MethodGet, segmentURL(base, entry), access))
		// The worker's segment, byte for byte: the stand-in FFmpeg writes
		// seg_N.m4s as "segN".
		if name := entry[strings.LastIndex(entry, "/")+1:]; status != http.StatusOK || string(segment) != strings.TrimSuffix(strings.ReplaceAll(name, "_", ""), ".m4s") {
			t.Fatalf("segment %s = %d %q", entry, status, segment)
		}
	}
	if got := c.calls.count(nodecontrol.PathProxyAuthorize) - before; got != 1 {
		t.Fatalf("the playlist and %d segments asked the core %d times, want once", len(entries), got)
	}
	// One permit covers the transport's playlist, segments and
	// acknowledgements: the relays share it instead of asking per request.
	if got := c.calls.count(nodecontrol.PathProxyRelayPermits) - permits; got != 1 {
		t.Fatalf("the playlist and %d segments asked the core for %d relay permits, want one", len(entries), got)
	}

	// Past the grant's lifetime the next request asks again, once.
	c.clock.Advance(2100 * time.Millisecond)
	for range 2 {
		if status, _, _ := do(t, grantRequest(t, http.MethodGet, segmentURL(base, entries[0]), access)); status != http.StatusOK {
			t.Fatalf("segment after the grant's lifetime = %d", status)
		}
	}
	if got := c.calls.count(nodecontrol.PathProxyAuthorize) - before; got != 2 {
		t.Fatalf("authorize calls after the lifetime = %d, want 2", got)
	}
}

// With a cache of zero, on the proxy or on the core, every request is its
// own authorize call: nothing is reused, so a revocation applies to the very
// next request.
func TestStrictGrantAuthorization(t *testing.T) {
	for _, tc := range []struct {
		name string
		opts clusterOptions
	}{
		{"proxy grant_cache_ms 0", clusterOptions{grantCacheMillis: millis(0)}},
		{"core cache_ms 0", clusterOptions{coreCacheMillis: millis(0)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newCluster(t, tc.opts)
			p := c.startProxy(t)
			const session = "play-strict"
			c.putGrant(c.directCard(session, proxyID))
			access := c.accessToken(userID, defaultLogin)
			url := p.url() + "/stream/v3/" + session
			before := c.calls.count(nodecontrol.PathProxyAuthorize)
			const requests = 4
			for range requests {
				req := grantRequest(t, http.MethodGet, url, access)
				req.Header.Set("Range", "bytes=0-1023")
				if status, _, body := do(t, req); status != http.StatusPartialContent || len(body) != 1024 {
					t.Fatalf("range = %d, %d bytes", status, len(body))
				}
			}
			if got := c.calls.count(nodecontrol.PathProxyAuthorize) - before; got != requests {
				t.Fatalf("%d requests made %d authorize calls, want one each", requests, got)
			}
			if p.grants.Len() != 0 {
				t.Fatalf("a strict proxy holds %d grants", p.grants.Len())
			}
			// The very next request after a revocation is refused.
			c.logins.revoke(defaultLogin)
			if status, _, body := do(t, grantRequest(t, http.MethodGet, url, access)); status != http.StatusUnauthorized {
				t.Fatalf("after revoking the login = %d %s, want 401", status, body)
			}
		})
	}
}
