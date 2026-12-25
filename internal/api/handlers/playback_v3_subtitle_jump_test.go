package handlers

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/nodeauth/nodeauthtest"
	"github.com/Silo-Server/silo-server/internal/nodepool"
	"github.com/Silo-Server/silo-server/internal/nodepool/nodepooltest"
	"github.com/Silo-Server/silo-server/internal/nodesource/nodesourcetest"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/transcodenode"
)

// A request that turns a subtitle on can also move the viewer (#7050). The
// running HLS copy is kept only when it holds the new position: one before its
// start, or past what its growing playlist lists, needs a new stream. Both
// executors list six seconds from the source's start.
func TestSubtitleChangeKeepsTheStreamOnlyWhereItReaches(t *testing.T) {
	cases := []struct {
		name            string
		onNode          bool
		start, position float64
		kept            bool
	}{
		{"subtitle only", false, 0, 4, true},
		{"subtitle only right after a resume", false, 2386.27, 2386.27, true},
		{"jump forward", false, 0, 1201.7, false},
		{"jump back before the start", false, 2386.27, 1000, false},
		{"node: subtitle only", true, 0, 4, true},
		{"node: jump forward", true, 0, 1201.7, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			file := v3HandlerFixtureFile(t)
			file.Container = "mkv"
			file.FilePath = writePlaybackTestMediaFile(t, "movie.mkv")
			file.SubtitleTracks = []models.SubtitleTrack{{Index: 2, Codec: "subrip", Language: "eng"}}
			handler := newKeyedPlaybackHandler(playback.NewSessionManager(0, 0), testPlaybackFileResolver{file: file})
			handler.ItemAccess = allowAllPlaybackItemAccess{}
			handler.PlaybackConfig = playbackTestConfig(writePlaybackTestFFmpeg(t), t.TempDir())
			stubCopySeekAnchorV3(handler)
			if tc.onNode {
				useCopyNodeV3(t, handler)
			}

			start := v3HandlerStartRequest()
			start.StartPosition = &tc.start
			start.ClientFeatures = append(start.ClientFeatures, playback.FeatureHeaderAuthenticatedMediaV3)
			start.ClientPlaybackContext.Deliveries = map[string]playback.DeliveryCapabilityV3{playback.DeliveryClassHLSV3: {
				Enabled: true, SupportedOnDevice: true, Containers: []string{"hls"},
				VideoCodecs: []string{"h264"}, AudioDecodeCodecs: []string{"aac"},
				Subtitles: playback.DeliverySubtitleCapabilitiesV3{SidecarText: true},
				Features:  []string{playback.FeatureHLSTransportMarkerV3},
			}}
			started := startPlayableDecisionV2(t, handler, marshalV3StartRequest(t, start))
			t.Cleanup(func() { handler.tm.CloseTranscodeSession(started.SessionID, "") })
			before := started.PlaybackPlan
			if before.Delivery != playback.DeliveryRemuxHLSV3 || before.SelectedTracks.Subtitle != nil {
				t.Fatalf("start = %s with subtitle %+v, want an HLS remux without one", before.Delivery, before.SelectedTracks.Subtitle)
			}
			if !tc.onNode {
				if _, err := handler.tm.GetTranscodeSession(started.SessionID).WaitForManifestContext(t.Context(), playback.ManifestStartupTimeout); err != nil {
					t.Fatal(err)
				}
			}

			subtitle := 0
			after := replanPlaybackDecisionV2(t, handler, started.SessionID, playback.ReplanRequestV3{
				ProtocolVersion: playback.ProtocolV3, Operation: playback.ReplanOperationTrackChangeV3,
				PlaybackAttemptID: start.PlaybackAttemptID, ReplanRequestID: "subtitle-jump-0001", FailedPlanID: before.PlanID,
				PlanAttemptID: "subtitle-jump-attempt-0001", PlanAttemptKey: before.PlanAttemptKey, AttemptCount: 1, PositionSeconds: tc.position,
				SelectedTracks: playback.SelectedTracksV3{Audio: before.SelectedTracks.Audio, Subtitle: &playback.TrackIdentityV3{ID: playback.TrackIDV3(file.ID, "subtitle", subtitle), Index: &subtitle}},
				Capabilities:   start.Capabilities, ClientPlaybackContext: start.ClientPlaybackContext,
			}).PlaybackPlan
			if after == nil || after.SelectedTracks.Subtitle == nil {
				t.Fatalf("replan = %+v, want the subtitle on", after)
			}
			if kept := after.Stream.URL == before.Stream.URL; kept != tc.kept {
				t.Errorf("kept the stream = %t, want %t", kept, tc.kept)
			}
			timeline := after.Timeline
			if timeline.SourceStartSeconds != tc.position || timeline.StreamOriginSeconds+timeline.PlayerStartSeconds != tc.position {
				t.Errorf("timeline = %+v, want the player to start at %v", timeline, tc.position)
			}
		})
	}
}

// useCopyNodeV3 gives handler a transcode node for its copies, whose growing
// playlist lists six seconds from the source's start.
func useCopyNodeV3(t *testing.T, handler *PlaybackHandler) {
	t.Helper()
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/hw-capabilities":
			writeJSON(w, http.StatusOK, playback.HWAccelInfo{Transformations: remoteHLSPlanV3().Transformations})
		case r.URL.Path == "/transcode/start":
			var request transcodenode.TranscodeStartRequest
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Errorf("decode remote start: %v", err)
			}
			writeJSON(w, http.StatusAccepted, transcodenode.TranscodeStartResponse{SessionID: request.SessionID, Status: "started",
				CopyFMP4RecipeVersion: request.CopyFMP4RecipeVersion, CopyAudioCodec: request.CopyAudioCodec, ThrottleSeconds: request.ThrottleSeconds})
		case strings.HasSuffix(r.URL.Path, "/output-bound"):
			_, _ = io.WriteString(w, `{"output_bound":false,"produced":{"start_seconds":0,"end_seconds":6}}`)
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	t.Cleanup(node.Close)
	pool := nodepooltest.NewTranscodePool()
	pool.SetNodes([]*nodepool.Node{{ID: 1, URL: node.URL, Type: nodepool.NodeTypeTranscode, Enabled: true, Healthy: true}})
	handler.JWTSecret = "subtitle-jump-test"
	handler.NodeKeys = nodeauthtest.SameKey("subtitle-jump-test")
	handler.NodePlanner = nodepool.NewPlanner(nodepool.NewProxyPool(), pool)
	handler.SourceGrants = nodesourcetest.Granter{}
	handler.v3RouteNodeProbe = func(context.Context, string) bool { return true }
	requireWorkerRoutingV3(handler)
}
