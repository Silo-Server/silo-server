package handlers

import (
	"context"
	"testing"

	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/tonemap"
)

// With transcoding off, for the server or for the viewer's account, a version
// that needs a transcode gives way to one the device plays as it is. Without
// such a version the start is refused for transcoding, as before.
func TestStartV3TranscodingOffPlaysAnotherVersion(t *testing.T) {
	for _, tc := range []struct {
		name            string
		serverTranscode bool
		accountLimits   playback.SessionLimits
	}{
		{name: "account", serverTranscode: true, accountLimits: playback.SessionLimits{TranscodingDisabled: true}},
		{name: "server", serverTranscode: false},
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
				handler.SettingsRepo = &mutablePlaybackSettingsV3{values: map[string]string{"allow_4k_transcode": "true", config.PlaybackPreferLowerVersionTranscodeSettingKey: "false"}}
				handler.PlaybackConfig = func() config.PlaybackConfig { return config.PlaybackConfig{TranscodeEnabled: tc.serverTranscode} }
				handler.ItemAccess = allowAllPlaybackItemAccess{}
				handler.InstallationID = serviceInstallation
				request := v3HandlerStartRequest()
				request.QualityPreference = "auto"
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
			// An unprobed alternate's retryable failure must not mask the
			// requested version's non-retryable refusal.
			alternate.CodecVideo = ""
			alternate.VideoTracks = nil
			refused = start(source, alternate)
			if refused.Terminal == nil || refused.Terminal.Reason != playback.TerminalTranscodingDisabledV3 || refused.Terminal.Retryable {
				t.Fatalf("start with an unprobed alternate = %+v; want non-retryable %s", refused.Terminal, playback.TerminalTranscodingDisabledV3)
			}
		})
	}
}

// With video and audio transcoding both off for the account, admission refuses
// a plan that converts audio, so the version fallback passes over a version
// whose audio needs converting for one that plays as it is (#5740). An account
// that may convert audio still gets the first version that plays.
func TestStartV3AudioTranscodingOffPlaysAnotherVersion(t *testing.T) {
	videoTrack := func(codec, profile string, level, width, height, kbps int) models.VideoTrack {
		return models.VideoTrack{
			Codec: codec, Profile: profile, Level: level, Width: width, Height: height,
			FrameRate: "24000/1001", Bitrate: kbps, BitDepth: 8, VideoRange: "SDR", VideoRangeType: "SDR",
		}
	}
	source := v3HandlerFixtureFile(t)
	source.CodecVideo, source.Resolution, source.Bitrate = "hevc", "2160p", 32_000
	source.VideoTracks = []models.VideoTrack{videoTrack("hevc", "main", 150, 3840, 2160, 32_000)}
	// The device decodes this version's picture but not its AC-3 audio.
	surroundValue := *v3HandlerFixtureFile(t)
	surround := &surroundValue
	surround.ID = 84
	surround.CodecAudio, surround.AudioChannels = "ac3", 6
	surround.AudioTracks = []models.AudioTrack{{Codec: "ac3", Channels: 6, Layout: "5.1(side)", Default: true}}
	// The device plays this version as it is.
	plainValue := *v3HandlerFixtureFile(t)
	plain := &plainValue
	plain.ID = 85
	plain.Resolution, plain.Bitrate = "720p", 4_000
	plain.VideoTracks = []models.VideoTrack{videoTrack("h264", "high", 31, 1280, 720, 4_000)}

	noConversion := playback.SessionLimits{TranscodingDisabled: true, AudioTranscodingDisabled: true}

	t.Run("audio conversion off passes over the version that converts audio", func(t *testing.T) {
		_, played := startWithAudioLimitsV3(t, noConversion, v3HandlerStartRequest(), source, source, surround, plain)
		if played.PlaybackPlan == nil || played.PlaybackPlan.EffectiveMediaFileID != plain.ID || played.PlaybackPlan.Delivery != playback.DeliveryOriginalHTTPV3 {
			t.Fatalf("start = plan %+v terminal %+v; want version %d as it is", played.PlaybackPlan, played.Terminal, plain.ID)
		}
	})
	t.Run("audio conversion allowed plays the first version that plays", func(t *testing.T) {
		_, played := startWithAudioLimitsV3(t, playback.SessionLimits{TranscodingDisabled: true}, v3HandlerStartRequest(), source, source, surround, plain)
		if played.PlaybackPlan == nil || played.PlaybackPlan.EffectiveMediaFileID != surround.ID {
			t.Fatalf("start = plan %+v terminal %+v; want version %d with its audio converted", played.PlaybackPlan, played.Terminal, surround.ID)
		}
	})

	t.Run("a different part is not another version", func(t *testing.T) {
		first, second := *surround, *plain
		first.PresentationKind, second.PresentationKind = "multipart", "multipart"
		first.PresentationGroupKey, second.PresentationGroupKey = "movie-1", "movie-1"
		first.PresentationPartIndex, second.PresentationPartIndex = 1, 2
		first.PresentationPartTotal, second.PresentationPartTotal = 2, 2
		_, refused := startWithAudioLimitsV3(t, noConversion, v3HandlerStartRequest(), &first, &first, &second)
		if refused.Terminal == nil || refused.Terminal.Reason != playback.AdmissionReasonAudioTranscodingDisabled {
			t.Fatalf("start = plan %+v terminal %+v; want an audio refusal on part one", refused.PlaybackPlan, refused.Terminal)
		}
	})
}

// While AAC conversion is unavailable, here because the FFmpeg probe fails, a
// start plays a version the device plays as the original file, but only in the
// selected language. Trying more versions must not repeat the failing probe.
func TestStartV3MissingAACConversionPlaysAnotherVersionInTheSameLanguage(t *testing.T) {
	version := func(id int, language, codec string) *models.MediaFile {
		file := v3HandlerFixtureFile(t)
		file.ID, file.CodecAudio = id, codec
		file.AudioTracks[0].Language, file.AudioTracks[0].Codec = language, codec
		return file
	}
	requested, english, spanish := version(42, "es", "ac3"), version(84, "en", "aac"), version(85, "es", "aac")
	remux := version(83, "es", "aac") // The device does not open Matroska.
	remux.Container = "mkv"
	spanish.Resolution = "720p" // The other copies are tried first.
	start := func(versions ...*models.MediaFile) (playback.DecisionResponseV3, int) {
		t.Helper()
		handler := audioLimitsHandlerV3(playback.SessionLimits{}, requested, versions...)
		probes := 0
		handler.v3Registry = nil
		handler.v3RegistryProbe = func(context.Context, string, tonemap.Capabilities) (*playback.TransformationRegistryV3, error) {
			probes++
			return playback.NewTransformationRegistryV3(nil), context.DeadlineExceeded
		}
		request := v3HandlerStartRequest()
		request.ClientPlaybackContext.Deliveries[playback.DeliveryClassHLSV3] = playback.DeliveryCapabilityV3{
			Enabled: true, SupportedOnDevice: true, Containers: []string{"hls"},
			VideoCodecs: []string{"h264"}, AudioDecodeCodecs: []string{"aac"},
		}
		response, err := handler.startPlaybackV2ForTest(t, request)
		if err != nil {
			t.Fatalf("start: %v", err)
		}
		return response, probes
	}

	played, _ := start(requested, remux, english, spanish)
	if played.PlaybackPlan == nil || played.PlaybackPlan.EffectiveMediaFileID != spanish.ID {
		t.Fatalf("start = plan %+v terminal %+v; want Spanish version %d", played.PlaybackPlan, played.Terminal, spanish.ID)
	}
	refused, probes := start(requested, remux, english)
	if refused.Terminal == nil || refused.Terminal.Reason != playback.TerminalAudioConversionUnsupportedV3 || !refused.Terminal.Retryable {
		t.Fatalf("start = plan %+v terminal %+v; want retryable %s", refused.PlaybackPlan, refused.Terminal, playback.TerminalAudioConversionUnsupportedV3)
	}
	if (playback.PlannerResultV3{Terminal: refused.Terminal}).AnotherVersionMayPlay() {
		t.Fatal("a replan must keep the stream that plays through a brief outage")
	}
	if _, more := start(requested, version(86, "es", "ac3"), version(87, "es", "ac3"), version(88, "es", "ac3")); more != probes {
		t.Fatalf("three versions that need conversion took %d probes, want %d as with one", more, probes)
	}
}

func startWithAudioLimitsV3(t *testing.T, limits playback.SessionLimits, request playback.StartRequestV3, requested *models.MediaFile, versions ...*models.MediaFile) (*PlaybackHandler, playback.DecisionResponseV3) {
	t.Helper()
	handler := audioLimitsHandlerV3(limits, requested, versions...)
	request.FileID = requested.ID
	request.ClientPlaybackContext.Deliveries[playback.DeliveryClassProgressiveV3] = playback.DeliveryCapabilityV3{Enabled: true, SupportedOnDevice: true, Subtitles: playback.DeliverySubtitleCapabilitiesV3{SidecarText: true}}
	request.ClientPlaybackContext.Deliveries[playback.DeliveryClassHLSV3] = playback.DeliveryCapabilityV3{
		Enabled: true, SupportedOnDevice: true, Containers: []string{"hls"},
		VideoCodecs: []string{"h264"}, AudioDecodeCodecs: []string{"aac"},
	}
	response, err := handler.StartPlaybackV2(newAuthorizedPlaybackContext(), PlaybackCaller{UserID: 1, ProfileID: "profile-1", InstallationID: serviceInstallation}, request)
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	return handler, response
}

func audioLimitsHandlerV3(limits playback.SessionLimits, requested *models.MediaFile, versions ...*models.MediaFile) *PlaybackHandler {
	sessions := playback.NewSessionManager(0, 0)
	sessions.SetLimitProvider(func(context.Context, int) (playback.SessionLimits, error) { return limits, nil })
	files := make(map[int]*models.MediaFile, len(versions))
	for _, file := range versions {
		files[file.ID] = file
	}
	handler := newKeyedPlaybackHandler(sessions, mapPlaybackFileResolver{files: files})
	handler.FileVersionFetcher = testPlaybackFileVersionFetcher{byContent: map[string][]*models.MediaFile{requested.ContentID: versions}}
	handler.SettingsRepo = &mutablePlaybackSettingsV3{values: map[string]string{"allow_4k_transcode": "true", config.PlaybackPreferLowerVersionTranscodeSettingKey: "false"}}
	handler.PlaybackConfig = func() config.PlaybackConfig {
		return config.PlaybackConfig{TranscodeEnabled: true, Routing: config.DefaultPlaybackRoutingPolicy()}
	}
	presetLocalRegistryV3(handler, playback.NewTransformationRegistryV3([]playback.TransformationSpecV3{
		{Name: playback.TransformationAudioToAACV3, RecipeVersion: playback.TransformationAudioToAACRecipeVersionV3, Available: true},
	}))
	handler.ItemAccess = allowAllPlaybackItemAccess{}
	handler.InstallationID = serviceInstallation
	return handler
}
