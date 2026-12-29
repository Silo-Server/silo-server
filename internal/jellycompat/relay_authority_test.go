package jellycompat

import (
	"net/http"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"

	"github.com/Silo-Server/silo-server/internal/noderouting"
	"github.com/Silo-Server/silo-server/internal/playback"
)

// pointRecipeAt makes nodeURL the node the play's transcode runs on.
func (f *compatMoveFixture) pointRecipeAt(t *testing.T, nodeURL string) {
	t.Helper()
	if err := f.store.Update("play-1", func(current *PlaybackSession) error {
		current.Recipe.TranscodeNodeURL = nodeURL
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// The relays, not the nodes, enforce the deny marker: a denied play gets 410
// although its node runtime is alive (its stop failed), and the node is never
// asked.
func TestCompatRelayRefusesADeniedSessionWithoutAskingTheNode(t *testing.T) {
	f := newCompatMoveFixture(t, true, noderouting.EgressAPI)
	f.pointRecipeAt(t, f.liveURL)
	rdb := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	f.handler.StreamDeny = playback.NewStreamDeny(rdb)

	if recorder := f.requestSegment(t); recorder.Code != http.StatusOK || len(f.segmentHit) != 1 {
		t.Fatalf("live play = %d (node hits %d), want it relayed", recorder.Code, len(f.segmentHit))
	}
	f.handler.StreamDeny.Deny(t.Context(), "upstream-1")
	if recorder := f.requestSegment(t); recorder.Code != http.StatusGone {
		t.Fatalf("denied play = %d %q, want 410", recorder.Code, recorder.Body.String())
	}
	if got := len(f.segmentHit); got != 1 {
		t.Fatalf("node hits = %d, want 1: the relay forwarded a denied play", got)
	}
}
