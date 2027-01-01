package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/nodeauth/nodeauthtest"
	"github.com/Silo-Server/silo-server/internal/nodepool"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/transcodenode"
)

// A resume for a client that keeps HLS segments lists the title from its
// beginning. A source the executor can't plan starts at the resume position
// instead, since its playlist grows from wherever it starts.
func TestPrepareTransportV3ClientCacheListsTheWholeTitle(t *testing.T) {
	const resume, runtime = 1800.0, 5400.0
	for _, test := range []struct {
		name           string
		indexedSeconds float64
		planned        bool
		stopStatus     int
		wantStarts     []float64
	}{
		{"planned", runtime, true, http.StatusNoContent, []float64{0}},
		{"no keyframe index", 0, false, http.StatusNoContent, []float64{resume}},
		{"node keeps its own playlist", runtime, false, http.StatusNoContent, []float64{0, resume}},
		{"video ends before the position", resume, false, http.StatusNoContent, []float64{resume}},
		{"node does not confirm the stop", runtime, false, http.StatusServiceUnavailable, []float64{0}},
	} {
		t.Run(test.name, func(t *testing.T) {
			var starts []float64
			remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path == "/hw-capabilities":
					writeJSON(w, http.StatusOK, playback.HWAccelInfo{})
				case r.Method == http.MethodPost && r.URL.Path == "/transcode/start":
					var req transcodenode.TranscodeStartRequest
					if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
						t.Error(err)
					}
					starts = append(starts, req.StreamOriginSeconds)
					writeJSON(w, http.StatusAccepted, transcodenode.TranscodeStartResponse{
						Status: "started", CopyFMP4RecipeVersion: req.CopyFMP4RecipeVersion, ThrottleSeconds: req.ThrottleSeconds,
						KeyframePlaylist: req.KeyframePlaylist, KeyframePlanned: test.planned, KeyframePlanSeconds: runtime,
					})
				default:
					w.WriteHeader(test.stopStatus)
				}
			}))
			defer remote.Close()
			handler := newKeyedPlaybackHandler(playback.NewSessionManager(0, 0))
			handler.JWTSecret = "test-secret"
			handler.NodeKeys = nodeauthtest.SameKey("test-secret")
			handler.NodePlanner = staticNodePlannerV3{plan: nodepool.Plan{TranscodeNode: &nodepool.Node{URL: remote.URL}}}
			policy := config.DefaultPlaybackRoutingPolicy()
			policy.RemuxExecution = config.PlaybackExecutionPreferTranscode
			handler.PlaybackConfig = func() config.PlaybackConfig { return config.PlaybackConfig{Routing: policy} }
			stubCopySeekAnchorV3(handler)
			handler.plannedCopySeconds = func(context.Context, playback.TranscodeOpts) float64 { return test.indexedSeconds }
			duration := runtime
			plan := &playback.PlanV3{
				PlanID: "plan:cache", Delivery: playback.DeliveryRemuxHLSV3,
				Source:   playback.SourceDescriptorV3{DurationSeconds: &duration},
				Timeline: playback.TimelineV3{SourceStartSeconds: resume},
			}
			transport, transportErr := handler.prepareTransportV3(httptest.NewRequest(http.MethodPost, "/", nil),
				&playback.Session{ID: "session-cache", UserID: 7, ProfileID: "profile-1"}, v3HandlerFixtureFile(t),
				playback.PlannerResultV3{Plan: plan, PlayMethod: playback.PlayRemux, TargetAudioCodec: "aac"},
				mediaAuthModeV3{hlsClientCache: true})
			if test.stopStatus != http.StatusNoContent {
				if transportErr == nil || !transportErr.retryable || !slices.Equal(starts, test.wantStarts) {
					t.Fatalf("error %#v after starts %v, want a retryable refusal and no second job", transportErr, starts)
				}
				return
			}
			if transportErr != nil {
				t.Fatalf("prepare transport: %#v", transportErr)
			}
			defer transport.rollback()

			if !slices.Equal(starts, test.wantStarts) {
				t.Fatalf("stream origins started = %v, want %v", starts, test.wantStarts)
			}
			origin := starts[len(starts)-1]
			got := plan.Timeline
			if got.CanSeekAnywhere != test.planned || got.StreamOriginSeconds != origin || got.PlayerStartSeconds != resume-origin {
				t.Fatalf("timeline = %+v, want the player at %v on a stream from %v", got, resume-origin, origin)
			}
		})
	}
}

// hlsCopyInputV3 plans file for a client that plays it over one direct delivery
// and over HLS.
func hlsCopyInputV3(file *models.MediaFile, direct string, directFeatures []string, hlsFeatures ...string) playback.PlannerInputV3 {
	route := playback.DeliveryCapabilityV3{
		Enabled: true, SupportedOnDevice: true, Containers: []string{file.Container, "mp4"},
		VideoCodecs: []string{file.CodecVideo}, AudioDecodeCodecs: []string{file.CodecAudio}, Features: directFeatures,
	}
	hls := route
	hls.Containers, hls.Features = []string{"hls"}, hlsFeatures
	return playback.PlannerInputV3{
		RequestedFile: file, EffectiveFile: file, Settings: playback.PlannerSettingsV3{TranscodeEnabled: true},
		Registry: playback.NewTransformationRegistryV3(nil),
		Request: playback.StartRequestV3{
			ProtocolVersion: playback.ProtocolV3, QualityPreference: playback.QualityOriginalV3,
			Capabilities: playback.ClientCodecCapabilitiesV3{
				VideoEvidence: playback.EvidenceDeclaredV3, AudioEvidence: playback.EvidenceDeclaredV3,
				CodecsVideo: route.VideoCodecs, CodecsAudio: route.AudioDecodeCodecs, Containers: route.Containers, MaxResolution: "2160p",
			},
			ClientPlaybackContext: playback.ClientPlaybackContextV3{Deliveries: map[string]playback.DeliveryCapabilityV3{
				direct: route, playback.DeliveryClassHLSV3: hls,
			}},
		},
	}
}

// The HLS copy for a client that keeps segments replaces a file it could play
// directly, so a server that cannot run the copy sends the file.
func TestRefusedClientCacheCopyFallsBackToTheOriginal(t *testing.T) {
	handler := newKeyedPlaybackHandler(playback.NewSessionManager(0, 0))
	file := v3HandlerFixtureFile(t)
	input := hlsCopyInputV3(file, playback.DeliveryClassOriginalHTTPV3, nil, playback.FeatureHLSClientCacheV3)
	copied, err := handler.planPlaybackWithCapabilitiesV3(t.Context(), input)
	if err != nil || copied.Plan == nil || copied.Plan.Delivery != playback.DeliveryRemuxHLSV3 {
		t.Fatalf("plan = %s, %v; want the HLS copy", playback.ExplainPlannerResultV3(copied), err)
	}
	refusal := routePreparationErrorV3(&transportErrorV3{reason: "capacity_unavailable"})
	original, ok := handler.replanWithoutOptionalRouteV3(t.Context(), mediaAuthModeV3{},
		func() (playback.PlannerInputV3, bool) { return input, true }, copied, refusal)
	if !ok || original.Plan.Delivery != playback.DeliveryOriginalHTTPV3 {
		t.Fatalf("fallback = %v %s, want the original file", ok, playback.ExplainPlannerResultV3(original))
	}
}

// A server that leaves every copy to transcode nodes has no progressive remux to
// fall back to. A refused HLS copy then stays refused: the next route would
// encode the video.
func TestRefusedHLSCopyWithoutARemuxRouteIsNotEncoded(t *testing.T) {
	handler := newKeyedPlaybackHandler(playback.NewSessionManager(0, 0))
	policy := config.DefaultPlaybackRoutingPolicy()
	policy.RemuxExecution = config.PlaybackExecutionWorkerOnly
	handler.PlaybackConfig = func() config.PlaybackConfig { return config.PlaybackConfig{Routing: policy} }
	file := v3HandlerFixtureFile(t)
	input := hlsCopyInputV3(file, playback.DeliveryClassProgressiveV3, []string{playback.FeatureProgressiveRangeRefusalV3})
	copied, err := handler.planPlaybackWithCapabilitiesV3(t.Context(), input)
	if err != nil || copied.Plan == nil || copied.Plan.Delivery != playback.DeliveryRemuxHLSV3 {
		t.Fatalf("plan = %s, %v; want the HLS copy", playback.ExplainPlannerResultV3(copied), err)
	}
	refusal := routePreparationErrorV3(&transportErrorV3{reason: "capacity_unavailable"})
	if fallback, ok := handler.replanWithoutOptionalRouteV3(t.Context(), mediaAuthModeV3{},
		func() (playback.PlannerInputV3, bool) { return input, true }, copied, refusal); ok {
		t.Fatalf("fallback = %s, want the refusal to stand", playback.ExplainPlannerResultV3(fallback))
	}
	// A node from before keyframe playlists refused only the playlist, so the
	// copy is prepared again as the one route there is, which drops it.
	refusal.cause = transcodenode.ErrKeyframePlaylistAttestationMismatch
	if only, ok := handler.replanWithoutOptionalRouteV3(t.Context(), mediaAuthModeV3{},
		func() (playback.PlannerInputV3, bool) { return input, true }, copied, refusal); !ok || only.Plan.Delivery != playback.DeliveryRemuxHLSV3 || only.OptionalRoute() {
		t.Fatalf("fallback = %s, %v; want the HLS copy as the sole route", playback.ExplainPlannerResultV3(only), ok)
	}
}

// A route that needs HLS anyway still plays on nodes from before keyframe
// playlists, which do not acknowledge the request.
func TestPrepareTransportV3ClientCachePlaysOnAnOldNode(t *testing.T) {
	const resume = 1800.0
	var asked []bool
	var origins []float64
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/hw-capabilities":
			writeJSON(w, http.StatusOK, playback.HWAccelInfo{})
		case r.Method == http.MethodPost && r.URL.Path == "/transcode/start":
			var req transcodenode.TranscodeStartRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Error(err)
			}
			asked, origins = append(asked, req.KeyframePlaylist), append(origins, req.StreamOriginSeconds)
			writeJSON(w, http.StatusAccepted, transcodenode.TranscodeStartResponse{
				Status: "started", CopyFMP4RecipeVersion: req.CopyFMP4RecipeVersion, ThrottleSeconds: req.ThrottleSeconds,
			})
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer remote.Close()
	handler := newKeyedPlaybackHandler(playback.NewSessionManager(0, 0))
	handler.JWTSecret = "test-secret"
	handler.NodeKeys = nodeauthtest.SameKey("test-secret")
	handler.NodePlanner = staticNodePlannerV3{plan: nodepool.Plan{TranscodeNode: &nodepool.Node{URL: remote.URL}}}
	policy := config.DefaultPlaybackRoutingPolicy()
	policy.RemuxExecution = config.PlaybackExecutionWorkerOnly
	handler.PlaybackConfig = func() config.PlaybackConfig { return config.PlaybackConfig{Routing: policy} }
	stubCopySeekAnchorV3(handler)
	handler.plannedCopySeconds = func(context.Context, playback.TranscodeOpts) float64 { return 5400 }
	plan := &playback.PlanV3{PlanID: "plan:old", Delivery: playback.DeliveryRemuxHLSV3, Timeline: playback.TimelineV3{SourceStartSeconds: resume}}
	transport, transportErr := handler.prepareTransportV3(httptest.NewRequest(http.MethodPost, "/", nil),
		&playback.Session{ID: "session-old", UserID: 7, ProfileID: "profile-1"}, v3HandlerFixtureFile(t),
		playback.PlannerResultV3{Plan: plan, PlayMethod: playback.PlayRemux, TargetAudioCodec: "aac"},
		mediaAuthModeV3{hlsClientCache: true})
	if transportErr != nil {
		t.Fatalf("prepare transport: %#v", transportErr)
	}
	defer transport.rollback()
	if asked[len(asked)-1] || origins[len(origins)-1] != resume || plan.Timeline.StreamOriginSeconds != resume {
		t.Fatalf("keyframe playlist asked %v from %v, timeline %+v; want a last plain resume at %v", asked, origins, plan.Timeline, resume)
	}
}
