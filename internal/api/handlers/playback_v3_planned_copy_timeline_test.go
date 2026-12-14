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
// from a resume's origin, or from the start when the playlist ends well
// before the source's runtime. Anything else keeps the open window.
func TestConfigurePlannedCopyTimeline(t *testing.T) {
	type want struct {
		anywhere   bool
		start, end *float64
		restore    string
	}
	origin, end, zero, videoEnd := 600.0, 3392.0, 0.0, 3000.0
	for name, tc := range map[string]struct {
		origin  float64
		runtime float64
		report  keyframePlanV3
		want    want
	}{
		"planned from the start": {runtime: 3393, report: keyframePlanV3{planned: true, seconds: 3392},
			want: want{anywhere: true, restore: seekRestorationPlayerV3}},
		// Another track runs on well past the video, where the playlist ends.
		"planned from the start, video ends early": {runtime: 3392, report: keyframePlanV3{planned: true, seconds: videoEnd},
			want: want{start: &zero, end: &videoEnd, restore: "source_position"}},
		"planned resume": {origin: origin, report: keyframePlanV3{planned: true, resume: true, seconds: end - origin},
			want: want{start: &origin, end: &end, restore: "source_position"}},
		"resume of an older node": {origin: origin, report: keyframePlanV3{planned: true, resume: true},
			want: want{start: &origin, restore: "source_position"}},
		// A node from before keyframe_plan_seconds can't say whether its
		// playlist reaches the runtime.
		"from the start on an older node": {runtime: 3392, report: keyframePlanV3{planned: true},
			want: want{start: &zero, restore: "source_position"}},
		"FFmpeg's playlist": {origin: origin, report: keyframePlanV3{},
			want: want{start: &origin, restore: "source_position"}},
	} {
		t.Run(name, func(t *testing.T) {
			plan := &playback.PlanV3{Delivery: playback.DeliveryRemuxHLSV3, Timeline: playback.TimelineV3{SourceStartSeconds: tc.origin}}
			if tc.runtime > 0 {
				plan.Source.DurationSeconds = &tc.runtime
			}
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

// A copy remux whose node reports that it serves the keyframe plan comes back
// from transport preparation with the complete timeline; one whose node kept
// FFmpeg's playlist keeps the open window.
func TestPrepareTransportV3PublishesANodesKeyframePlan(t *testing.T) {
	for name, planned := range map[string]bool{"planned": true, "FFmpeg's playlist": false} {
		t.Run(name, func(t *testing.T) {
			node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/hw-capabilities":
					writeJSON(w, http.StatusOK, playback.HWAccelInfo{})
				case r.Method == http.MethodPost && r.URL.Path == "/transcode/start":
					var req transcodenode.TranscodeStartRequest
					if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
						t.Errorf("decode remote start: %v", err)
					}
					writeJSON(w, http.StatusAccepted, transcodenode.TranscodeStartResponse{SessionID: req.SessionID, Status: "started",
						CopyFMP4RecipeVersion: req.CopyFMP4RecipeVersion, KeyframePlanned: planned, KeyframePlanSeconds: 3392})
				default:
					w.WriteHeader(http.StatusNoContent)
				}
			}))
			defer node.Close()
			handler := newKeyedPlaybackHandler(playback.NewSessionManager(0, 0))
			handler.JWTSecret = "test-secret"
			handler.NodeKeys = nodeauthtest.SameKey("test-secret")
			handler.NodePlanner = &recordingNodePlannerV3{plan: nodepool.Plan{TranscodeNode: &nodepool.Node{URL: node.URL}}}
			runtime := 3393.0
			result := playback.PlannerResultV3{
				Plan: &playback.PlanV3{PlanID: "plan:copy", Delivery: playback.DeliveryRemuxHLSV3,
					Source: playback.SourceDescriptorV3{DurationSeconds: &runtime}},
				PlayMethod: playback.PlayRemux, TargetVideoCodec: "copy", TargetAudioCodec: "copy",
			}
			transport, transportErr := handler.prepareTransportV3(httptest.NewRequest(http.MethodPost, "/", nil),
				&playback.Session{ID: "session-keyframe-plan", UserID: 7, ProfileID: "profile-1"}, v3HandlerFixtureFile(t), result, mediaAuthModeV3{})
			if transportErr != nil {
				t.Fatalf("prepare transport: %v", transportErr)
			}
			defer transport.rollback()
			if got := result.Plan.Timeline; got.CanSeekAnywhere != planned || (got.SeekWindowStartSeconds == nil) != planned {
				t.Fatalf("timeline = %+v, want complete %v", got, planned)
			}
		})
	}
}
