package handlers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Silo-Server/silo-server/internal/nodeauth/nodeauthtest"
	"github.com/Silo-Server/silo-server/internal/nodepool"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/transcodenode"
)

// A copy remux whose executor serves the keyframe plan publishes a complete
// timeline: the encoded VOD shape from the source's start, a closed window
// from a resume's origin. Anything else keeps the open window.
func TestConfigurePlannedCopyTimeline(t *testing.T) {
	type want struct {
		anywhere   bool
		start, end *float64
		restore    string
	}
	origin, end := 600.0, 3392.0
	for name, tc := range map[string]struct {
		origin float64
		report keyframePlanV3
		want   want
	}{
		"planned from the start":  {report: keyframePlanV3{planned: true, seconds: 3392}, want: want{anywhere: true, restore: seekRestorationPlayerV3}},
		"planned resume":          {origin: origin, report: keyframePlanV3{planned: true, resume: true, seconds: end - origin}, want: want{start: &origin, end: &end, restore: "source_position"}},
		"resume of an older node": {origin: origin, report: keyframePlanV3{planned: true, resume: true}, want: want{start: &origin, restore: "source_position"}},
		"FFmpeg's playlist":       {origin: origin, report: keyframePlanV3{}, want: want{start: &origin, restore: "source_position"}},
	} {
		t.Run(name, func(t *testing.T) {
			plan := &playback.PlanV3{Delivery: playback.DeliveryRemuxHLSV3, Timeline: playback.TimelineV3{SourceStartSeconds: tc.origin}}
			configureCopyRemuxTimelineV3(plan, tc.origin)
			configurePlannedCopyTimelineV3(plan, tc.report)
			got := plan.Timeline
			if got.CanSeekAnywhere != tc.want.anywhere || got.SeekRestoration != tc.want.restore ||
				!sameSecondsV3(got.SeekWindowStartSeconds, tc.want.start) || !sameSecondsV3(got.SeekWindowEndSeconds, tc.want.end) {
				t.Fatalf("timeline = anywhere %v window [%v, %v] restore %q; want %+v", got.CanSeekAnywhere,
					got.SeekWindowStartSeconds, got.SeekWindowEndSeconds, got.SeekRestoration, tc.want)
			}
		})
	}
}

func sameSecondsV3(a, b *float64) bool {
	return a == nil && b == nil || a != nil && b != nil && *a == *b
}

// A node's start response tells the API whether it serves the keyframe plan
// and how long that playlist runs.
func TestPrepareRemoteTransportV3ReportsTheKeyframePlan(t *testing.T) {
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/transcode/start" {
			var req transcodenode.TranscodeStartRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Errorf("decode remote start: %v", err)
			}
			writeJSON(w, http.StatusAccepted, transcodenode.TranscodeStartResponse{SessionID: req.SessionID, Status: "started",
				AudioRecipeVersion: req.AudioRecipeVersion, KeyframePlanned: true, KeyframePlanResume: true, KeyframePlanSeconds: 2792})
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer node.Close()
	handler := newKeyedPlaybackHandler(playback.NewSessionManager(0, 0))
	handler.JWTSecret = "test-secret"
	handler.NodeKeys = nodeauthtest.SameKey("test-secret")
	transport, transportErr := handler.prepareRemoteTransportV3(
		httptest.NewRequest(http.MethodPost, "/", nil),
		&playback.Session{ID: "session-keyframe-plan", UserID: 7, ProfileID: "profile-1"},
		v3HandlerFixtureFile(t), remoteHLSResultV3(),
		nodepool.Plan{TranscodeNode: &nodepool.Node{URL: node.URL}}, preparedTimelineV3{}, mediaAuthModeV3{},
	)
	if transportErr != nil {
		t.Fatalf("prepare remote transport: %v", transportErr)
	}
	defer transport.rollback()
	if want := (keyframePlanV3{planned: true, resume: true, seconds: 2792}); transport.keyframePlan != want {
		t.Fatalf("keyframe plan = %+v, want %+v", transport.keyframePlan, want)
	}
}
