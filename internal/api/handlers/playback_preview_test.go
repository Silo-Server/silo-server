package handlers

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/playback"
)

// attemptCountingPlanStoreV3 counts the attempts a request stores.
type attemptCountingPlanStoreV3 struct {
	playback.PlanStoreV3
	saves atomic.Int32
}

func (s *attemptCountingPlanStoreV3) SaveAttempt(ctx context.Context, record playback.AttemptRecordV3) error {
	s.saves.Add(1)
	return s.PlanStoreV3.SaveAttempt(ctx, record)
}

// A preview must name the version the start would play, and must leave
// nothing behind: no attempt row for a playable or a terminal decision, and no
// session. A 4K source with 4K transcoding off falls back to its 1080p sibling.
func TestPreviewPlaybackV2NamesTheStartVersionAndStoresNothing(t *testing.T) {
	source, alternate := previewFixtureFilesV3(t)

	sessions := playback.NewSessionManager(0, 0)
	handler := previewFixtureHandlerV3(t, sessions, source, alternate)
	handler.SettingsRepo = &mutablePlaybackSettingsV3{values: map[string]string{"allow_4k_transcode": "false"}}
	store := &attemptCountingPlanStoreV3{PlanStoreV3: handler.PlanStoreV3}
	handler.PlanStoreV3 = store
	caller := PlaybackCaller{UserID: 1, ProfileID: "profile-1", InstallationID: serviceInstallation}
	start := previewFixtureRequestV3()

	fixed := start
	fixed.AllowAlternateVersions = new(false)
	refused, err := handler.PreviewPlaybackV2(newAuthorizedPlaybackContext(), caller, fixed)
	if err != nil || refused.Terminal == nil || refused.PlaybackPlan != nil {
		t.Fatalf("fixed-file preview = %+v, %v; want a terminal decision", refused, err)
	}

	previewed, err := handler.PreviewPlaybackV2(newAuthorizedPlaybackContext(), caller, start)
	if err != nil || previewed.PlaybackPlan == nil {
		t.Fatalf("preview = %+v, %v", previewed, err)
	}
	if previewed.SessionID != "" || previewed.PlaybackPlan.EffectiveMediaFileID != alternate.ID {
		t.Fatalf("preview session=%q effective=%d, want no session and alternate %d",
			previewed.SessionID, previewed.PlaybackPlan.EffectiveMediaFileID, alternate.ID)
	}
	if saves := store.saves.Load(); saves != 0 {
		t.Fatalf("previews stored %d attempts, want none", saves)
	}
	if active := len(sessions.AllSessions()); active != 0 {
		t.Fatalf("previews opened %d sessions, want none", active)
	}

	started, err := handler.StartPlaybackV2(newAuthorizedPlaybackContext(), caller, start)
	if err != nil || started.PlaybackPlan == nil {
		t.Fatalf("start = %+v, %v", started, err)
	}
	if started.PlaybackPlan.EffectiveMediaFileID != previewed.PlaybackPlan.EffectiveMediaFileID {
		t.Fatalf("start played %d, preview named %d", started.PlaybackPlan.EffectiveMediaFileID, previewed.PlaybackPlan.EffectiveMediaFileID)
	}
}

// A start's session admission applies the account's limits, so a preview must
// too: with transcoding off for the account, a file that needs a transcode
// previews as the terminal a start gives.
func TestPreviewPlaybackV2AppliesTheAccountTranscodeLimit(t *testing.T) {
	source, _ := previewFixtureFilesV3(t)
	// SDR, so the transcode needs no tone mapping.
	source.VideoTracks[0] = models.VideoTrack{
		Codec: "hevc", Profile: "main", Level: 150, Width: 3840, Height: 2160,
		FrameRate: "24000/1001", Bitrate: 32_000, BitDepth: 8, VideoRange: "SDR", VideoRangeType: "SDR",
	}
	sessions := playback.NewSessionManager(0, 0)
	limits := playback.SessionLimits{}
	sessions.SetLimitProvider(func(context.Context, int) (playback.SessionLimits, error) { return limits, nil })
	handler := previewFixtureHandlerV3(t, sessions, source)
	handler.SettingsRepo = &mutablePlaybackSettingsV3{values: map[string]string{"allow_4k_transcode": "true"}}
	caller := PlaybackCaller{UserID: 1, ProfileID: "profile-1", InstallationID: serviceInstallation}
	request := previewFixtureRequestV3()
	request.AllowAlternateVersions = new(false)

	allowed, err := handler.PreviewPlaybackV2(newAuthorizedPlaybackContext(), caller, request)
	if err != nil || allowed.PlaybackPlan == nil || allowed.PlaybackPlan.Delivery != playback.DeliveryTranscodeHLSV3 {
		t.Fatalf("preview with transcoding allowed = %+v, %v; want a transcode", allowed, err)
	}

	limits.TranscodingDisabled = true
	previewed, err := handler.PreviewPlaybackV2(newAuthorizedPlaybackContext(), caller, request)
	if err != nil || previewed.Terminal == nil || previewed.Terminal.Reason != transcodingDisabledReasonV3 {
		t.Fatalf("preview = %+v, %v; want the %s terminal", previewed, err, transcodingDisabledReasonV3)
	}
	started, err := handler.StartPlaybackV2(newAuthorizedPlaybackContext(), caller, request)
	if err != nil || started.Terminal == nil || started.Terminal.Reason != previewed.Terminal.Reason {
		t.Fatalf("start = %+v, %v; want the preview's terminal", started, err)
	}
}

// previewFixtureFilesV3 is a 4K Dolby Vision source and its 1080p SDR sibling.
func previewFixtureFilesV3(t *testing.T) (*models.MediaFile, *models.MediaFile) {
	t.Helper()
	source := v3HandlerFixtureFile(t)
	source.CodecVideo = "hevc"
	source.Resolution = "2160p"
	source.Bitrate = 32_000
	source.VideoTracks[0] = models.VideoTrack{
		Codec: "hevc", Profile: "main 10", Level: 150, Width: 3840, Height: 2160,
		FrameRate: "24000/1001", Bitrate: 32_000, BitDepth: 10,
		VideoRange: "DolbyVision", VideoRangeType: "DOVIWithHDR10", DVProfile: 8, DVBLCompatID: 1,
	}
	alternateValue := *source
	alternate := &alternateValue
	alternate.ID = 84
	alternate.CodecVideo = "h264"
	alternate.Resolution = "1080p"
	alternate.Bitrate = 8_000
	alternate.VideoTracks = []models.VideoTrack{{
		Codec: "h264", Profile: "high", Level: 41, Width: 1920, Height: 1080,
		FrameRate: "24000/1001", Bitrate: 8_000, BitDepth: 8, VideoRange: "SDR", VideoRangeType: "SDR",
	}}
	return source, alternate
}

func previewFixtureHandlerV3(t *testing.T, sessions *playback.SessionManager, source *models.MediaFile, versions ...*models.MediaFile) *PlaybackHandler {
	t.Helper()
	handler := newKeyedPlaybackHandler(sessions, testPlaybackFileResolver{file: source})
	handler.FileVersionFetcher = testPlaybackFileVersionFetcher{byContent: map[string][]*models.MediaFile{
		source.ContentID: append([]*models.MediaFile{source}, versions...),
	}}
	// A stand-in FFmpeg and encoder registry, so a transcode plans on a host
	// without FFmpeg.
	handler.PlaybackConfig = playbackTestConfig(writePlaybackTestFFmpeg(t), t.TempDir())
	presetLocalRegistryV3(handler, playback.NewTransformationRegistryV3([]playback.TransformationSpecV3{
		{Name: playback.TransformationAudioToAACV3, RecipeVersion: playback.TransformationAudioToAACRecipeVersionV3, Available: true},
		{Name: playback.TransformationVideoToH264V3, RecipeVersion: "2", Available: true},
	}))
	handler.ItemAccess = allowAllPlaybackItemAccess{}
	handler.InstallationID = serviceInstallation
	return handler
}

// previewFixtureRequestV3 is an Auto start from a 1080p H.264 client.
func previewFixtureRequestV3() playback.StartRequestV3 {
	start := v3HandlerStartRequest()
	start.QualityPreference = "auto"
	start.ClientPlaybackContext.Deliveries[playback.DeliveryClassHLSV3] = playback.DeliveryCapabilityV3{
		Enabled: true, SupportedOnDevice: true, Containers: []string{"hls"},
		VideoCodecs: []string{"h264"}, AudioDecodeCodecs: []string{"aac"},
	}
	return start
}
