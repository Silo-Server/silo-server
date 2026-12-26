package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/access"
	apimw "github.com/Silo-Server/silo-server/internal/api/middleware"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/directconn"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/netaccess"
	"github.com/Silo-Server/silo-server/internal/nodeauth"
	"github.com/Silo-Server/silo-server/internal/nodeauth/nodeauthtest"
	"github.com/Silo-Server/silo-server/internal/nodepool"
	"github.com/Silo-Server/silo-server/internal/noderouting"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/streamtoken"
	"github.com/Silo-Server/silo-server/internal/transcodenode"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

type mutablePlaybackSettingsV3 struct {
	mu        sync.Mutex
	values    map[string]string
	getCalls  map[string]int
	err       error
	getErrors map[string]error
}

type failingCompletePlanStoreV3 struct {
	playback.PlanStoreV3
}

type staticNodePlannerV3 struct {
	plan nodepool.Plan
}

func (p staticNodePlannerV3) PlanSession(string, string, bool, int) nodepool.Plan {
	return p.plan
}

func (f *failingCompletePlanStoreV3) CompleteReplan(context.Context, string, string, string, string, json.RawMessage, playback.AttemptRecordV3) error {
	return fmt.Errorf("injected complete replan failure")
}

func (s *mutablePlaybackSettingsV3) Get(_ context.Context, key string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.getCalls != nil {
		s.getCalls[key]++
	}
	if s.err != nil {
		return "", s.err
	}
	if err := s.getErrors[key]; err != nil {
		return "", err
	}
	return s.values[key], nil
}

func (s *mutablePlaybackSettingsV3) GetMany(ctx context.Context, keys ...string) (map[string]string, error) {
	out := make(map[string]string, len(keys))
	for _, key := range keys {
		value, err := s.Get(ctx, key)
		if err != nil {
			return nil, err
		}
		if value != "" {
			out[key] = value
		}
	}
	return out, nil
}

func streamClaimsFromPlanURL(t *testing.T, rawURL, secret string) *streamtoken.Claims {
	t.Helper()
	u, err := url.Parse(rawURL)
	if err != nil {
		t.Fatal(err)
	}
	token := u.Query().Get(streamTokenParam)
	if token == "" {
		parts := strings.Split(strings.Trim(u.Path, "/"), "/")
		for i, part := range parts {
			if part == "transcode" && i+1 < len(parts) {
				token = parts[i+1]
				break
			}
		}
	}
	if token == "" {
		t.Fatalf("plan URL has no stream token: %q", rawURL)
	}
	claims, err := streamtoken.Verify(token, secret)
	if err != nil {
		t.Fatal(err)
	}
	return claims
}

func TestValidateSeekReanchorPlanV3RejectsRouteDrift(t *testing.T) {
	audioIndex := 0
	frameRate := 23.976
	audioChannels := 2
	current := playback.PlanV3{
		PlanID:          "plan:seek-current",
		Delivery:        playback.DeliveryOriginalHTTPV3,
		Stream:          playback.StreamV3{Protocol: playback.StreamHTTPProgressiveV3, Container: "mp4", MIMEType: "video/mp4", HeaderRefresh: playback.HeaderRefreshNoneV3},
		SelectedTracks:  playback.SelectedTracksV3{Audio: &playback.TrackIdentityV3{ID: playback.TrackIDV3(42, "audio", audioIndex), Index: &audioIndex}},
		EffectiveRecipe: playback.EffectiveRecipeV3{VideoCodec: "h264", AudioCodec: "aac", FrameRate: &frameRate, AudioChannels: &audioChannels, AudioLayout: "stereo"},
		Claims:          playback.ValidationClaimsV3{Video: playback.VideoClaimsV3{HDR10: true}},
		Subtitle: playback.SubtitleDecisionV3{Mode: playback.SubtitleRenderV3, TrackID: playback.TrackIDV3(42, "subtitle", 0), Artifact: &playback.SubtitleArtifactV3{
			MIMEType: "text/x-ssa", Format: "ass",
		}},
		Transformations:        []playback.TransformationV3{{Name: "subtitle-convert", Executor: "ffmpeg", RecipeVersion: "1", ValidatedClaims: []string{"ass"}}},
		AppliedQuirks:          []playback.AppliedQuirkV3{{ID: "quirk-1", RegistryRevision: "1", Action: "force-remux"}},
		RuntimeCorrections:     []string{"pcm_fallback"},
		RequestedMediaFileID:   42,
		EffectiveMediaFileID:   42,
		SubtitleFidelityPolicy: "preserve_styling",
	}
	record := &playback.AttemptRecordV3{
		RequestedMediaFileID: 42,
		EffectiveMediaFileID: 42,
		CurrentPlanID:        current.PlanID,
		CurrentPlan:          current,
		NormalizedRequest:    playback.StartRequestV3{ClientPlaybackContext: playback.ClientPlaybackContextV3{Output: playback.OutputContextV3{OutputContextID: "9"}}},
	}
	candidate := current
	candidate.Timeline.SourceStartSeconds = 321
	if err := validateSeekReanchorPlanV3(record, &candidate); err != nil {
		t.Fatalf("timeline-only change rejected: %v", err)
	}

	tests := []struct {
		name   string
		mutate func(*playback.PlanV3)
	}{
		{name: "delivery recipe", mutate: func(value *playback.PlanV3) { value.Delivery = playback.DeliveryRemuxProgressiveV3 }},
		{name: "audio channels", mutate: func(value *playback.PlanV3) {
			changed := 6
			value.EffectiveRecipe.AudioChannels = &changed
		}},
		{name: "subtitle artifact format", mutate: func(value *playback.PlanV3) {
			artifact := *value.Subtitle.Artifact
			artifact.Format = "vtt"
			value.Subtitle.Artifact = &artifact
		}},
		{name: "effective version", mutate: func(value *playback.PlanV3) { value.EffectiveMediaFileID = 84 }},
		{name: "track", mutate: func(value *playback.PlanV3) {
			index := 1
			value.SelectedTracks.Audio = &playback.TrackIdentityV3{ID: playback.TrackIDV3(42, "audio", index), Index: &index}
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			drifted := candidate
			test.mutate(&drifted)
			if err := validateSeekReanchorPlanV3(record, &drifted); err == nil {
				t.Fatalf("%s drift was accepted", test.name)
			}
		})
	}
}

func TestFrozenSubtitleIdentityV3RejectsExternalAndEmbeddedInventoryDrift(t *testing.T) {
	file := v3HandlerFixtureFile(t)
	file.ExternalSubtitles = []models.ExternalSubtitle{{Path: "/subs/en.srt", Format: "srt"}, {Path: "/subs/de.srt", Format: "srt"}}
	file.SubtitleTracks = []models.SubtitleTrack{{Index: 3, Codec: "ass"}}
	handler := newKeyedPlaybackHandler(playback.NewSessionManager(0, 0))

	externalIndex := 1 // /subs/de.srt
	externalResult := playback.PlannerResultV3{Plan: &playback.PlanV3{PlanID: "plan:external"}, PlayMethod: playback.PlayDirect, SubtitleTrackIndex: externalIndex, SubtitleTransportTrackIndex: externalIndex}
	externalRecipe, err := handler.freezeExecutableRecipeV3(context.Background(), file, externalResult)
	if err != nil {
		t.Fatalf("freeze external: %v", err)
	}
	if externalRecipe.SubtitleSource != playback.SubtitleSourceExternalV3 || externalRecipe.ExternalSubtitlePath != "/subs/de.srt" {
		t.Fatalf("frozen external identity = %q/%q", externalRecipe.SubtitleSource, externalRecipe.ExternalSubtitlePath)
	}

	embeddedIndex := 2 // combined index of SubtitleTracks[0]
	embeddedResult := playback.PlannerResultV3{Plan: &playback.PlanV3{PlanID: "plan:embedded"}, PlayMethod: playback.PlayDirect, SubtitleTrackIndex: embeddedIndex, SubtitleTransportTrackIndex: 3}
	embeddedRecipe, err := handler.freezeExecutableRecipeV3(context.Background(), file, embeddedResult)
	if err != nil {
		t.Fatalf("freeze embedded: %v", err)
	}
	if embeddedRecipe.SubtitleSource != playback.SubtitleSourceEmbeddedV3 || embeddedRecipe.EmbeddedStreamIndex != 3 {
		t.Fatalf("frozen embedded identity = %q/%d", embeddedRecipe.SubtitleSource, embeddedRecipe.EmbeddedStreamIndex)
	}

	if err := handler.validateFrozenSubtitleIdentityV3(context.Background(), file, externalRecipe); err != nil {
		t.Fatalf("stable external inventory rejected: %v", err)
	}
	if err := handler.validateFrozenSubtitleIdentityV3(context.Background(), file, embeddedRecipe); err != nil {
		t.Fatalf("stable embedded inventory rejected: %v", err)
	}

	// Deleting the first external subtitle shifts every later combined index.
	// The frozen external selection now points past the external segment and
	// the frozen embedded selection resolves one entry early; both must be
	// rejected rather than silently re-resolved to a different artifact.
	file.ExternalSubtitles = file.ExternalSubtitles[1:]
	if err := handler.validateFrozenSubtitleIdentityV3(context.Background(), file, externalRecipe); err == nil {
		t.Fatal("external subtitle deletion was accepted for the frozen external selection")
	}
	if err := handler.validateFrozenSubtitleIdentityV3(context.Background(), file, embeddedRecipe); err == nil {
		t.Fatal("external subtitle deletion was accepted for the frozen embedded selection")
	}
}

// A Cast sender signs the receiver's sidecar subtitle URLs with the st token
// it reads from the plan URL's query, so an attempt whose output is a Cast
// receiver keeps the token in the HLS URL's query, and its relayed playlist
// repeats it on every URI as before. Any other attempt gets the path form, and
// its playlist names no token.
func TestPrepareTransportV3KeepsCastHLSStreamTokenInQuery(t *testing.T) {
	const secret = "test-stream-signing-secret"
	const sessionID = "session-cast"
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/hw-capabilities":
			writeJSON(w, http.StatusOK, playback.HWAccelInfo{Transformations: []playback.TransformationV3{
				{Name: playback.TransformationVideoToH264V3, Executor: playback.ExecutorServerV3, RecipeVersion: playback.TransformationVideoToH264RecipeVersionV3},
				{Name: playback.TransformationAudioToAACV3, Executor: playback.ExecutorServerV3, RecipeVersion: playback.TransformationAudioToAACRecipeVersionV3},
			}})
		case r.Method == http.MethodPost && r.URL.Path == "/transcode/start":
			writeJSON(w, http.StatusAccepted, transcodenode.TranscodeStartResponse{Status: "started"})
		case r.Method == http.MethodDelete:
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer remote.Close()

	for _, test := range []struct {
		name      string
		sinkType  string
		wantQuery bool
	}{
		{name: "cast", sinkType: playback.SinkTypeCastV3, wantQuery: true},
		{name: "local output", sinkType: "local"},
	} {
		t.Run(test.name, func(t *testing.T) {
			handler := newKeyedPlaybackHandler(playback.NewSessionManager(0, 0))
			handler.JWTSecret = secret
			handler.NodeKeys = nodeauthtest.SameKey(secret)
			handler.NodePlanner = staticNodePlannerV3{plan: nodepool.Plan{TranscodeNode: &nodepool.Node{URL: remote.URL}}}
			plan := &playback.PlanV3{
				PlanID:   "plan:" + test.name,
				Delivery: playback.DeliveryTranscodeHLSV3,
				Transformations: []playback.TransformationV3{
					{Name: playback.TransformationVideoToH264V3, Executor: playback.ExecutorServerV3, RecipeVersion: playback.TransformationVideoToH264RecipeVersionV3},
					{Name: playback.TransformationAudioToAACV3, Executor: playback.ExecutorServerV3, RecipeVersion: playback.TransformationAudioToAACRecipeVersionV3},
				},
			}
			var start playback.StartRequestV3
			start.ClientPlaybackContext.Output.SinkType = test.sinkType
			mode := withNativeDeliveryFeaturesV3(headerAuthenticatedMediaV3(nil), start)
			transport, transportErr := handler.prepareTransportV3(httptest.NewRequest(http.MethodPost, "/", nil), &playback.Session{ID: sessionID, UserID: 7, ProfileID: "profile-1"}, v3HandlerFixtureFile(t), playback.PlannerResultV3{Plan: plan, PlayMethod: playback.PlayTranscode, TargetVideoCodec: "h264", TargetAudioCodec: "aac"}, mode)
			if transportErr != nil {
				t.Fatalf("prepare remote HLS: %v", transportErr)
			}
			defer transport.rollback()

			parsed, err := url.Parse(transport.url)
			if err != nil {
				t.Fatal(err)
			}
			pathPrefix := "/playback/transcode/" + sessionID + "/" + streamTokenParam + "/"
			token := parsed.Query().Get(streamTokenParam)
			if test.wantQuery {
				if parsed.IsAbs() || parsed.Path != "/playback/transcode/"+sessionID+"/master.m3u8" || token == "" {
					t.Fatalf("Cast HLS URL = %q, want the ?st= manifest", transport.url)
				}
			} else {
				if parsed.IsAbs() || token != "" || !strings.HasPrefix(parsed.Path, pathPrefix) {
					t.Fatalf("HLS URL = %q, want the path-reference manifest", transport.url)
				}
				token = strings.TrimSuffix(strings.TrimPrefix(parsed.Path, pathPrefix), "/master.m3u8")
			}
			// The plan URL's token is the one a sender signs the session's
			// sidecar subtitle URLs with.
			if claims, err := streamtoken.Verify(token, secret); err != nil || claims.SessionID != sessionID {
				t.Fatalf("plan URL token does not name the session: claims %#v, error %v", claims, err)
			}

		})
	}
}

func TestPrepareLocalTransportV3ReturnsStableTerminalWhenFFmpegExitsBeforeReady(t *testing.T) {
	manager := playback.NewSessionManager(0, 0)
	handler := newKeyedPlaybackHandler(manager)
	handler.PlaybackConfig = playbackTestConfig(writePlaybackTestFFmpegAlwaysFailing(t), t.TempDir())
	file := v3HandlerFixtureFile(t)
	plan := &playback.PlanV3{PlanID: "plan:startup-failure", Delivery: playback.DeliveryTranscodeHLSV3}
	result := playback.PlannerResultV3{
		Plan: plan, PlayMethod: playback.PlayTranscode, TargetVideoCodec: "h264", TargetAudioCodec: "aac", TargetResolution: "720p",
		SubtitleTrackIndex: -1, SubtitleTransportTrackIndex: -1,
	}
	request := httptest.NewRequest(http.MethodPost, "/", nil)
	timeline, timelineErr := handler.prepareTransportTimelineV3(request.Context(), &playback.Session{ID: "session-startup-failure"}, file, result)
	if timelineErr != nil {
		t.Fatalf("prepare timeline: %v", timelineErr)
	}
	transport, transportErr := handler.prepareLocalTransportV3(request, &playback.Session{ID: "session-startup-failure", UserID: 7, ProfileID: "profile-1"}, file, result, timeline, mediaAuthModeV3{})
	if transportErr == nil {
		transport.rollback()
		t.Fatal("failed ffmpeg startup returned a playable transport")
	}
	if transportErr.reason != "transcode_start_failed" || transportErr.retryable {
		t.Fatalf("transport error = %#v, want stable non-retryable startup terminal", transportErr)
	}
	if transportErr.cause == nil || !strings.Contains(transportErr.cause.Error(), "intentional startup failure") {
		t.Fatalf("startup error lost ffmpeg cause: %#v", transportErr)
	}
}

// A per-account cap must not present as server capacity: a busy server means
// wait, a spent allowance means stop the other session. A fresh attempt works
// once that session ends, so both caps stay retryable.
func TestSessionStartErrorV3SeparatesAccountLimitsFromServerCapacity(t *testing.T) {
	for _, tc := range []struct {
		err       error
		reason    string
		retryable bool
	}{
		{err: playback.ErrTooManyStreams, reason: "stream_limit_reached", retryable: true},
		{err: playback.ErrTooManyTranscodes, reason: "transcode_limit_reached", retryable: true},
		{err: playback.ErrTranscodingDisabled, reason: "transcoding_disabled"},
		{err: playback.ErrPlaybackNotAllowed, reason: "policy_denied"},
	} {
		got := sessionStartErrorV3(fmt.Errorf("wrapped: %w", tc.err))
		if got == nil || got.reason != tc.reason || got.retryable != tc.retryable {
			t.Fatalf("sessionStartErrorV3(%v) = %#v, want reason %q retryable %v", tc.err, got, tc.reason, tc.retryable)
		}
	}
}

func TestRemotePlaybackTransportSanitizesNodeURLFromTransportError(t *testing.T) {
	handler := &PlaybackHandler{NodeKeys: nodeauthtest.SameKey("test-secret")}
	_, _, err := handler.startRemotePlaybackTransport(
		context.Background(),
		"http://node-user:node-password@127.0.0.1:1?api_key=node-secret#node-fragment",
		transcodenode.TranscodeStartRequest{},
	)
	if err == nil {
		t.Fatal("startRemotePlaybackTransport() error = nil, want connection failure")
	}
	for _, secret := range []string{"node-user", "node-password", "node-secret", "node-fragment"} {
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("transport error leaked %q: %v", secret, err)
		}
	}
}

func TestSanitizeDiagnosticsV3PreservesPlayerFailureEvidence(t *testing.T) {
	got := sanitizeDiagnosticsV3(map[string]string{
		"error_code":                     "2004",
		"error_code_name":                "ERROR_CODE_PARSING_CONTAINER_MALFORMED",
		"error_cause":                    "ParserException",
		"network_transport":              "wifi",
		"network_metered":                "true",
		"network_validated":              "true",
		"bandwidth_estimate_kbps":        "3500",
		"link_downstream_kbps":           "5000",
		"target_source_position_seconds": "321.5",
		"reason":                         "seek_reanchor",
		"message":                        "must not be persisted",
	})
	if got["error_code"] != "2004" || got["error_code_name"] == "" || got["error_cause"] != "ParserException" {
		t.Fatalf("failure diagnostics = %#v", got)
	}
	if _, ok := got["message"]; ok {
		t.Fatalf("unapproved message persisted: %#v", got)
	}
	for _, key := range []string{"network_transport", "network_metered", "network_validated", "bandwidth_estimate_kbps", "link_downstream_kbps", "target_source_position_seconds", "reason"} {
		if got[key] == "" {
			t.Errorf("client diagnostic %q was stripped: %#v", key, got)
		}
	}
}

func TestRouteEventV3HasPerUserLimitAcrossAttemptIDs(t *testing.T) {
	handler := newKeyedPlaybackHandler(playback.NewSessionManager(0, 0))
	for i := 0; i < 600; i++ {
		attemptID := "attempt-" + strconv.Itoa(i/100)
		if !handler.allowRouteEventV3(7, attemptID) {
			t.Fatalf("event %d was rejected before the user limit", i)
		}
	}
	if handler.allowRouteEventV3(7, "attempt-rotated") {
		t.Fatal("rotating attempt IDs bypassed the per-user limit")
	}
}

func v3HandlerFixtureFile(t *testing.T) *models.MediaFile {
	t.Helper()
	return &models.MediaFile{ID: 42, ContentID: "movie-1", FilePath: writePlaybackTestMediaFile(t, "movie.mp4"), Container: "mp4", CodecVideo: "h264", CodecAudio: "aac", Resolution: "1080p", Bitrate: 8_000, AudioChannels: 2, Duration: 3600, VideoTracks: []models.VideoTrack{{Codec: "h264", Profile: "high", Level: 41, Width: 1920, Height: 1080, FrameRate: "24000/1001", Bitrate: 8_000, BitDepth: 8, VideoRange: "SDR", VideoRangeType: "SDR"}}, AudioTracks: []models.AudioTrack{{Codec: "aac", Channels: 2, Layout: "stereo", Default: true}}}
}

func stubCopySeekAnchorV3(handler *PlaybackHandler) {
	handler.copySeekAnchor = func(_ context.Context, _ string, _ string, requested float64, segmentDuration int) (float64, int, error) {
		return requested, computeStartSegment(requested, segmentDuration), nil
	}
}

// lowerAlternateFileV3 is a 1080p, 8 Mbps version (ID 84) of source's title.
func lowerAlternateFileV3(source *models.MediaFile) *models.MediaFile {
	alternateValue := *source
	alternate := &alternateValue
	alternate.ID = 84
	alternate.Resolution = "1080p"
	alternate.Bitrate = 8_000
	alternate.VideoTracks = append([]models.VideoTrack(nil), source.VideoTracks...)
	alternate.VideoTracks[0].Level = 41
	alternate.VideoTracks[0].Width = 1920
	alternate.VideoTracks[0].Height = 1080
	alternate.VideoTracks[0].Bitrate = 8_000
	return alternate
}

func v3HandlerStartRequest() playback.StartRequestV3 {
	return playback.StartRequestV3{ProtocolVersion: playback.ProtocolV3, ClientFeatures: []string{playback.FeaturePlaybackPlanV3}, FileID: 42, ProfileID: "profile-1", PlaybackAttemptID: "attempt-handler-0001", QualityPreference: "original", SubtitleFidelityPreference: playback.SubtitleFidelityCompatibleV3, Capabilities: playback.ClientCodecCapabilitiesV3{VideoEvidence: playback.EvidenceExactV3, AudioEvidence: playback.EvidenceExactV3, CodecsVideo: []string{"h264"}, CodecsVideoHardware: []string{"h264"}, CodecsAudio: []string{"aac"}, Containers: []string{"mp4"}, MaxResolution: "1080p", VideoDecode: []playback.VideoDecodeCapabilityV3{{Codec: "h264", Profiles: []string{"high"}, Levels: []int{41}, BitDepths: []int{8}, MaxWidth: 1920, MaxHeight: 1080, MaxFrameRate: 60, MaxBitrateKbps: 20_000, Hardware: true}}}, ClientPlaybackContext: playback.ClientPlaybackContextV3{ProtocolVersion: playback.ProtocolV3, FormFactor: "tv", AppVersion: "test", Device: playback.DeviceContextV3{Platform: "android"}, Output: playback.OutputContextV3{OutputContextID: "route-1"}, Deliveries: map[string]playback.DeliveryCapabilityV3{playback.DeliveryClassOriginalHTTPV3: {Enabled: true, SupportedOnDevice: true, Subtitles: playback.DeliverySubtitleCapabilitiesV3{EmbeddedText: true, SidecarText: true}}}}}
}

// repairingProbeEnsurer answers a probe repair with the stored repaired row
// for a file, standing in for a first probe that fills in its metadata.
type repairingProbeEnsurer struct {
	repaired map[int]*models.MediaFile
}

func (e repairingProbeEnsurer) EnsureProbeOnly(ctx context.Context, file *models.MediaFile) (*models.MediaFile, error) {
	return e.EnsureCopySafetyCached(ctx, file)
}

func (e repairingProbeEnsurer) EnsureCopySafetyCached(_ context.Context, file *models.MediaFile) (*models.MediaFile, error) {
	if repaired, ok := e.repaired[file.ID]; ok {
		return repaired, nil
	}
	return file, nil
}

// findAlternateFiles is the one sibling source for every fallback reason, at
// start and at replan, so the access filter applies there.
func TestFindAlternateFilesDropsVersionsTheViewerCannotPlay(t *testing.T) {
	missingSince := time.Now().UTC()
	source := &models.MediaFile{ID: 1, ContentID: "movie-1", MediaFolderID: 1, Resolution: "2160p"}
	files := []*models.MediaFile{
		source,
		{ID: 2, ContentID: "movie-1", MediaFolderID: 2, Resolution: "1080p"},
		{ID: 3, ContentID: "movie-1", MediaFolderID: 1, Resolution: "2160p"},
		{ID: 4, ContentID: "movie-1", MediaFolderID: 1, Resolution: "1080p"},
		{ID: 5, ContentID: "movie-1", MediaFolderID: 1, Resolution: "720p", MissingSince: &missingSince},
	}
	handler := &PlaybackHandler{FileVersionFetcher: testPlaybackFileVersionFetcher{byContent: map[string][]*models.MediaFile{"movie-1": files}}}

	got, err := handler.findAlternateFiles(context.Background(), source, catalog.AccessFilter{AllowedLibraryIDs: []int{1}, MaxPlaybackQuality: access.PlaybackQualityStandard})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].ID != 4 {
		t.Fatalf("alternates = %+v, want only file 4", got)
	}

	got, err = handler.findAlternateFiles(context.Background(), source, catalog.AccessFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 {
		t.Fatalf("unrestricted alternates = %d, want the three present siblings", len(got))
	}
}

func marshalV3StartRequest(t *testing.T, request playback.StartRequestV3) string {
	t.Helper()
	body, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

// proxyLookupPlannerV3 is a session planner whose pool holds the given proxies.
type proxyLookupPlannerV3 struct{ proxies []*nodepool.Node }

func (proxyLookupPlannerV3) PlanSession(string, string, bool, int) nodepool.Plan {
	return nodepool.Plan{}
}

func (p proxyLookupPlannerV3) ProxyNodeByURL(nodeURL string) (*nodepool.Node, bool) {
	for _, node := range p.proxies {
		if node.URL == nodeURL {
			return node, true
		}
	}
	return nil, false
}

// A reused transport keeps the stream URL and media transport the client
// already holds, so both must still be what a fresh preparation would publish
// to this request: the same direct or regular path, and a proxy origin the
// client can still reach.
func TestReusedMediaOriginCurrentV3(t *testing.T) {
	const lanProxy, tailnetOrigin = "http://proxy-1.example", "https://proxy-1.tail.example"
	connected := netaccess.NodeNetworkAccess{"tailscale": {State: netaccess.StateConnected, Origin: tailnetOrigin}}
	apiSession := func(transport string, generation uint64) *playback.Session {
		return &playback.Session{RoutingEgress: string(noderouting.EgressAPI), MediaTransport: transport, PathGeneration: generation}
	}
	proxySession := &playback.Session{
		RoutingEgress: string(noderouting.EgressProxy), RoutingEgressNodeID: 42, RoutingEgressNodeURL: lanProxy, MediaTransport: playback.MediaTransportRegularV3,
	}
	directReady := &directRequestV3{requested: playback.MediaTransportDirectV3, enrolled: true, device: directconn.DeviceDirect{APIReady: true, PathGeneration: 7}}
	regular := &directRequestV3{enrolled: true, device: directconn.DeviceDirect{APIReady: true, PathGeneration: 7}}
	tests := []struct {
		name     string
		session  *playback.Session
		direct   *directRequestV3
		provider string
		proxies  []*nodepool.Node
		url      string
		want     bool
	}{
		{name: "regular API stream", session: apiSession(playback.MediaTransportRegularV3, 0), direct: regular, url: "/api/v2/stream/s", want: true},
		{name: "direct API stream on the same path", session: apiSession(playback.MediaTransportDirectV3, 7), direct: directReady, url: "/api/v2/stream/s", want: true},
		{name: "client leaves the direct path", session: apiSession(playback.MediaTransportDirectV3, 7), direct: regular, url: "/api/v2/stream/s"},
		{name: "direct path changed", session: apiSession(playback.MediaTransportDirectV3, 6), direct: directReady, url: "/api/v2/stream/s"},
		{name: "API session holds an older route than the proxy URL", session: apiSession(playback.MediaTransportRegularV3, 0), direct: regular, url: lanProxy + "/stream/direct/token"},
		{name: "proxy origin unchanged", session: proxySession, direct: regular, proxies: []*nodepool.Node{{ID: 42, Enabled: true, URL: lanProxy}}, url: lanProxy + "/stream/direct/token", want: true},
		{name: "proxy origin on the tailnet path", session: proxySession, direct: regular, provider: "tailscale", proxies: []*nodepool.Node{{ID: 42, Enabled: true, URL: lanProxy, NetworkAccess: connected}}, url: tailnetOrigin + "/stream/direct/token", want: true},
		{name: "client moved to the tailnet path", session: proxySession, direct: regular, provider: "tailscale", proxies: []*nodepool.Node{{ID: 42, Enabled: true, URL: lanProxy, NetworkAccess: connected}}, url: lanProxy + "/stream/direct/token"},
		{name: "proxy registered again at the same URL", session: proxySession, direct: regular, proxies: []*nodepool.Node{{ID: 43, Enabled: true, URL: lanProxy}}, url: lanProxy + "/stream/direct/token"},
		{name: "proxy disabled", session: proxySession, direct: regular, proxies: []*nodepool.Node{{ID: 42, URL: lanProxy}}, url: lanProxy + "/stream/direct/token"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			handler := &PlaybackHandler{NodePlanner: proxyLookupPlannerV3{proxies: test.proxies}}
			ctx := context.WithValue(netaccess.WithPath(t.Context(), netaccess.Path{Provider: test.provider}), directRequestKeyV3{}, test.direct)
			if got := handler.reusedMediaOriginCurrentV3(ctx, test.session, test.url); got != test.want {
				t.Fatalf("reusedMediaOriginCurrentV3() = %t, want %t", got, test.want)
			}
		})
	}
}

func TestDecisionResponseFromAttemptV3NormalizesRequiredArrays(t *testing.T) {
	response := decisionResponseFromAttemptV3(&playback.AttemptRecordV3{
		StartResponse: playback.DecisionResponseV3{
			ProtocolVersion: playback.ProtocolV3,
			Outcome:         playback.OutcomePlayableV3,
			PlaybackPlan:    &playback.PlanV3{},
		},
	})
	raw, err := json.Marshal(response)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte(`"server_features":null`)) {
		t.Fatalf("required server_features encoded as null: %s", raw)
	}
	for _, field := range []string{"transformations", "applied_quirks", "runtime_corrections", "available_qualities", "degradation_warnings", "inventory"} {
		if !bytes.Contains(raw, []byte(`"`+field+`":[]`)) {
			t.Fatalf("required %s did not encode as []: %s", field, raw)
		}
	}
}

// recordingNodePlannerV3 is a planner double that records what the transport
// asked for and whether the reservation was released.
type recordingNodePlannerV3 struct {
	plan             nodepool.Plan
	needsTranscode   bool
	estBitrateKbps   int
	plannedSessionID string
	released         []string
	// releasedProxy records the proxy-half releases: a start that keeps its
	// transcode node but publishes a URL the planned proxy does not serve.
	releasedProxy []string
}

func (p *recordingNodePlannerV3) PlanSession(sessionID, _ string, needsTranscode bool, estBitrateKbps int) nodepool.Plan {
	p.plannedSessionID = sessionID
	p.needsTranscode = needsTranscode
	p.estBitrateKbps = estBitrateKbps
	return p.plan
}

func (p *recordingNodePlannerV3) ReleaseSession(sessionID string) {
	p.released = append(p.released, sessionID)
}

func (p *recordingNodePlannerV3) ReleaseSessionProxy(sessionID string) {
	p.releasedProxy = append(p.releasedProxy, sessionID)
}

// PlanSessionWith mirrors the real planner: the eligibility predicate narrows
// the pool before selection, so a proxy that cannot execute the recipe is
// skipped rather than picked and then rejected.
func (p *recordingNodePlannerV3) PlanSessionWith(sessionID, currentTranscodeURL string, needsTranscode bool, estBitrateKbps int, eligible func(*nodepool.Node) bool) nodepool.Plan {
	plan := p.PlanSession(sessionID, currentTranscodeURL, needsTranscode, estBitrateKbps)
	if eligible == nil {
		return plan
	}
	if !needsTranscode && plan.ProxyNode != nil && !eligible(plan.ProxyNode) {
		return nodepool.Plan{}
	}
	if needsTranscode && plan.TranscodeNode != nil && !eligible(plan.TranscodeNode) {
		return nodepool.Plan{}
	}
	return plan
}

func (p *recordingNodePlannerV3) ProxyNodeURLs() []string {
	if p.plan.ProxyNode == nil {
		return nil
	}
	return []string{p.plan.ProxyNode.URL}
}

func (p *recordingNodePlannerV3) TranscodeNodeURLs() []string {
	if p.plan.TranscodeNode == nil {
		return nil
	}
	return []string{p.plan.TranscodeNode.URL}
}

func identityProxyPlanV3(delivery playback.DeliveryV3, transformations ...playback.TransformationV3) *playback.PlanV3 {
	return &playback.PlanV3{
		PlanID:          "plan:identity-proxy",
		Delivery:        delivery,
		Transformations: transformations,
		Source:          playback.SourceDescriptorV3{BitrateKbps: 5_673},
	}
}

func TestPrepareTransportV3RunsProgressiveRemuxOnTranscodeNodeThroughProxy(t *testing.T) {
	handler := newKeyedPlaybackHandler(playback.NewSessionManager(0, 0))
	handler.JWTSecret = "test-secret"
	handler.NodeKeys = nodeauthtest.SameKey("test-secret")
	stubCopySeekAnchorV3(handler)
	proxyServer := capableProxyStubV3(t)
	transcodeServer := progressiveRemuxExecutionStubV3(t)
	proxy := &nodepool.Node{ID: 42, URL: proxyServer.URL}
	transcode := &nodepool.Node{ID: 84, URL: transcodeServer.URL}
	handler.NodePlanner = &recordingNodePlannerV3{plan: nodepool.Plan{ProxyNode: proxy, TranscodeNode: transcode}}
	recipes := &recordingRecipeCardStoreV3{}
	handler.NodeRecipeStore = recipes
	policy := config.DefaultPlaybackRoutingPolicy()
	policy.RemuxExecution = config.PlaybackExecutionPreferTranscode
	handler.PlaybackConfig = func() config.PlaybackConfig { return config.PlaybackConfig{Routing: policy} }

	plan := identityProxyPlanV3(playback.DeliveryRemuxProgressiveV3)
	transport, transportErr := handler.prepareTransportV3(
		httptest.NewRequest(http.MethodPost, "/", nil),
		&playback.Session{ID: "session-remote-remux", UserID: 7, ProfileID: "profile-1"},
		v3HandlerFixtureFile(t),
		playback.PlannerResultV3{Plan: plan, PlayMethod: playback.PlayRemux, TargetAudioCodec: "aac"}, mediaAuthModeV3{})
	if transportErr != nil {
		t.Fatalf("prepare identity transport: %v", transportErr)
	}
	defer transport.rollback()

	prefix := proxy.URL + "/stream/remux/"
	if !strings.HasPrefix(transport.url, prefix) {
		t.Fatalf("stream URL = %q, want proxy remux URL", transport.url)
	}
	if transport.nodeURL != transcode.URL || transport.transportID == "" ||
		transport.routingExecution != noderouting.ExecutionTranscode || transport.routingExecutorID != transcode.ID ||
		transport.routingEgress != noderouting.EgressProxy || transport.routingEgressID != proxy.ID {
		t.Fatalf("prepared route = %#v, want transcode execution through proxy", transport)
	}
	claims, err := streamtoken.Verify(strings.TrimPrefix(transport.url, prefix), handler.JWTSecret)
	if err != nil {
		t.Fatal(err)
	}
	if claims.TranscodeNode != transcode.URL || claims.TranscodeTransportID != transport.transportID ||
		claims.RoutingExecution != string(noderouting.ExecutionTranscode) || claims.RoutingExecutionNodeID != transcode.ID ||
		claims.RoutingEgressNodeID != proxy.ID {
		t.Fatalf("claims = %#v, want bound transcode-to-proxy route", claims)
	}
	stored, ok := recipes.cards[transport.transportID]
	if !ok || stored.TranscodeTransportID != transport.transportID || stored.RoutingExecutionNodeID != transcode.ID || stored.InputPath == "" {
		t.Fatalf("durable remux authority = %#v, want active transport %q", stored, transport.transportID)
	}
}

// Regression (#3663): a browser can't seek past a progressive remux's lead-in,
// so a short skip played from the keyframe before the target and went back.
// The stream starts at the target only when the process running FFmpeg knows
// how. With an older node the plan has to name the keyframe the stream really
// starts at, or subtitles and progress are off by the lead-in.
func TestWebProgressiveRemuxStartsAtTheRequestedPosition(t *testing.T) {
	const requested, keyframe = 25.5, 19.4
	node := func(features ...string) *nodepool.Node {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, http.StatusOK, playback.HWAccelInfo{TransportFeatures: features})
		}))
		t.Cleanup(server.Close)
		return &nodepool.Node{ID: 42, URL: server.URL}
	}
	const relay, execute, exact = playback.TransportFeatureProgressiveRemuxRelayV1, playback.TransportFeatureProgressiveRemuxExecutionV1, playback.TransportFeatureRemuxExactStartV1
	for _, tc := range []struct {
		name, platform   string
		proxy, transcode *nodepool.Node
		wantOrigin       float64
		duration         int
	}{
		{"served here", "web", nil, nil, requested, 3600},
		// The fixture has no media, so the end of its video can't be read.
		{"perhaps past the end of the video", "web", nil, nil, keyframe, 60},
		{"a native player skips the lead-in itself", "android", nil, nil, keyframe, 3600},
		{"an older proxy", "web", node(relay), nil, keyframe, 3600},
		{"an older transcode node behind a current proxy", "web", node(relay, exact), node(execute), keyframe, 3600},
		{"a current transcode node behind an older proxy", "web", node(relay), node(execute, exact), requested, 3600},
	} {
		t.Run(tc.name, func(t *testing.T) {
			handler := newKeyedPlaybackHandler(playback.NewSessionManager(0, 0))
			handler.JWTSecret = "test-secret"
			handler.NodeRecipeStore = &recordingRecipeCardStoreV3{}
			handler.copySeekAnchor = func(context.Context, string, string, float64, int) (float64, int, error) { return keyframe, 0, nil }
			policy := config.DefaultPlaybackRoutingPolicy()
			if tc.transcode != nil {
				policy.RemuxExecution = config.PlaybackExecutionPreferTranscode
			}
			handler.PlaybackConfig = func() config.PlaybackConfig { return config.PlaybackConfig{Routing: policy} }
			handler.NodePlanner = &recordingNodePlannerV3{plan: nodepool.Plan{ProxyNode: tc.proxy, TranscodeNode: tc.transcode}}
			start := v3HandlerStartRequest()
			start.ClientPlaybackContext.Device.Platform = tc.platform
			mode := withNativeDeliveryFeaturesV3(headerAuthenticatedMediaV3(nil), start)
			// Planning reads each node's capabilities before it picks a route.
			for target, n := range map[nodeauth.Target]*nodepool.Node{nodeauth.TargetProxy: tc.proxy, nodeauth.TargetTranscode: tc.transcode} {
				if n != nil {
					if _, err := handler.lookupRemoteCapabilitiesV3(t.Context(), target, n.URL, false); err != nil {
						t.Fatal(err)
					}
				}
			}
			plan := identityProxyPlanV3(playback.DeliveryRemuxProgressiveV3)
			plan.Timeline.SourceStartSeconds = requested
			file := v3HandlerFixtureFile(t)
			file.Duration = tc.duration
			transport, transportErr := handler.prepareTransportV3(httptest.NewRequest(http.MethodPost, "/", nil),
				&playback.Session{ID: "session-exact-start", UserID: 7, ProfileID: "profile-1"}, file,
				playback.PlannerResultV3{Plan: plan, PlayMethod: playback.PlayRemux, TargetAudioCodec: "aac"}, mode)
			if transportErr != nil {
				t.Fatal(transportErr)
			}
			defer transport.rollback()
			if served := tc.proxy != nil && strings.HasPrefix(transport.url, tc.proxy.URL); served != (tc.proxy != nil) {
				t.Fatalf("stream url = %q, want it served by proxy %v", transport.url, tc.proxy)
			}
			parsed, err := url.Parse(transport.url)
			if err != nil {
				t.Fatal(err)
			}
			if got := playback.RemuxStartsExactly(parsed.Query()); got != (tc.wantOrigin == requested) {
				t.Errorf("stream url = %q, exact start = %v", transport.url, got)
			}
			timeline := plan.Timeline
			if timeline.StreamOriginSeconds != tc.wantOrigin || timeline.TimelineOffsetSeconds != tc.wantOrigin ||
				*timeline.SeekWindowStartSeconds != tc.wantOrigin || timeline.PlayerStartSeconds != requested-tc.wantOrigin {
				t.Errorf("timeline = %+v, want origin %v", timeline, tc.wantOrigin)
			}
		})
	}
}

// capableProxyStubV3 is a proxy that advertises the audio_to_aac and DV strip
// recipes, mirroring the /hw-capabilities endpoint a real proxy now serves.
func capableProxyStubV3(t *testing.T) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/hw-capabilities" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		writeJSON(w, http.StatusOK, playback.HWAccelInfo{
			TransportFeatures: []string{playback.TransportFeatureProgressiveRemuxRelayV1},
			Transformations: []playback.TransformationV3{
				{Name: playback.TransformationAudioToAACV3, Executor: playback.ExecutorServerV3, RecipeVersion: playback.TransformationAudioToAACRecipeVersionV3},
				{Name: playback.TransformationServerDV7HDR10V3, Executor: playback.ExecutorServerV3, RecipeVersion: playback.TransformationServerDV7HDR10RecipeVersionV3},
			},
		})
	}))
	t.Cleanup(server.Close)
	return server
}

func progressiveRemuxExecutionStubV3(t *testing.T) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/hw-capabilities" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		writeJSON(w, http.StatusOK, playback.HWAccelInfo{
			TransportFeatures: []string{playback.TransportFeatureProgressiveRemuxExecutionV1},
		})
	}))
	t.Cleanup(server.Close)
	return server
}

func TestPrepareTransportV3MarksProxySessionsAsRemotelyTransported(t *testing.T) {
	manager := playback.NewSessionManager(0, 0)
	handler := newKeyedPlaybackHandler(manager)
	handler.JWTSecret = "test-secret"
	handler.NodeKeys = nodeauthtest.SameKey("test-secret")
	handler.NodePlanner = &recordingNodePlannerV3{plan: nodepool.Plan{ProxyNode: &nodepool.Node{URL: "http://proxy-1"}}}

	session, err := manager.StartSession(7, "profile-1", 42, playback.PlayDirect, false)
	if err != nil {
		t.Fatalf("start session: %v", err)
	}

	transport, transportErr := handler.prepareTransportV3(
		httptest.NewRequest(http.MethodPost, "/", nil),
		session,
		v3HandlerFixtureFile(t),
		playback.PlannerResultV3{Plan: identityProxyPlanV3(playback.DeliveryOriginalHTTPV3), PlayMethod: playback.PlayDirect}, mediaAuthModeV3{})
	if transportErr != nil {
		t.Fatalf("prepare identity transport: %v", transportErr)
	}
	transport.commit()

	// The client talks to the proxy, so this server sees no transport request.
	// Without the remote-transport mark the idle sweep would reap a healthy
	// stream as soon as heartbeats lapsed.
	if expired := manager.CleanInactive(time.Nanosecond, time.Nanosecond); len(expired) != 0 {
		t.Fatalf("expired %d proxy-served sessions, want them preserved", len(expired))
	}
	if _, err := manager.GetSession(session.ID); err != nil {
		t.Fatalf("proxy-served session was reaped: %v", err)
	}
}

// waitForCachedNodeCapabilitiesV3 returns the first successful cache entry the
// background refresh installs for nodeURL.
func waitForCachedNodeCapabilitiesV3(t *testing.T, handler *PlaybackHandler, nodeURL string) v3NodeCapabilityCache {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		handler.v3NodeCapabilitiesMu.Lock()
		entry, ok := handler.v3NodeCapabilities[transcodeCapabilityKey(nodeURL)]
		handler.v3NodeCapabilitiesMu.Unlock()
		if ok && entry.err == nil {
			return entry
		}
		time.Sleep(5 * time.Millisecond) //nolint:forbidigo // polls until the asynchronous write lands
	}
	t.Fatal("no node capability report was cached before the deadline")
	return v3NodeCapabilityCache{}
}

// A report fetched before the health sweep reported the node's hardware changed
// must not be installed after the invalidation that change fired, and the
// invalidation still owes a re-probe: a cache that outlives the hardware it
// describes plans transcodes onto a GPU that is gone.
func TestRefreshNodeCapabilitiesDropsReportFetchedBeforeInvalidation(t *testing.T) {
	var requests atomic.Int64
	firstRequest := make(chan struct{})
	release := make(chan struct{})
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		transformation := "post_change"
		if requests.Add(1) == 1 {
			close(firstRequest)
			<-release
			transformation = "pre_change"
		}
		_ = json.NewEncoder(w).Encode(playback.HWAccelInfo{
			Transformations: []playback.TransformationV3{{Name: transformation}},
		})
	}))
	defer remote.Close()

	handler := newKeyedPlaybackHandler(playback.NewSessionManager(0, 0))
	handler.refreshRemoteCapabilitiesV3(transcodeCapabilityKey(remote.URL))
	<-firstRequest

	// The sweep's callback lands while the earlier probe is still outstanding.
	handler.RefreshNodeCapabilitiesV3(remote.URL)
	close(release)

	entry := waitForCachedNodeCapabilitiesV3(t, handler, remote.URL)
	if len(entry.transformations) != 1 || entry.transformations[0].Name != "post_change" {
		t.Fatalf("cached transformations = %v, want the report fetched after the invalidation", entry.transformations)
	}
	if got := requests.Load(); got != 2 {
		t.Fatalf("node was probed %d time(s), want the invalidation's own re-probe and no more", got)
	}
}

func TestSavedProgressV3PropagatesProgressReadFailure(t *testing.T) {
	wantErr := errors.New("progress store unavailable")
	handler := newKeyedPlaybackHandler(playback.NewSessionManager(0, 0))
	handler.StoreProvider = testUserStoreProvider{store: failingProgressStoreV3{err: wantErr}}
	file := &models.MediaFile{ContentID: "movie-1"}

	if _, err := handler.savedProgressV3(context.Background(), 1, "profile-1", file); !errors.Is(err, wantErr) {
		t.Fatalf("savedProgressV3 error = %v, want %v", err, wantErr)
	}
}

func TestStartPlaybackV2CommitsStartSideEffectsOnce(t *testing.T) {
	file := v3HandlerFixtureFile(t)
	file.EpisodeID = "episode-1"
	file.MediaFolderID = 7
	scrobbler := &recordingPlaybackWatchScrobbler{}
	handler := newKeyedPlaybackHandler(playback.NewSessionManager(0, 0), testPlaybackFileResolver{file: file})
	handler.SettingsRepo = &mutablePlaybackSettingsV3{values: map[string]string{}}
	handler.ItemAccess = allowAllPlaybackItemAccess{}
	handler.EpisodeLookup = testEpisodeLookup{episode: &models.Episode{ContentID: file.EpisodeID, SeriesID: "series-1"}}
	handler.WatchScrobbler = scrobbler

	startRequest := v3HandlerStartRequest()
	position := 37.0
	startRequest.StartPosition = &position
	body := marshalV3StartRequest(t, startRequest)
	start := func() playback.DecisionResponseV3 {
		response := startPlayableDecisionV2(t, handler, body)
		return response
	}
	first := start()
	second := start()
	if first.SessionID != second.SessionID {
		t.Fatalf("idempotent replay session = %q, want %q", second.SessionID, first.SessionID)
	}
	handler.waitForPlaybackStartSideEffectsV3(context.Background(), first.SessionID)
	if len(scrobbler.starts) != 1 {
		t.Fatalf("start scrobbles = %d, want 1", len(scrobbler.starts))
	}
	event := scrobbler.starts[0]
	if event.PlaybackSessionID != first.SessionID || event.MediaItemID != file.EpisodeID || event.PositionSeconds != position || event.DurationSeconds != float64(file.Duration) {
		t.Fatalf("start scrobble = %#v", event)
	}
}

func TestStartPlaybackV2RejectsAttemptReplayFromAnotherDevice(t *testing.T) {
	manager := playback.NewSessionManager(0, 0)
	handler := newKeyedPlaybackHandler(manager, testPlaybackFileResolver{file: v3HandlerFixtureFile(t)})
	handler.SettingsRepo = &mutablePlaybackSettingsV3{values: map[string]string{}}
	handler.ItemAccess = allowAllPlaybackItemAccess{}
	body := marshalV3StartRequest(t, v3HandlerStartRequest())

	start := func(deviceID string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/api/v2/playback/start", strings.NewReader(body)).WithContext(newAuthorizedPlaybackContext())
		req.Header.Set(deviceIDHeader, deviceID)
		rr := httptest.NewRecorder()
		serveStartPlaybackV2(t, handler, rr, req)
		return rr
	}

	first := start("  living-room  ")
	sameDevice := start("living-room")
	otherDevice := start("bedroom")
	if first.Code != http.StatusCreated || sameDevice.Code != http.StatusCreated {
		t.Fatalf("same-device statuses = %d, %d; first=%s replay=%s", first.Code, sameDevice.Code, first.Body.String(), sameDevice.Body.String())
	}
	if first.Body.String() != sameDevice.Body.String() {
		t.Fatalf("normalized same-device replay changed response:\nfirst=%s\nreplay=%s", first.Body.String(), sameDevice.Body.String())
	}
	if otherDevice.Code != http.StatusConflict || !strings.Contains(otherDevice.Body.String(), "playback_attempt_reused") {
		t.Fatalf("other-device status = %d, body = %s", otherDevice.Code, otherDevice.Body.String())
	}
	if got := len(manager.AllSessions()); got != 1 {
		t.Fatalf("sessions = %d, want 1", got)
	}
}

func TestReplanPlaybackV2CannotDowngradeHeaderAuthenticatedAttempt(t *testing.T) {
	file := v3HandlerFixtureFile(t)
	manager := playback.NewSessionManager(0, 0)
	handler := newKeyedPlaybackHandler(manager, testPlaybackFileResolver{file: file})
	handler.JWTSecret = "test-stream-signing-secret"
	handler.NodeKeys = nodeauthtest.SameKey("test-stream-signing-secret")
	handler.SettingsRepo = &mutablePlaybackSettingsV3{values: map[string]string{"allow_4k_transcode": "true"}}
	handler.ItemAccess = allowAllPlaybackItemAccess{}

	start := v3HandlerStartRequest()
	start.ClientFeatures = append(start.ClientFeatures, playback.FeatureHeaderAuthenticatedMediaV3)
	started := startPlayableDecisionV2(t, handler, marshalV3StartRequest(t, start))

	nextContext := start.ClientPlaybackContext
	nextContext.Output.OutputContextID = "route-2"
	replanned := replanPlaybackDecisionV2(t, handler, started.SessionID, playback.ReplanRequestV3{
		ProtocolVersion:       playback.ProtocolV3,
		ClientFeatures:        []string{}, // explicit attempted downgrade
		Operation:             playback.ReplanOperationOutputChangeV3,
		PlaybackAttemptID:     start.PlaybackAttemptID,
		ReplanRequestID:       "header-auth-replan-0001",
		FailedPlanID:          started.PlaybackPlan.PlanID,
		PlanAttemptID:         "header-auth-attempt-0001",
		PlanAttemptKey:        started.PlaybackPlan.PlanAttemptKey,
		AttemptCount:          1,
		PositionSeconds:       12,
		SelectedTracks:        started.PlaybackPlan.SelectedTracks,
		Capabilities:          start.Capabilities,
		ClientPlaybackContext: nextContext,
	})
	if replanned.PlaybackPlan == nil {
		t.Fatalf("replan = %#v", replanned)
	}
	parsed, err := url.Parse(replanned.PlaybackPlan.Stream.URL)
	if err != nil || parsed.IsAbs() || parsed.Query().Get(streamTokenParam) != "" || strings.Contains(parsed.Path, "/"+streamTokenParam+"/") {
		t.Fatalf("replan URL = %q, want tokenless API-local route (parse error %v)", replanned.PlaybackPlan.Stream.URL, err)
	}
	record, err := handler.PlanStoreV3.GetAttempt(context.Background(), started.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	if !playback.HasFeatureV3(record.NormalizedRequest.ClientFeatures, playback.FeatureHeaderAuthenticatedMediaV3) {
		t.Fatalf("durable client features = %v, secure transport mode was downgraded", record.NormalizedRequest.ClientFeatures)
	}
}

func TestStartPlaybackV2PersistsAndReplaysTerminalDecision(t *testing.T) {
	file := v3HandlerFixtureFile(t)
	handler := newKeyedPlaybackHandler(playback.NewSessionManager(0, 0), testPlaybackFileResolver{file: file})
	handler.SettingsRepo = &mutablePlaybackSettingsV3{values: map[string]string{"transcode_enabled": "false"}}
	handler.ItemAccess = allowAllPlaybackItemAccess{}
	request := v3HandlerStartRequest()
	request.Capabilities.CodecsVideo = nil
	request.Capabilities.CodecsVideoHardware = nil
	request.Capabilities.VideoDecode = nil
	request.Capabilities.Containers = nil
	body := marshalV3StartRequest(t, request)

	start := func(payload string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/v2/playback/start", strings.NewReader(payload)).WithContext(newAuthorizedPlaybackContext())
		rr := httptest.NewRecorder()
		serveStartPlaybackV2(t, handler, rr, req)
		return rr
	}
	first := start(body)
	second := start(body)
	if first.Code != http.StatusCreated || second.Code != http.StatusCreated {
		t.Fatalf("terminal statuses = %d, %d; first=%s second=%s", first.Code, second.Code, first.Body.String(), second.Body.String())
	}
	if first.Body.String() != second.Body.String() {
		t.Fatalf("terminal replay changed body:\nfirst %s\nsecond %s", first.Body.String(), second.Body.String())
	}
	var response playback.DecisionResponseV3
	if err := json.Unmarshal(first.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if response.Terminal == nil || response.PlaybackPlan != nil {
		t.Fatalf("response = %#v, want terminal", response)
	}
	record, err := handler.PlanStoreV3.GetAttemptByPlaybackAttemptID(context.Background(), request.PlaybackAttemptID)
	if err != nil {
		t.Fatal(err)
	}
	if record.SessionID != "" || record.StartResponse.Terminal == nil || record.RequestDigest == "" {
		t.Fatalf("terminal attempt = %#v", record)
	}

	changed := request
	changed.QualityPreference = "auto"
	conflict := start(marshalV3StartRequest(t, changed))
	if conflict.Code != http.StatusConflict {
		t.Fatalf("changed request status = %d, body = %s", conflict.Code, conflict.Body.String())
	}
}

func TestStartPlaybackV2RejectsProfileMismatch(t *testing.T) {
	manager := playback.NewSessionManager(0, 0)
	handler := newKeyedPlaybackHandler(manager, testPlaybackFileResolver{file: v3HandlerFixtureFile(t)})
	handler.SettingsRepo = &mutablePlaybackSettingsV3{values: map[string]string{}}
	request := v3HandlerStartRequest()
	request.ProfileID = "profile-other"
	req := httptest.NewRequest(http.MethodPost, "/api/v2/playback/start", strings.NewReader(marshalV3StartRequest(t, request))).WithContext(newAuthorizedPlaybackContext())
	rr := httptest.NewRecorder()
	serveStartPlaybackV2(t, handler, rr, req)
	if rr.Code != http.StatusBadRequest || len(manager.AllSessions()) != 0 {
		t.Fatalf("status = %d, sessions = %d, body = %s", rr.Code, len(manager.AllSessions()), rr.Body.String())
	}
}

func TestReplanPlaybackV2UpdatesSelectedAudioAndReplaysIdempotently(t *testing.T) {
	file := v3HandlerFixtureFile(t)
	file.AudioTracks = append(file.AudioTracks, models.AudioTrack{Codec: "aac", Channels: 2, Layout: "stereo", Language: "spa"})
	manager := playback.NewSessionManager(0, 0)
	handler := newKeyedPlaybackHandler(manager, testPlaybackFileResolver{file: file})
	handler.JWTSecret = "test-secret"
	handler.NodeKeys = nodeauthtest.SameKey("test-secret")
	stubCopySeekAnchorV3(handler)
	handler.SettingsRepo = &mutablePlaybackSettingsV3{values: map[string]string{"allow_4k_transcode": "true"}}
	handler.ItemAccess = allowAllPlaybackItemAccess{}
	startRequest := v3HandlerStartRequest()
	startRequest.ClientPlaybackContext.Deliveries[playback.DeliveryClassProgressiveV3] = playback.DeliveryCapabilityV3{Enabled: true, SupportedOnDevice: true}
	startRequest.ClientFeatures = append(startRequest.ClientFeatures, playback.FeatureClientVideoTransforms)
	delivery := startRequest.ClientPlaybackContext.Deliveries[playback.DeliveryClassOriginalHTTPV3]
	delivery.Transformations = []playback.TransformationV3{{Name: playback.ClientDV7ToDV81V3, Executor: playback.ExecutorClientV3, RecipeVersion: playback.ClientDVTransformVersionV3}}
	startRequest.ClientPlaybackContext.Deliveries[playback.DeliveryClassOriginalHTTPV3] = delivery
	startBody := marshalV3StartRequest(t, startRequest)
	started := startPlaybackDecisionV2(t, handler, startBody)
	if started.PlaybackPlan == nil {
		t.Fatal("start returned no plan")
	}
	originalSession, err := manager.GetSession(started.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	originalClaims := streamClaimsFromPlanURL(t, started.PlaybackPlan.Stream.URL, handler.JWTSecret)
	if originalClaims.OriginalStartedAtUnixNano != originalSession.StartedAt.UnixNano() {
		t.Fatalf("start ostn = %d, want %d", originalClaims.OriginalStartedAtUnixNano, originalSession.StartedAt.UnixNano())
	}
	audioIndex := 1
	bandwidthEstimate := 3_500
	bandwidthCap := 10_000
	failedKey := playback.PlanAttemptKeyV3(*started.PlaybackPlan, startRequest.ClientPlaybackContext.Output.OutputContextID, nil)
	replan := playback.ReplanRequestV3{ProtocolVersion: playback.ProtocolV3, PlaybackAttemptID: startRequest.PlaybackAttemptID, ReplanRequestID: "replan-0001", FailedPlanID: started.PlaybackPlan.PlanID, PlanAttemptID: "plan-attempt-0001", PlanAttemptKey: failedKey, AttemptedPlanKeys: []string{failedKey}, AttemptCount: 1, QualityPreference: "original", PositionSeconds: 12, Metered: true, BandwidthEstimateKbps: &bandwidthEstimate, BandwidthCapKbps: &bandwidthCap, SelectedTracks: playback.SelectedTracksV3{Audio: &playback.TrackIdentityV3{ID: playback.TrackIDV3(file.ID, "audio", audioIndex), Index: &audioIndex}}, Failure: playback.FailureV3{Classification: "audio_renderer_error"}, Capabilities: startRequest.Capabilities, ClientPlaybackContext: startRequest.ClientPlaybackContext}
	replan.ClientPlaybackContext.AppBuild = "nightly\x00secret"
	replan.ClientPlaybackContext.AppChannel = "beta\x00secret"
	replanBody, err := json.Marshal(replan)
	if err != nil {
		t.Fatal(err)
	}

	call := func() playback.DecisionResponseV3 {
		rr := replanPlaybackRecorderV2(t, handler, started.SessionID, replanBody)
		if rr.Code != http.StatusOK {
			t.Fatalf("replan status = %d, body = %s", rr.Code, rr.Body.String())
		}
		var response playback.DecisionResponseV3
		if err := json.Unmarshal(rr.Body.Bytes(), &response); err != nil {
			t.Fatal(err)
		}
		return response
	}
	first := call()
	second := call()
	if first.PlaybackPlan == nil || second.PlaybackPlan == nil || first.PlaybackPlan.PlanID != second.PlaybackPlan.PlanID {
		t.Fatalf("first=%#v second=%#v", first, second)
	}
	replanClaims := streamClaimsFromPlanURL(t, first.PlaybackPlan.Stream.URL, handler.JWTSecret)
	if replanClaims.OriginalStartedAtUnixNano != originalSession.StartedAt.UnixNano() {
		t.Fatalf("replan ostn = %d, want original %d", replanClaims.OriginalStartedAtUnixNano, originalSession.StartedAt.UnixNano())
	}
	session, err := manager.GetSession(started.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	if session.AudioTrackIndex != audioIndex {
		t.Fatalf("audio index = %d, want %d", session.AudioTrackIndex, audioIndex)
	}
	record, err := handler.PlanStoreV3.GetAttempt(context.Background(), started.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	if !record.NormalizedRequest.Metered || record.NormalizedRequest.BandwidthEstimateKbps == nil || *record.NormalizedRequest.BandwidthEstimateKbps != bandwidthEstimate ||
		record.NormalizedRequest.BandwidthCapKbps == nil || *record.NormalizedRequest.BandwidthCapKbps != bandwidthCap {
		t.Fatalf("stored replan network evidence = %#v", record.NormalizedRequest)
	}
	if !playback.HasFeatureV3(record.NormalizedRequest.ClientFeatures, playback.FeatureClientVideoTransforms) {
		t.Fatalf("omitted replan client_features lost durable start features: %#v", record.NormalizedRequest.ClientFeatures)
	}
	if got := record.NormalizedRequest.ClientPlaybackContext.AppBuild; got != "nightlysecret" {
		t.Fatalf("stored normalized app_build = %q, want %q", got, "nightlysecret")
	}
	if got := record.NormalizedRequest.ClientPlaybackContext.AppChannel; got != "betasecret" {
		t.Fatalf("stored normalized app_channel = %q, want %q", got, "betasecret")
	}
	retried := startPlayableDecisionV2(t, handler, startBody)
	if retried.PlaybackPlan.PlanID != started.PlaybackPlan.PlanID {
		t.Fatalf("start replay plan = %q, want original %q", retried.PlaybackPlan.PlanID, started.PlaybackPlan.PlanID)
	}
	replan.PositionSeconds++
	conflictRR := replanPlaybackRequestRecorderV2(t, handler, started.SessionID, replan)
	if conflictRR.Code != http.StatusConflict || !strings.Contains(conflictRR.Body.String(), "idempotency_key_reused") {
		t.Fatalf("conflict status = %d, body = %s", conflictRR.Code, conflictRR.Body.String())
	}
}

func TestReplanPlaybackV2FailureDoesNotReplaceDurableStartDecision(t *testing.T) {
	file := v3HandlerFixtureFile(t)
	manager := playback.NewSessionManager(0, 0)
	handler := newKeyedPlaybackHandler(manager, testPlaybackFileResolver{file: file})
	handler.ItemAccess = allowAllPlaybackItemAccess{}
	startRequest := v3HandlerStartRequest()
	startBody := marshalV3StartRequest(t, startRequest)
	started := startPlayableDecisionV2(t, handler, startBody)

	currentKey := playback.PlanAttemptKeyV3(*started.PlaybackPlan, startRequest.ClientPlaybackContext.Output.OutputContextID, nil)
	handler.fileResolver = testPlaybackFileResolver{}
	replan := playback.ReplanRequestV3{
		ProtocolVersion:       playback.ProtocolV3,
		Operation:             playback.ReplanOperationFailureRecoveryV3,
		PlaybackAttemptID:     startRequest.PlaybackAttemptID,
		ReplanRequestID:       "failed-replan-0001",
		FailedPlanID:          started.PlaybackPlan.PlanID,
		PlanAttemptID:         "plan-attempt-failed-0001",
		PlanAttemptKey:        currentKey,
		AttemptedPlanKeys:     []string{currentKey},
		AttemptCount:          1,
		PositionSeconds:       12,
		Failure:               playback.FailureV3{Classification: "decoder_failure"},
		Capabilities:          startRequest.Capabilities,
		ClientPlaybackContext: startRequest.ClientPlaybackContext,
	}
	failed := replanPlaybackDecisionV2(t, handler, started.SessionID, replan)
	if failed.Terminal == nil || failed.Terminal.Reason != "source_unavailable" {
		t.Fatalf("failed replan response = %#v", failed)
	}

	record, err := handler.PlanStoreV3.GetAttempt(context.Background(), started.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	if record.CurrentReplanRequestID != replan.ReplanRequestID {
		t.Fatalf("current replan request id = %q, want completed terminal %q", record.CurrentReplanRequestID, replan.ReplanRequestID)
	}
	if record.StartResponse.PlaybackPlan == nil || record.StartResponse.PlaybackPlan.PlanID != started.PlaybackPlan.PlanID || record.StartResponse.Terminal != nil {
		t.Fatalf("durable start response changed after failed replan: %#v", record.StartResponse)
	}
	replayedTerminal := replanPlaybackDecisionV2(t, handler, started.SessionID, replan)
	if replayedTerminal.Terminal == nil || replayedTerminal.Terminal.Reason != failed.Terminal.Reason {
		t.Fatalf("terminal replan replay = %#v, want %#v", replayedTerminal, failed)
	}

	replayed := startPlayableDecisionV2(t, handler, startBody)
	if replayed.PlaybackPlan.PlanID != started.PlaybackPlan.PlanID || replayed.Terminal != nil {
		t.Fatalf("start replay = %#v, want original plan %q", replayed, started.PlaybackPlan.PlanID)
	}
}

func TestReplanPlaybackV2RollsBackLiveSessionWhenPersistenceFails(t *testing.T) {
	file := v3HandlerFixtureFile(t)
	file.AudioTracks = append(file.AudioTracks, models.AudioTrack{Codec: "aac", Channels: 2, Layout: "stereo", Language: "spa"})
	manager := playback.NewSessionManager(0, 0)
	handler := newKeyedPlaybackHandler(manager, testPlaybackFileResolver{file: file})
	handler.SettingsRepo = &mutablePlaybackSettingsV3{values: map[string]string{"allow_4k_transcode": "true"}}
	handler.ItemAccess = allowAllPlaybackItemAccess{}
	startRequest := v3HandlerStartRequest()
	started := startPlayableDecisionV2(t, handler, marshalV3StartRequest(t, startRequest))
	beforeSession, err := manager.GetSession(started.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	beforeRecord, err := handler.PlanStoreV3.GetAttempt(context.Background(), started.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	underlyingStore := handler.PlanStoreV3
	handler.PlanStoreV3 = &failingCompletePlanStoreV3{PlanStoreV3: underlyingStore}

	audioIndex := 1
	failedKey := playback.PlanAttemptKeyV3(*started.PlaybackPlan, startRequest.ClientPlaybackContext.Output.OutputContextID, nil)
	replan := playback.ReplanRequestV3{
		ProtocolVersion:   playback.ProtocolV3,
		PlaybackAttemptID: startRequest.PlaybackAttemptID,
		ReplanRequestID:   "replan-rollback-0001",
		FailedPlanID:      started.PlaybackPlan.PlanID,
		PlanAttemptID:     "plan-attempt-rollback-0001",
		PlanAttemptKey:    failedKey,
		AttemptedPlanKeys: []string{failedKey},
		AttemptCount:      1,
		QualityPreference: "original",
		PositionSeconds:   12,
		SelectedTracks: playback.SelectedTracksV3{Audio: &playback.TrackIdentityV3{
			ID: playback.TrackIDV3(file.ID, "audio", audioIndex), Index: &audioIndex,
		}},
		Failure:               playback.FailureV3{Classification: "audio_renderer_error"},
		Capabilities:          startRequest.Capabilities,
		ClientPlaybackContext: startRequest.ClientPlaybackContext,
	}
	body, err := json.Marshal(replan)
	if err != nil {
		t.Fatal(err)
	}
	rr := replanPlaybackRecorderV2(t, handler, started.SessionID, body)
	if rr.Code != http.StatusInternalServerError {
		t.Fatalf("replan status = %d, body = %s", rr.Code, rr.Body.String())
	}

	afterSession, err := manager.GetSession(started.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	if afterSession.MediaFileID != beforeSession.MediaFileID || afterSession.AudioTrackIndex != beforeSession.AudioTrackIndex ||
		afterSession.PlayMethod != beforeSession.PlayMethod || afterSession.TranscodeNodeURL != beforeSession.TranscodeNodeURL {
		t.Fatalf("live session was not rolled back: before=%#v after=%#v", beforeSession, afterSession)
	}
	afterRecord, err := underlyingStore.GetAttempt(context.Background(), started.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	if afterRecord.CurrentPlanID != beforeRecord.CurrentPlanID || afterRecord.CurrentReplanRequestID != beforeRecord.CurrentReplanRequestID {
		t.Fatalf("durable attempt changed after failed commit: before=%#v after=%#v", beforeRecord, afterRecord)
	}
}

func TestReplanPlaybackV2SeekReanchorKeepsCurrentRecipeEligible(t *testing.T) { //nolint:funlen,gocyclo // ported unchanged from the retired v1 handler test
	file := v3HandlerFixtureFile(t)
	file.SubtitleTracks = []models.SubtitleTrack{{Index: 0, Codec: "ass", Language: "eng"}}
	manager := playback.NewSessionManager(0, 0)
	handler := newKeyedPlaybackHandler(manager, testPlaybackFileResolver{file: file})
	handler.SettingsRepo = &mutablePlaybackSettingsV3{values: map[string]string{"allow_4k_transcode": "false"}}
	handler.ItemAccess = allowAllPlaybackItemAccess{}
	startRequest := v3HandlerStartRequest()
	subtitleIndex := 0
	startRequest.SubtitleTrackID = playback.TrackIDV3(file.ID, "subtitle", subtitleIndex)
	startRequest.SubtitleTrackIndex = &subtitleIndex
	started := startPlaybackDecisionV2(t, handler, marshalV3StartRequest(t, startRequest))
	if started.PlaybackPlan == nil {
		t.Fatal("start returned no plan")
	}
	if started.PlaybackPlan.Subtitle.Artifact == nil || started.PlaybackPlan.Subtitle.Artifact.Format != "ass" {
		t.Fatalf("start returned no ASS artifact: %#v", started.PlaybackPlan.Subtitle)
	}
	if err := manager.UpdateProgress(started.SessionID, 12, true); err != nil {
		t.Fatal(err)
	}
	currentKey := playback.PlanAttemptKeyV3(*started.PlaybackPlan, startRequest.ClientPlaybackContext.Output.OutputContextID, nil)
	reanchor := playback.ReplanRequestV3{
		ProtocolVersion: playback.ProtocolV3, Operation: playback.ReplanOperationSeekReanchorV3,
		PlaybackAttemptID: startRequest.PlaybackAttemptID,
		ReplanRequestID:   "seek-reanchor-0001", FailedPlanID: started.PlaybackPlan.PlanID,
		PlanAttemptID: "plan-attempt-seek-0001", PlanAttemptKey: currentKey,
		// Clients may include the current key defensively. A seek reanchor must
		// ignore it because the recipe did not fail.
		AttemptedPlanKeys: []string{currentKey}, AttemptCount: 1,
		QualityPreference: "original", PositionSeconds: 321,
		SelectedTracks: started.PlaybackPlan.SelectedTracks,
		Failure:        playback.FailureV3{},
		Capabilities:   startRequest.Capabilities, ClientPlaybackContext: startRequest.ClientPlaybackContext,
	}
	body, err := json.Marshal(reanchor)
	if err != nil {
		t.Fatal(err)
	}
	call := func() playback.DecisionResponseV3 {
		rr := replanPlaybackRecorderV2(t, handler, started.SessionID, body)
		if rr.Code != http.StatusOK {
			t.Fatalf("reanchor status = %d, body = %s", rr.Code, rr.Body.String())
		}
		var response playback.DecisionResponseV3
		if err := json.Unmarshal(rr.Body.Bytes(), &response); err != nil {
			t.Fatal(err)
		}
		return response
	}
	first := call()
	second := call()
	for index, response := range []playback.DecisionResponseV3{first, second} {
		if response.PlaybackPlan == nil || response.SessionID != started.SessionID ||
			response.PlaybackPlan.SessionID != started.SessionID ||
			response.PlaybackPlan.PlanID != started.PlaybackPlan.PlanID ||
			response.PlaybackPlan.RequestedMediaFileID != started.PlaybackPlan.RequestedMediaFileID ||
			response.PlaybackPlan.EffectiveMediaFileID != started.PlaybackPlan.EffectiveMediaFileID ||
			!sameSelectedTracksV3(response.PlaybackPlan.SelectedTracks, started.PlaybackPlan.SelectedTracks) ||
			response.PlaybackPlan.Timeline.SourceStartSeconds != 321 ||
			playback.PlanAttemptKeyV3(*response.PlaybackPlan, startRequest.ClientPlaybackContext.Output.OutputContextID, nil) != currentKey {
			t.Fatalf("reanchored response %d = %#v", index, response.PlaybackPlan)
		}
		if response.PlaybackPlan.Subtitle.Artifact == nil ||
			response.PlaybackPlan.Subtitle.Artifact.Format != started.PlaybackPlan.Subtitle.Artifact.Format ||
			response.PlaybackPlan.Subtitle.Artifact.MIMEType != started.PlaybackPlan.Subtitle.Artifact.MIMEType {
			t.Fatalf("reanchored response %d changed the ASS artifact: %#v", index, response.PlaybackPlan.Subtitle)
		}
		if !playback.HasFeatureV3(response.ServerFeatures, playback.FeatureSeekReanchorV3) {
			t.Fatalf("reanchored response %d omitted %q: %#v", index, playback.FeatureSeekReanchorV3, response.ServerFeatures)
		}
	}
	liveSessionManager := handler.sessionMgr
	handler.sessionMgr = playback.NewSessionManager(0, 0)
	restartReplayRR := replanPlaybackRecorderV2(t, handler, started.SessionID, body)
	handler.sessionMgr = liveSessionManager
	if restartReplayRR.Code != http.StatusNotFound || !strings.Contains(restartReplayRR.Body.String(), playbackSessionNotFoundErrorCode) {
		t.Fatalf("restart replay status = %d, body = %s", restartReplayRR.Code, restartReplayRR.Body.String())
	}
	session, err := manager.GetSession(started.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	if session.Position != 321 || !session.IsPaused {
		t.Fatalf("session progress = (%v, paused=%v), want (321, paused=true)", session.Position, session.IsPaused)
	}
	record, err := handler.PlanStoreV3.GetAttempt(context.Background(), started.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	if record.CurrentPlanID != started.PlaybackPlan.PlanID || record.EffectiveMediaFileID != file.ID ||
		record.NormalizedRequest.StartPosition == nil || *record.NormalizedRequest.StartPosition != 321 {
		t.Fatalf("stored reanchor = %#v", record)
	}

	mismatch := reanchor
	mismatch.ReplanRequestID = "seek-reanchor-mismatch-0001"
	mismatch.QualityPreference = "480p"
	mismatchRR := replanPlaybackRequestRecorderV2(t, handler, started.SessionID, mismatch)
	if mismatchRR.Code != http.StatusOK {
		t.Fatalf("mismatch status = %d, body = %s", mismatchRR.Code, mismatchRR.Body.String())
	}
	var mismatchResponse playback.DecisionResponseV3
	if err := json.Unmarshal(mismatchRR.Body.Bytes(), &mismatchResponse); err != nil {
		t.Fatal(err)
	}
	if mismatchResponse.Terminal == nil || mismatchResponse.Terminal.Reason != "seek_reanchor_intent_mismatch" {
		t.Fatalf("mismatch response = %#v", mismatchResponse)
	}
	recordAfterMismatch, err := handler.PlanStoreV3.GetAttempt(context.Background(), started.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	if recordAfterMismatch.CurrentPlanID != record.CurrentPlanID || recordAfterMismatch.NormalizedRequest.StartPosition == nil || *recordAfterMismatch.NormalizedRequest.StartPosition != 321 {
		t.Fatalf("intent mismatch changed stored route: before=%#v after=%#v", record, recordAfterMismatch)
	}

	newer := reanchor
	newer.ReplanRequestID = "seek-reanchor-0002"
	newer.PositionSeconds = 500
	newerRR := replanPlaybackRequestRecorderV2(t, handler, started.SessionID, newer)
	if newerRR.Code != http.StatusOK {
		t.Fatalf("newer reanchor status = %d, body = %s", newerRR.Code, newerRR.Body.String())
	}

	staleRetryRR := replanPlaybackRecorderV2(t, handler, started.SessionID, body)
	if staleRetryRR.Code != http.StatusConflict || !strings.Contains(staleRetryRR.Body.String(), "stale_playback_plan") {
		t.Fatalf("stale reanchor replay status = %d, body = %s", staleRetryRR.Code, staleRetryRR.Body.String())
	}
	latestRecord, err := handler.PlanStoreV3.GetAttempt(context.Background(), started.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	if latestRecord.CurrentReplanRequestID != newer.ReplanRequestID || latestRecord.NormalizedRequest.StartPosition == nil || *latestRecord.NormalizedRequest.StartPosition != newer.PositionSeconds {
		t.Fatalf("stale replay changed latest reanchor: %#v", latestRecord)
	}
	missingSince := time.Now()
	file.MissingSince = &missingSince
	missing := newer
	missing.ReplanRequestID = "seek-reanchor-missing-source-0001"
	missing.PositionSeconds = 600
	missingRR := replanPlaybackRequestRecorderV2(t, handler, started.SessionID, missing)
	if missingRR.Code != http.StatusOK || !strings.Contains(missingRR.Body.String(), "source_unavailable") {
		t.Fatalf("missing-source reanchor status = %d, body = %s", missingRR.Code, missingRR.Body.String())
	}
	unchanged, err := handler.PlanStoreV3.GetAttempt(context.Background(), started.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	if unchanged.CurrentPlanID != latestRecord.CurrentPlanID || unchanged.EffectiveMediaFileID != latestRecord.EffectiveMediaFileID ||
		unchanged.NormalizedRequest.StartPosition == nil || *unchanged.NormalizedRequest.StartPosition != newer.PositionSeconds {
		t.Fatalf("rejected seeks changed the active route: before=%#v after=%#v", latestRecord, unchanged)
	}
}

// The alternate-version fallback only considers versions the viewer may play.
// The sibling lookup is unfiltered, so a version in a library the viewer
// cannot open, or above their playback-quality ceiling, must never stand in
// for the requested one.
func TestStartPlaybackV2AlternateFallbackHonorsViewerAccess(t *testing.T) {
	failedAt := time.Now().UTC()
	broken := &models.MediaFile{ID: 42, ContentID: "movie-1", MediaFolderID: 1, FilePath: writePlaybackTestMediaFile(t, "broken.mkv"), ProbeFailedAt: &failedAt}
	restricted := v3HandlerFixtureFile(t)
	restricted.ID, restricted.MediaFolderID = 84, 2
	// The client could direct-play this 4K version; only the viewer's
	// playback-quality ceiling rules it out.
	overCeiling := v3HandlerFixtureFile(t)
	overCeiling.ID, overCeiling.MediaFolderID, overCeiling.Resolution = 85, 1, "2160p"
	overCeiling.VideoTracks = append([]models.VideoTrack(nil), overCeiling.VideoTracks...)
	overCeiling.VideoTracks[0].Width, overCeiling.VideoTracks[0].Height, overCeiling.VideoTracks[0].Level = 3840, 2160, 51
	allowed := v3HandlerFixtureFile(t)
	allowed.ID, allowed.MediaFolderID = 86, 1
	scope := access.Scope{UserID: 1, ProfileID: "profile-1", AllowedLibraryIDs: []int{1}, LibrariesRestricted: true, MaxPlaybackQuality: access.PlaybackQualityStandard}
	var probeEnsurer PlaybackProbeEnsurer

	start := func(t *testing.T, files ...*models.MediaFile) playback.DecisionResponseV3 {
		t.Helper()
		byID := make(map[int]*models.MediaFile, len(files))
		for _, file := range files {
			byID[file.ID] = file
		}
		handler := newKeyedPlaybackHandler(playback.NewSessionManager(0, 0), mapPlaybackFileResolver{files: byID})
		handler.FileVersionFetcher = testPlaybackFileVersionFetcher{byContent: map[string][]*models.MediaFile{"movie-1": files}}
		handler.ItemAccess = allowAllPlaybackItemAccess{}
		handler.ProbeEnsurer = probeEnsurer
		request := v3HandlerStartRequest()
		request.QualityPreference = "auto"
		request.Capabilities.MaxResolution = "2160p"
		request.Capabilities.VideoDecode[0].Levels = []int{51}
		request.Capabilities.VideoDecode[0].MaxWidth = 3840
		request.Capabilities.VideoDecode[0].MaxHeight = 2160
		ctx := access.SetScope(newAuthorizedPlaybackContext(), scope)
		rr := httptest.NewRecorder()
		serveStartPlaybackV2(t, handler, rr, httptest.NewRequest(http.MethodPost, "/api/v2/playback/start", strings.NewReader(marshalV3StartRequest(t, request))).WithContext(ctx))
		if rr.Code != http.StatusCreated {
			t.Fatalf("start status = %d, body = %s", rr.Code, rr.Body.String())
		}
		var response playback.DecisionResponseV3
		if err := json.Unmarshal(rr.Body.Bytes(), &response); err != nil {
			t.Fatal(err)
		}
		return response
	}

	for name, sibling := range map[string]*models.MediaFile{"restricted library": restricted, "over quality ceiling": overCeiling} {
		response := start(t, broken, sibling)
		if response.Terminal == nil || response.Terminal.Reason != playback.TerminalSourceUnreadableV3 {
			t.Fatalf("%s sibling: terminal = %#v, plan = %#v", name, response.Terminal, response.PlaybackPlan)
		}
	}

	response := start(t, broken, restricted, overCeiling, allowed)
	if response.Terminal != nil || response.PlaybackPlan == nil || response.PlaybackPlan.EffectiveMediaFileID != allowed.ID {
		t.Fatalf("allowed sibling: terminal = %#v, plan = %#v", response.Terminal, response.PlaybackPlan)
	}

	// A sibling that was never probed has no stored resolution, so it passes
	// the ceiling until the probe repair run on it as a candidate reports 4K.
	unprobedValue := *overCeiling
	unprobed := &unprobedValue
	unprobed.Resolution = ""
	probeEnsurer = repairingProbeEnsurer{repaired: map[int]*models.MediaFile{unprobed.ID: overCeiling}}
	response = start(t, broken, unprobed)
	if response.Terminal == nil || response.Terminal.Reason != playback.TerminalSourceUnreadableV3 {
		t.Fatalf("sibling probed above the ceiling: terminal = %#v, plan = %#v", response.Terminal, response.PlaybackPlan)
	}
}

// Resume state is keyed on the item, so a session playing one part of a
// multipart presentation must not write its file-local position as the item's
// resume point. The server derives this from the media rather than trusting the
// client to ask for it.
func TestStartPlaybackV2MultipartSuppressesProgressPersistence(t *testing.T) {
	for _, tc := range []struct {
		name         string
		kind         string
		partTotal    int
		features     []string
		persistence  playback.ProgressPersistenceV3
		wantDisabled bool
	}{
		{name: "single part owns its item timeline", partTotal: 1, wantDisabled: false},
		{name: "multipart shares one resume key", partTotal: 6, wantDisabled: true},
		{name: "client owns a single part timeline", partTotal: 1, persistence: playback.ProgressPersistenceClientV3, wantDisabled: true},
		// A movie part is saved on the item's whole timeline only for a
		// client that resumes from that timeline; an audiobook part never.
		{name: "movie part without the whole-item timeline", kind: "multipart_movie", partTotal: 2, wantDisabled: true},
		{name: "movie part with the whole-item timeline", kind: "multipart_movie", partTotal: 2, features: []string{playback.FeatureMultipartItemTimelineV3}, wantDisabled: false},
		{name: "audiobook part with the whole-item timeline", partTotal: 6, features: []string{playback.FeatureMultipartItemTimelineV3}, wantDisabled: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			kind := tc.kind
			if kind == "" {
				kind = "multipart"
			}
			file := &models.MediaFile{
				ID: 42, ContentID: "book-1", BaseType: "audiobook", FilePath: writePlaybackTestMediaFile(t, "book.m4b"),
				Container: "mp4", CodecAudio: "aac", Bitrate: 128, AudioChannels: 2, Duration: 39_600,
				AudioTracks:           []models.AudioTrack{{Codec: "aac", Channels: 2, Layout: "stereo"}},
				PresentationKind:      kind,
				PresentationGroupKey:  "book-1",
				PresentationPartIndex: 1,
				PresentationPartTotal: tc.partTotal,
			}
			manager := playback.NewSessionManager(0, 0)
			handler := newKeyedPlaybackHandler(manager, testPlaybackFileResolver{file: file})
			handler.SettingsRepo = &mutablePlaybackSettingsV3{values: map[string]string{}}
			handler.ItemAccess = allowAllPlaybackItemAccess{}
			request := v3HandlerStartRequest()
			request.ProgressPersistence = tc.persistence
			request.ClientFeatures = append(request.ClientFeatures, tc.features...)
			if tc.persistence == playback.ProgressPersistenceClientV3 {
				zero := 0.0
				request.StartPosition = &zero
			}
			response := startPlaybackDecisionV2(t, handler, marshalV3StartRequest(t, request))
			if response.PlaybackPlan == nil {
				t.Fatalf("response = %#v", response)
			}
			session, err := manager.GetSession(response.PlaybackPlan.SessionID)
			if err != nil {
				t.Fatal(err)
			}
			if session.DisableProgressPersistence != tc.wantDisabled {
				t.Fatalf("DisableProgressPersistence = %v, want %v", session.DisableProgressPersistence, tc.wantDisabled)
			}
		})
	}
}

// loginBoundPlaybackContextV3 is newAuthorizedPlaybackContext for a request
// made with an access token, which carries the login session that starts an
// attempt.
func loginBoundPlaybackContextV3() context.Context {
	ctx := apimw.SetClaims(context.Background(), &auth.Claims{UserID: 1, Role: "user", TokenType: auth.TokenTypeAccess, SessionID: "login-session-1"})
	return apimw.SetProfileID(ctx, "profile-1")
}

// parallel_range_url names an origin that gets each range request with the
// plan's stream reference alone, and the reference authorizes only an attempt
// that a login session started. So a /api/v2 start or replan publishes it only
// for a login-bound attempt that negotiated the feature, while the admin
// setting is set. An attempt with no login session keeps stream.url and its st.
func TestParallelRangeURLV3(t *testing.T) {
	const origin = "https://media.example.test"
	tests := []struct {
		name     string
		features []string
		setting  string
		noLogin  bool
		// The prefix the published URL adds to stream.url; "none" publishes nothing.
		want string
	}{
		{name: "feature negotiated and origin configured", features: []string{playback.FeatureParallelRangeOriginV1}, setting: origin, want: origin + "/api/v2"},
		{name: "feature not negotiated", setting: origin, want: "none"},
		{name: "no origin configured", features: []string{playback.FeatureParallelRangeOriginV1}},
		{name: "no login session", features: []string{playback.FeatureParallelRangeOriginV1}, setting: origin, noLogin: true, want: "none"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			file := v3HandlerFixtureFile(t)
			handler := newKeyedPlaybackHandler(playback.NewSessionManager(0, 0), testPlaybackFileResolver{file: file})
			handler.JWTSecret = "test-secret"
			handler.SettingsRepo = &mutablePlaybackSettingsV3{values: map[string]string{config.WebMediaURLSettingKey: tc.setting}}
			handler.ItemAccess = allowAllPlaybackItemAccess{}
			start := v3HandlerStartRequest()
			start.ClientFeatures = append(start.ClientFeatures, tc.features...)

			startCtx := loginBoundPlaybackContextV3()
			if tc.noLogin {
				startCtx = newAuthorizedPlaybackContext()
			}
			rr := httptest.NewRecorder()
			serveStartPlaybackV2(t, handler, rr, httptest.NewRequest(http.MethodPost, "/api/v2/playback/start", strings.NewReader(marshalV3StartRequest(t, start))).WithContext(startCtx))
			var started playback.DecisionResponseV3
			if rr.Code != http.StatusCreated || json.Unmarshal(rr.Body.Bytes(), &started) != nil || started.PlaybackPlan == nil {
				t.Fatalf("start status = %d, body = %s", rr.Code, rr.Body.String())
			}
			plan := started.PlaybackPlan
			if plan.Delivery != playback.DeliveryOriginalHTTPV3 || !strings.Contains(plan.Stream.URL, "st=") {
				t.Fatalf("start plan = %s %q, want original_http with st", plan.Delivery, plan.Stream.URL)
			}
			wantURL := ""
			if tc.want != "none" {
				wantURL = tc.want + plan.Stream.URL
				if !strings.Contains(wantURL, "?st=") {
					t.Fatalf("parallel range URL %q has no st", wantURL)
				}
			}
			if plan.Stream.ParallelRangeURL != wantURL {
				t.Fatalf("start ParallelRangeURL = %q, want %q", plan.Stream.ParallelRangeURL, wantURL)
			}

			currentKey := playback.PlanAttemptKeyV3(*plan, start.ClientPlaybackContext.Output.OutputContextID, nil)
			replan := replanPlaybackRequestRecorderV2(t, handler, started.SessionID, playback.ReplanRequestV3{
				ProtocolVersion: playback.ProtocolV3, Operation: playback.ReplanOperationQualityChangeV3,
				PlaybackAttemptID: start.PlaybackAttemptID, ReplanRequestID: "parallel-range-replan-0001",
				FailedPlanID: plan.PlanID, PlanAttemptID: "parallel-range-attempt-0001",
				PlanAttemptKey: currentKey, AttemptedPlanKeys: []string{currentKey}, AttemptCount: 1,
				QualityPreference:     "original",
				SelectedTracks:        playback.SelectedTracksV3{Audio: plan.SelectedTracks.Audio},
				Capabilities:          start.Capabilities,
				ClientPlaybackContext: start.ClientPlaybackContext,
			})
			var replanned playback.DecisionResponseV3
			if replan.Code != http.StatusOK || json.Unmarshal(replan.Body.Bytes(), &replanned) != nil || replanned.PlaybackPlan == nil {
				t.Fatalf("replan status = %d, body = %s", replan.Code, replan.Body.String())
			}
			replannedPlan := replanned.PlaybackPlan
			if replannedPlan.Delivery != playback.DeliveryOriginalHTTPV3 {
				t.Fatalf("replan delivery = %s, want original_http", replannedPlan.Delivery)
			}
			wantURL = ""
			if tc.want != "none" {
				wantURL = tc.want + replannedPlan.Stream.URL
			}
			if replannedPlan.Stream.ParallelRangeURL != wantURL {
				t.Fatalf("replan ParallelRangeURL = %q, want %q", replannedPlan.Stream.ParallelRangeURL, wantURL)
			}
		})
	}
}

// A replan that starts a new HLS transport under the same session id publishes
// a stream URL naming that transport, and the superseded plan's playlist URLs
// stop serving: the old player gets a terminal answer instead of seek-restarting
// the transport its replacement is about to play.
func TestReplanPlaybackV2SupersedesThePreviousTransportsURLs(t *testing.T) {
	file := v3HandlerFixtureFile(t)
	manager := playback.NewSessionManager(0, 0)
	handler := newKeyedPlaybackHandler(manager, testPlaybackFileResolver{file: file})
	handler.PlaybackConfig = playbackTestConfig(writePlaybackTestFFmpeg(t), t.TempDir())
	presetLocalRegistryV3(handler, playback.NewTransformationRegistryV3([]playback.TransformationSpecV3{
		{Name: playback.TransformationAudioToAACV3, RecipeVersion: playback.TransformationAudioToAACRecipeVersionV3, Available: true},
		{Name: playback.TransformationVideoToH264V3, RecipeVersion: playback.TransformationVideoToH264RecipeVersionV3, Available: true},
	}))
	handler.ItemAccess = allowAllPlaybackItemAccess{}
	stubCopySeekAnchorV3(handler)

	start := v3HandlerStartRequest()
	start.ClientFeatures = append(start.ClientFeatures, playback.FeatureHeaderAuthenticatedMediaV3)
	start.ClientPlaybackContext.Deliveries = map[string]playback.DeliveryCapabilityV3{playback.DeliveryClassHLSV3: {
		Enabled: true, SupportedOnDevice: true, Containers: []string{"hls"},
		VideoCodecs: []string{"h264"}, AudioDecodeCodecs: []string{"aac"}, Features: []string{playback.FeatureHLSTransportMarkerV3},
	}}
	started := startPlayableDecisionV2(t, handler, marshalV3StartRequest(t, start))
	t.Cleanup(func() {
		if ts := handler.tm.GetTranscodeSession(started.SessionID); ts != nil {
			_ = ts.Close()
		}
	})
	transportMarker := func(streamURL string) string {
		t.Helper()
		parsed, err := url.Parse(streamURL)
		if err != nil || !strings.HasSuffix(parsed.Path, "/master.m3u8") {
			t.Fatalf("stream URL = %q, want an HLS playlist (parse error %v)", streamURL, err)
		}
		marker := parsed.Query().Get(playback.TransportQueryParam)
		session, err := manager.GetSession(started.SessionID)
		if err != nil {
			t.Fatal(err)
		}
		if marker == "" || marker != playback.TransportMarker(session.ID, session.TransportGeneration) {
			t.Fatalf("stream URL %q marker = %q, session transport generation = %q", streamURL, marker, session.TransportGeneration)
		}
		return marker
	}
	before := transportMarker(started.PlaybackPlan.Stream.URL)

	replanned := replanPlaybackDecisionV2(t, handler, started.SessionID, playback.ReplanRequestV3{
		ProtocolVersion:       playback.ProtocolV3,
		Operation:             playback.ReplanOperationQualityChangeV3,
		QualityPreference:     "720p-medium",
		PlaybackAttemptID:     start.PlaybackAttemptID,
		ReplanRequestID:       "superseded-transport-replan-0001",
		FailedPlanID:          started.PlaybackPlan.PlanID,
		PlanAttemptID:         "superseded-transport-attempt-0001",
		PlanAttemptKey:        started.PlaybackPlan.PlanAttemptKey,
		AttemptCount:          1,
		PositionSeconds:       12,
		SelectedTracks:        started.PlaybackPlan.SelectedTracks,
		Capabilities:          start.Capabilities,
		ClientPlaybackContext: start.ClientPlaybackContext,
	})
	if replanned.PlaybackPlan == nil {
		t.Fatalf("replan terminal = %#v", replanned.Terminal)
	}
	after := transportMarker(replanned.PlaybackPlan.Stream.URL)
	if after == before {
		t.Fatalf("replan kept transport marker %q; the test needs a replan that starts a new transport", after)
	}

	requireSuperseded := func(marker string) {
		t.Helper()
		rr := httptest.NewRecorder()
		req := playbackTestRequest(http.MethodGet, "/api/v2/playback/transcode/"+started.SessionID+"/segment/seg_00072.ts?"+playback.TransportQueryParam+"="+marker,
			nil, map[string]string{"session_id": started.SessionID, "name": "seg_00072.ts"})
		handler.HandleGetTranscodeSegment(rr, req)
		if rr.Code != http.StatusNotFound || !strings.Contains(rr.Body.String(), playback.TransportSupersededCode) {
			t.Fatalf("superseded segment status = %d body = %s, want 404 %s", rr.Code, rr.Body.String(), playback.TransportSupersededCode)
		}
	}
	requireSuperseded(before)

	// Leaving HLS altogether supersedes the last HLS transport too: its player
	// must not revive the transcode from the recipe its URLs carry.
	direct := start.ClientPlaybackContext
	direct.Deliveries = map[string]playback.DeliveryCapabilityV3{playback.DeliveryClassOriginalHTTPV3: {Enabled: true, SupportedOnDevice: true}}
	directPlan := replanPlaybackDecisionV2(t, handler, started.SessionID, playback.ReplanRequestV3{
		ProtocolVersion:       playback.ProtocolV3,
		Operation:             playback.ReplanOperationQualityChangeV3,
		QualityPreference:     "original",
		PlaybackAttemptID:     start.PlaybackAttemptID,
		ReplanRequestID:       "superseded-transport-replan-0002",
		FailedPlanID:          replanned.PlaybackPlan.PlanID,
		PlanAttemptID:         "superseded-transport-attempt-0002",
		PlanAttemptKey:        replanned.PlaybackPlan.PlanAttemptKey,
		AttemptCount:          1,
		PositionSeconds:       30,
		SelectedTracks:        replanned.PlaybackPlan.SelectedTracks,
		Capabilities:          start.Capabilities,
		ClientPlaybackContext: direct,
	})
	if directPlan.PlaybackPlan == nil || directPlan.PlaybackPlan.Delivery != playback.DeliveryOriginalHTTPV3 {
		t.Fatalf("direct replan = %#v", directPlan)
	}
	requireSuperseded(after)
	if handler.tm.GetTranscodeSession(started.SessionID) != nil {
		t.Fatal("a superseded HLS request revived a transcode after the move to direct play")
	}
}

// versionChangeFixtureV3 is a movie with a 4K version (English and Japanese
// 5.1 AAC, an English sidecar subtitle) and a 1080p version (Japanese and
// English stereo AAC in the other order, no subtitles), started on the 4K
// version with Japanese audio and the subtitle. replan sends a quality change
// that echoes the playing audio and omits the subtitle, as clients do.
type versionChangeFixtureV3 struct {
	handler           *PlaybackHandler
	store             userstore.UserStore
	source, alternate *models.MediaFile
	startRequest      playback.StartRequestV3
	started           playback.DecisionResponseV3
}

func selectedTrackIDV3(identity *playback.TrackIdentityV3) string {
	if identity == nil {
		return ""
	}
	return identity.ID
}

type failingProgressStoreV3 struct {
	userstore.UserStore
	err error
}

func (s failingProgressStoreV3) GetProgress(context.Context, string, string) (*userstore.WatchProgress, error) {
	return nil, s.err
}

func newVersionChangeFixtureV3(t *testing.T, configure ...func(*versionChangeFixtureV3)) *versionChangeFixtureV3 {
	t.Helper()
	source := uhdSourceFileV3(t)
	source.AudioTracks = []models.AudioTrack{
		{Language: "en", Codec: "aac", Channels: 6, Layout: "5.1", Default: true},
		{Language: "ja", Codec: "aac", Channels: 6, Layout: "5.1"},
	}
	source.ExternalSubtitles = []models.ExternalSubtitle{{Path: writePlaybackTestMediaFile(t, "movie.eng.ass"), Language: "eng", Format: "ass"}}
	alternate := lowerAlternateFileV3(source)
	alternate.AudioTracks = []models.AudioTrack{
		{Language: "ja", Codec: "aac", Channels: 2, Layout: "stereo"},
		{Language: "en", Codec: "aac", Channels: 2, Layout: "stereo", Default: true},
	}
	alternate.ExternalSubtitles = nil

	store := newPlaybackTestStore(t)
	files := map[int]*models.MediaFile{source.ID: source, alternate.ID: alternate}
	handler := newKeyedPlaybackHandler(playback.NewSessionManager(0, 0), mapPlaybackFileResolver{files: files})
	handler.FileVersionFetcher = testPlaybackFileVersionFetcher{byContent: map[string][]*models.MediaFile{source.ContentID: {source, alternate}}}
	handler.SettingsRepo = &mutablePlaybackSettingsV3{values: map[string]string{"allow_4k_transcode": "false"}}
	handler.StoreProvider = testUserStoreProvider{store: store}
	handler.ItemAccess = allowAllPlaybackItemAccess{}
	startRequest := v3HandlerStartRequest()
	startRequest.QualityPreference = "auto"
	startRequest.Capabilities.MaxResolution = "2160p"
	startRequest.Capabilities.VideoDecode[0].Levels = []int{51}
	startRequest.Capabilities.VideoDecode[0].MaxWidth = 3840
	startRequest.Capabilities.VideoDecode[0].MaxHeight = 2160
	startRequest.Capabilities.VideoDecode[0].MaxBitrateKbps = 50_000
	japanese, subtitleIndex := 1, 0
	startRequest.AudioTrackID = playback.TrackIDV3(source.ID, "audio", japanese)
	startRequest.AudioTrackIndex = &japanese
	startRequest.SubtitleTrackID = playback.TrackIDV3(source.ID, "subtitle", subtitleIndex)
	startRequest.SubtitleTrackIndex = &subtitleIndex
	for _, delivery := range []string{playback.DeliveryClassOriginalHTTPV3, playback.DeliveryClassHLSV3} {
		startRequest.ClientPlaybackContext.Deliveries[delivery] = playback.DeliveryCapabilityV3{
			Enabled: true, SupportedOnDevice: true,
			Subtitles:       playback.DeliverySubtitleCapabilitiesV3{SidecarText: true, ASSStyling: true},
			ValidatedClaims: []string{playback.ClaimClientSelectedAudioTrackV3},
		}
	}
	f := &versionChangeFixtureV3{handler: handler, store: store, source: source, alternate: alternate, startRequest: startRequest}
	for _, apply := range configure {
		apply(f)
	}
	// Starts and replans save no audio preference.
	rr := httptest.NewRecorder()
	serveStartPlaybackV2(t, handler, rr, httptest.NewRequest(http.MethodPost, "/api/v2/playback/start", strings.NewReader(marshalV3StartRequest(t, f.startRequest))).WithContext(WithNativeAPIV2(newAuthorizedPlaybackContext())))
	if rr.Code != http.StatusCreated || json.Unmarshal(rr.Body.Bytes(), &f.started) != nil || f.started.PlaybackPlan == nil {
		t.Fatalf("start status = %d, body = %s", rr.Code, rr.Body.String())
	}
	return f
}

func (f *versionChangeFixtureV3) replan(t *testing.T, previous playback.DecisionResponseV3, id string, operation playback.ReplanOperationV3, quality string, tracks playback.SelectedTracksV3) playback.DecisionResponseV3 {
	t.Helper()
	key := playback.PlanAttemptKeyV3(*previous.PlaybackPlan, f.startRequest.ClientPlaybackContext.Output.OutputContextID, nil)
	request := playback.ReplanRequestV3{
		ProtocolVersion: playback.ProtocolV3, Operation: operation,
		PlaybackAttemptID: f.startRequest.PlaybackAttemptID, ReplanRequestID: id,
		FailedPlanID: previous.PlaybackPlan.PlanID, PlanAttemptID: id + "-attempt",
		PlanAttemptKey: key, AttemptCount: 1, QualityPreference: quality,
		SelectedTracks:        tracks,
		Capabilities:          f.startRequest.Capabilities,
		ClientPlaybackContext: f.startRequest.ClientPlaybackContext,
	}
	switch operation {
	case playback.ReplanOperationQualityChangeV3:
		request.AttemptedPlanKeys = []string{key}
	case playback.ReplanOperationSeekFailureRecoveryV3:
		request.Failure = playback.FailureV3{Classification: "decoder_failure"}
	}
	body, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	rr := replanPlaybackRecorderV2(t, f.handler, previous.SessionID, body)
	var response playback.DecisionResponseV3
	if rr.Code != http.StatusOK || json.Unmarshal(rr.Body.Bytes(), &response) != nil || response.Terminal != nil || response.PlaybackPlan == nil {
		t.Fatalf("%s status = %d, body = %s", id, rr.Code, rr.Body.String())
	}
	return response
}

// uhdSourceFileV3 is the fixture file as a 2160p, 32 Mbps level-5.1 source.
func uhdSourceFileV3(t *testing.T) *models.MediaFile {
	source := v3HandlerFixtureFile(t)
	source.Resolution = "2160p"
	source.Bitrate = 32_000
	source.VideoTracks = append([]models.VideoTrack(nil), source.VideoTracks...)
	source.VideoTracks[0].Level = 51
	source.VideoTracks[0].Width = 3840
	source.VideoTracks[0].Height = 2160
	source.VideoTracks[0].Bitrate = 32_000
	return source
}
