package proxy

import (
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/noderouting"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/streamtoken"
)

// deniedSessions is a playback admission that denies the ids it was told.
type deniedSessions struct {
	mu     sync.Mutex
	denied map[string]bool
}

func (d *deniedSessions) deny(id string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.denied == nil {
		d.denied = map[string]bool{}
	}
	d.denied[id] = true
}

func (d *deniedSessions) Denied(playbackSessionID, transportID string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.denied[playbackSessionID] || d.denied[transportID]
}

// The relays, not the nodes, enforce a denied session: every token route
// that relays to a transcode node checks the admission before it signs the
// node request. A denied session gets 410 although the node runtime is alive
// (its stop DELETE failed), and the node is never asked.
func TestDeniedSessionIsRefusedOnEveryTranscodeNodeRelay(t *testing.T) {
	var nodeHits atomic.Int32
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		nodeHits.Add(1)
		_, _ = w.Write([]byte("#EXTM3U\n"))
	}))
	t.Cleanup(node.Close)

	routed := func(claims streamtoken.Claims) streamtoken.Claims {
		claims.TranscodeNode, claims.TranscodeTransportID = node.URL, claims.SessionID+"-transport"
		return claims
	}
	transcode := routed(streamtoken.Claims{SessionID: "transcode-session", PlayMethod: string(playback.PlayTranscode)})
	remux := routed(streamtoken.Claims{
		SessionID: "remux-session", MediaPath: "/media/movie.mkv", PlayMethod: string(playback.PlayRemux),
		RoutingWorkload: string(noderouting.WorkloadRemux), RoutingExecution: string(noderouting.ExecutionTranscode),
		RoutingExecutionNodeID: 11, RoutingEgress: string(noderouting.EgressProxy), RoutingEgressNodeID: 3,
	})
	downmix := remux
	downmix.SessionID, downmix.PlayMethod = "downmix-session", streamtoken.PlayMethodAudioDownmixRemux
	downmix.TranscodeAudio, downmix.TargetCodecAudio, downmix.SourceAudioChannels, downmix.TargetAudioChannels = true, "aac", 6, 2
	theme := routed(streamtoken.Claims{
		SessionID: "theme-session", MediaPath: "/media/theme.mp3", PlayMethod: streamtoken.PlayMethodThemeAAC,
		ThemeID: 5, TranscodeAudio: true, AudioOnly: true, TargetCodecAudio: "aac",
		RoutingWorkload: string(noderouting.WorkloadRemux), RoutingExecution: string(noderouting.ExecutionTranscode),
		RoutingExecutionNodeID: 11, RoutingEgress: string(noderouting.EgressProxy), RoutingEgressNodeID: 3,
	})

	srv := newGrantProxyServer(t, nil)
	srv.nodeRowID = func() (int, bool) { return 3, true }
	denied := &deniedSessions{}
	srv.SetPlaybackAdmission(denied)
	sign := func(claims streamtoken.Claims) string { return signToken(t, claims, grantTestSecret, time.Minute) }
	relays := []struct {
		name, method, path, session string
	}{
		{"transcode manifest", http.MethodGet, "/stream/transcode/" + sign(transcode) + "/master.m3u8", transcode.SessionID},
		{"transcode manifest HEAD", http.MethodHead, "/stream/transcode/" + sign(transcode) + "/master.m3u8", transcode.SessionID},
		{"transcode segment", http.MethodGet, "/stream/transcode/" + sign(transcode) + "/segment/seg_00001.ts", transcode.SessionID},
		{"subtitle rendition segment", http.MethodGet, "/stream/transcode/" + sign(transcode) + "/segment/sub_00001.vtt", transcode.SessionID},
		{"progressive remux", http.MethodGet, "/stream/remux/" + sign(remux), remux.SessionID},
		{"audio-v2 remux", http.MethodGet, "/stream/remux/audio-v2/" + sign(downmix), downmix.SessionID},
		{"theme conversion", http.MethodGet, "/stream/theme/" + sign(theme), theme.SessionID},
	}

	// The node is alive, and every relay reaches it while nothing is denied.
	for _, relay := range relays {
		if rr := grantRequest(t, srv, relay.method, relay.path, ""); rr.Code != http.StatusOK {
			t.Fatalf("%s before the deny = %d %q", relay.name, rr.Code, rr.Body.String())
		}
	}
	served := nodeHits.Load()
	if served != int32(len(relays)) {
		t.Fatalf("node hits = %d, want one per relay (%d)", served, len(relays))
	}

	for _, relay := range relays {
		denied.deny(relay.session)
		if rr := grantRequest(t, srv, relay.method, relay.path, ""); rr.Code != http.StatusGone {
			t.Fatalf("%s of a denied session = %d %q, want 410", relay.name, rr.Code, rr.Body.String())
		}
	}
	if got := nodeHits.Load(); got != served {
		t.Fatalf("node hits = %d after the deny, want %d: a relay forwarded a denied session", got, served)
	}
}
