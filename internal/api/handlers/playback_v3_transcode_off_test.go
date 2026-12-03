package handlers

import (
	"context"
	"testing"

	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/playback"
)

// With transcoding off, for the server or for the viewer's account, a version
// that needs a transcode gives way to one the device plays as it is. Without
// such a version the start is refused for transcoding, as before.
func TestStartV3TranscodingOffPlaysAnotherVersion(t *testing.T) {
	for _, tc := range []struct {
		name            string
		serverTranscode bool
		accountLimits   playback.SessionLimits
		// settings are the 4K policy; estimateKbps a bandwidth estimate
		// below the 1080p version's bitrate, which no encode can meet.
		settings     map[string]string
		estimateKbps int
	}{
		{name: "account", serverTranscode: true, accountLimits: playback.SessionLimits{TranscodingDisabled: true}},
		{name: "server", serverTranscode: false},
		{
			name: "account, 4K transcoding off, low estimate", serverTranscode: true,
			accountLimits: playback.SessionLimits{TranscodingDisabled: true},
			settings:      map[string]string{"allow_4k_transcode": "false"}, estimateKbps: 2_000,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := v3HandlerFixtureFile(t)
			source.CodecVideo = "hevc"
			source.Resolution = "2160p"
			source.Bitrate = 32_000
			source.VideoTracks[0] = models.VideoTrack{
				Codec: "hevc", Profile: "main", Level: 150, Width: 3840, Height: 2160,
				FrameRate: "24000/1001", Bitrate: 32_000, BitDepth: 8, VideoRange: "SDR", VideoRangeType: "SDR",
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

			start := func(versions ...*models.MediaFile) playback.DecisionResponseV3 {
				t.Helper()
				sessions := playback.NewSessionManager(0, 0)
				sessions.SetLimitProvider(func(context.Context, int) (playback.SessionLimits, error) { return tc.accountLimits, nil })
				handler := newKeyedPlaybackHandler(sessions, testPlaybackFileResolver{file: source})
				handler.FileVersionFetcher = testPlaybackFileVersionFetcher{byContent: map[string][]*models.MediaFile{source.ContentID: versions}}
				settings := tc.settings
				if settings == nil {
					settings = map[string]string{"allow_4k_transcode": "true", config.PlaybackPreferLowerVersionTranscodeSettingKey: "false"}
				}
				handler.SettingsRepo = &mutablePlaybackSettingsV3{values: settings}
				handler.PlaybackConfig = func() config.PlaybackConfig { return config.PlaybackConfig{TranscodeEnabled: tc.serverTranscode} }
				handler.ItemAccess = allowAllPlaybackItemAccess{}
				handler.InstallationID = serviceInstallation
				request := v3HandlerStartRequest()
				request.QualityPreference = "auto"
				if tc.estimateKbps > 0 {
					request.BandwidthEstimateKbps = new(tc.estimateKbps)
				}
				request.ClientPlaybackContext.Deliveries[playback.DeliveryClassHLSV3] = playback.DeliveryCapabilityV3{
					Enabled: true, SupportedOnDevice: true, Containers: []string{"hls"},
					VideoCodecs: []string{"h264"}, AudioDecodeCodecs: []string{"aac"},
				}
				response, err := handler.StartPlaybackV2(newAuthorizedPlaybackContext(), PlaybackCaller{UserID: 1, ProfileID: "profile-1", InstallationID: serviceInstallation}, request)
				if err != nil {
					t.Fatalf("start: %v", err)
				}
				return response
			}

			played := start(source, alternate)
			if played.PlaybackPlan == nil || played.PlaybackPlan.EffectiveMediaFileID != alternate.ID || played.PlaybackPlan.Delivery != playback.DeliveryOriginalHTTPV3 {
				t.Fatalf("start with a 1080p version = %+v; want version %d as it is", played, alternate.ID)
			}
			refused := start(source)
			if refused.Terminal == nil || refused.Terminal.Reason != playback.TerminalTranscodingDisabledV3 {
				t.Fatalf("start without another version = %+v; want terminal %s", refused, playback.TerminalTranscodingDisabledV3)
			}
		})
	}
}
