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

// After the lower copy fails, report why the requested file cannot serve 720p.
func TestStartV3LowerVersionCannotServeQuality(t *testing.T) {
	source := uhdSourceFileV3(t)
	handler := newKeyedPlaybackHandler(playback.NewSessionManager(0, 0), testPlaybackFileResolver{file: source})
	// Missing metadata on the lower copy must not hide a missing converter.
	alternate := lowerAlternateFileV3(source)
	alternate.CodecVideo = ""
	alternate.VideoTracks = nil
	handler.FileVersionFetcher = testPlaybackFileVersionFetcher{byContent: map[string][]*models.MediaFile{
		source.ContentID: {source, alternate},
	}}
	handler.SettingsRepo = &mutablePlaybackSettingsV3{values: map[string]string{
		"allow_4k_transcode": "true", config.PlaybackPreferLowerVersionTranscodeSettingKey: "true",
	}}
	handler.PlaybackConfig = playbackTestConfig("", "")
	presetLocalRegistryV3(handler, playback.NewTransformationRegistryV3(nil))
	handler.ItemAccess = allowAllPlaybackItemAccess{}
	request := v3HandlerStartRequest()
	request.QualityPreference = "720p"
	request.ClientPlaybackContext.Deliveries[playback.DeliveryClassHLSV3] = playback.DeliveryCapabilityV3{
		Enabled: true, SupportedOnDevice: true, Containers: []string{"hls"},
		VideoCodecs: []string{"h264"}, AudioDecodeCodecs: []string{"aac"},
	}
	response, err := handler.startPlaybackV2ForTest(t, request)
	if err != nil {
		t.Fatal(err)
	}
	if response.Terminal == nil || response.Terminal.Reason != "conversion_tool_unavailable" || !response.Terminal.Retryable {
		t.Fatalf("terminal = %+v, want retryable conversion_tool_unavailable", response.Terminal)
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
	t.Run("a requested version that converts audio gives way to one that plays as it is", func(t *testing.T) {
		_, played := startWithAudioLimitsV3(t, noConversion, v3HandlerStartRequest(), surround, surround, plain)
		if played.PlaybackPlan == nil || played.PlaybackPlan.EffectiveMediaFileID != plain.ID || played.PlaybackPlan.Delivery != playback.DeliveryOriginalHTTPV3 {
			t.Fatalf("start = plan %+v terminal %+v; want version %d as it is", played.PlaybackPlan, played.Terminal, plain.ID)
		}
	})
	t.Run("a failed video alternate keeps the requested audio refusal", func(t *testing.T) {
		_, refused := startWithAudioLimitsV3(t, noConversion, v3HandlerStartRequest(), surround, surround, source)
		if refused.Terminal == nil || refused.Terminal.Reason != playback.AdmissionReasonAudioTranscodingDisabled {
			t.Fatalf("start = plan %+v terminal %+v; want terminal %s", refused.PlaybackPlan, refused.Terminal, playback.AdmissionReasonAudioTranscodingDisabled)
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
	t.Run("auto can play the second track of a smaller version", func(t *testing.T) {
		large, small := *surround, *plain
		ac3 := models.AudioTrack{Language: "en", Codec: "ac3", Channels: 2, Layout: "stereo", Default: true}
		large.AudioChannels, large.AudioTracks = 2, []models.AudioTrack{ac3}
		small.CodecAudio = "ac3"
		small.AudioTracks = []models.AudioTrack{ac3, {Language: "en", Codec: "aac", Channels: 2, Layout: "stereo"}}
		request := v3HandlerStartRequest()
		request.QualityPreference = playback.QualityAutoV3
		request.BandwidthCapKbps = new(5000)
		handler, played := startWithAudioLimitsV3(t, noConversion, request, &large, &large, &small)
		plan := played.PlaybackPlan
		if plan == nil || plan.EffectiveMediaFileID != small.ID || plan.SelectedTracks.Audio == nil || plan.SelectedTracks.Audio.Index == nil || *plan.SelectedTracks.Audio.Index != 1 {
			t.Fatalf("start = plan %+v terminal %+v; want AAC on the smaller version", plan, played.Terminal)
		}

		// Echo the selected tracks. A quality change must not restore the
		// unplayable AC-3 choice from the original version.
		caller := PlaybackCaller{UserID: 1, ProfileID: "profile-1", InstallationID: serviceInstallation}
		repl, err := handler.ReplanPlaybackV2(newAuthorizedPlaybackContext(), caller, played.SessionID, autoAudioQualityChangeV3(request, plan))
		if err != nil || repl.PlaybackPlan == nil || repl.PlaybackPlan.EffectiveMediaFileID != small.ID || repl.PlaybackPlan.SelectedTracks.Audio == nil || repl.PlaybackPlan.SelectedTracks.Audio.Index == nil || *repl.PlaybackPlan.SelectedTracks.Audio.Index != 1 {
			t.Fatalf("quality change error %v, terminal %+v; want AAC on the smaller version", err, repl.Terminal)
		}
	})
}

func TestAudioRefusalSkipsVersionsWithoutSelectedLanguage(t *testing.T) {
	original, english, spanish := v3HandlerFixtureFile(t), v3HandlerFixtureFile(t), v3HandlerFixtureFile(t)
	english.ID, spanish.ID, spanish.Resolution = 84, 85, "720p"
	english.AudioTracks[0].Language = "en"
	spanish.AudioTracks[0].Language = "es"
	original.AudioTracks = append(english.AudioTracks, models.AudioTrack{Language: "es", Codec: "ac3", Channels: 2})
	limits := playback.SessionLimits{TranscodingDisabled: true, AudioTranscodingDisabled: true}
	check := func(t *testing.T, response playback.DecisionResponseV3) {
		t.Helper()
		if response.PlaybackPlan == nil {
			t.Fatalf("expected Spanish AAC, got %+v", response.Terminal)
		}
		if got := response.PlaybackPlan.EffectiveMediaFileID; got != spanish.ID {
			t.Fatalf("played file %d, want Spanish AAC on file %d", got, spanish.ID)
		}
	}
	t.Run("explicit start", func(t *testing.T) {
		request := v3HandlerStartRequest()
		request.AudioTrackIndex = new(1)
		_, response := startWithAudioLimitsV3(t, limits, request, original, original, english, spanish)
		check(t, response)
	})
	t.Run("local track change", func(t *testing.T) {
		request := v3HandlerStartRequest()
		handler, started := startWithAudioLimitsV3(t, limits, request, original, original, english, spanish)
		plan := started.PlaybackPlan
		if plan == nil || plan.EffectiveMediaFileID != original.ID {
			t.Fatalf("expected English on the original file, got terminal %+v", started.Terminal)
		}
		change := spanishTrackChangeV3(request, plan)
		change.Operation = playback.ReplanOperationFailureRecoveryV3
		change.Failure = playback.FailureV3{Classification: "audio_track_changed"}
		response := replanPlaybackDecisionV2(t, handler, started.SessionID, change)
		check(t, response)
	})
}

func TestAudioChangeOnAlternateCanReturnToRequestedVersion(t *testing.T) {
	original, alternate, englishOnly := v3HandlerFixtureFile(t), v3HandlerFixtureFile(t), v3HandlerFixtureFile(t)
	alternate.ID, englishOnly.ID, englishOnly.Resolution = 84, 85, "720p"
	original.CodecAudio = "ac3"
	original.AudioTracks = []models.AudioTrack{
		{Language: "en", Codec: "ac3", Channels: 2, Default: true},
		{Language: "es", Codec: "aac", Channels: 2},
	}
	alternate.AudioTracks = []models.AudioTrack{
		{Language: "en", Codec: "aac", Channels: 2, Default: true},
		{Language: "es", Codec: "ac3", Channels: 2},
	}
	englishOnly.AudioTracks[0].Language = "en"
	request := v3HandlerStartRequest()
	limits := playback.SessionLimits{TranscodingDisabled: true, AudioTranscodingDisabled: true}
	handler, played := startWithAudioLimitsV3(t, limits, request, original, original, alternate, englishOnly)
	plan := played.PlaybackPlan
	if plan == nil || plan.EffectiveMediaFileID != alternate.ID {
		t.Fatalf("want English AAC on the alternate, got terminal %+v", played.Terminal)
	}

	// The viewer picks Spanish. Only the originally requested file has it in AAC.
	replanned := replanPlaybackDecisionV2(t, handler, played.SessionID, spanishTrackChangeV3(request, plan))
	plan = replanned.PlaybackPlan
	if plan == nil || plan.EffectiveMediaFileID != original.ID || plan.SelectedTracks.Audio == nil || plan.SelectedTracks.Audio.ID != playback.TrackIDV3(original.ID, "audio", 1) {
		t.Fatalf("want Spanish AAC on the requested file, got terminal %+v", replanned.Terminal)
	}
}

func languageVersionV3(t *testing.T, id, rate int, language, codec string) *models.MediaFile {
	t.Helper()
	file := v3HandlerFixtureFile(t)
	file.ID, file.Bitrate, file.VideoTracks[0].Bitrate = id, rate, rate
	file.CodecAudio, file.AudioTracks[0].Codec, file.AudioTracks[0].Language = codec, codec, language
	return file
}

func TestOutputChangeKeepsLanguageWhenMountedVideoIsUnsupported(t *testing.T) {
	limits := playback.SessionLimits{TranscodingDisabled: true, AudioTranscodingDisabled: true}
	source := languageVersionV3(t, 42, 8000, "es", "ac3")
	mounted := languageVersionV3(t, 82, 7000, "es", "aac")
	mounted.CodecVideo, mounted.VideoTracks[0].Codec, mounted.VideoTracks[0].Profile, mounted.VideoTracks[0].Level = "hevc", "hevc", "main", 120
	request := v3HandlerStartRequest()
	next := request.Capabilities
	request.Capabilities.CodecsVideo = []string{"h264", "hevc"}
	request.Capabilities.CodecsVideoHardware = []string{"h264", "hevc"}
	decode := next.VideoDecode[0]
	decode.Codec, decode.Profiles, decode.Levels = "hevc", []string{"main"}, []int{120}
	request.Capabilities.VideoDecode = append(request.Capabilities.VideoDecode, decode)
	handler, played := startWithAudioLimitsV3(t, limits, request, source, source, mounted, languageVersionV3(t, 84, 5000, "en", "aac"), languageVersionV3(t, 85, 4000, "es", "aac"))
	if played.PlaybackPlan == nil || played.PlaybackPlan.EffectiveMediaFileID != mounted.ID {
		t.Fatal("expected Spanish HEVC before the output change")
	}
	change := autoAudioQualityChangeV3(request, played.PlaybackPlan).Request
	change.Operation, change.Capabilities, change.BandwidthCapKbps = playback.ReplanOperationOutputChangeV3, next, nil
	change.ClientPlaybackContext.Output.OutputContextID = "route-2"
	replan := replanPlaybackDecisionV2(t, handler, played.SessionID, change)
	if replan.PlaybackPlan == nil {
		t.Fatalf("expected Spanish H.264, got %+v", replan.Terminal)
	}
	if got := replan.PlaybackPlan.EffectiveMediaFileID; got != 85 {
		t.Fatalf("played file %d, want Spanish H.264 on file 85", got)
	}
}

func TestAutoKeepsLanguageWhenSkippingForbiddenAudioConversion(t *testing.T) {
	large := v3HandlerFixtureFile(t)
	large.AudioTracks[0].Language = "es"
	versions := []*models.MediaFile{large, languageVersionV3(t, 83, 7000, "es", "ac3"), languageVersionV3(t, 84, 5000, "en", "aac"), languageVersionV3(t, 85, 4000, "es", "aac")}
	limits := playback.SessionLimits{TranscodingDisabled: true, AudioTranscodingDisabled: true}
	t.Run("replan remembers the selected language if the original disappears", func(t *testing.T) {
		english, surround, spanish := languageVersionV3(t, 82, 7000, "en", "aac"), languageVersionV3(t, 83, 5500, "es", "ac3"), versions[3]
		request := v3HandlerStartRequest()
		request.AudioTrackIndex, request.BandwidthCapKbps = new(0), new(7500)
		request.QualityPreference = playback.QualityAutoV3
		handler, played := startWithAudioLimitsV3(t, limits, request, large, large, english, surround, spanish)
		if played.PlaybackPlan == nil || played.PlaybackPlan.EffectiveMediaFileID != english.ID {
			t.Fatal("expected the highest bitrate alternate before the original disappeared")
		}
		handler.fileResolver = mapPlaybackFileResolver{files: map[int]*models.MediaFile{english.ID: english, surround.ID: surround, spanish.ID: spanish}}
		handler.FileVersionFetcher = testPlaybackFileVersionFetcher{byContent: map[string][]*models.MediaFile{large.ContentID: {english, surround, spanish}}}
		change := autoAudioQualityChangeV3(request, played.PlaybackPlan).Request
		change.BandwidthCapKbps = new(6000)
		replan := replanPlaybackDecisionV2(t, handler, played.SessionID, change)
		if replan.PlaybackPlan == nil || replan.PlaybackPlan.EffectiveMediaFileID != spanish.ID {
			t.Fatalf("expected the Spanish AAC copy, got terminal %+v", replan.Terminal)
		}
	})
	t.Run("subtitle fallback also keeps the selected language", func(t *testing.T) {
		source := languageVersionV3(t, 42, 32000, "es", "aac")
		source.CodecVideo, source.VideoTracks[0].Codec = "hevc", "hevc"
		english := languageVersionV3(t, 82, 7500, "en", "aac")
		surround := languageVersionV3(t, 83, 7000, "es", "ac3")
		for _, file := range []*models.MediaFile{source, surround} {
			file.ExternalSubtitles = []models.ExternalSubtitle{{Path: writePlaybackTestMediaFile(t, "movie.srt"), Language: "es", Format: "srt"}}
		}
		request := v3HandlerStartRequest()
		request.SubtitleTrackIndex = new(0)
		_, played := startWithAudioLimitsV3(t, limits, request, source, source, english, surround, versions[3])
		if played.PlaybackPlan == nil {
			t.Fatalf("expected Spanish AAC without subtitles, got %+v", played.Terminal)
		}
		if got := played.PlaybackPlan.EffectiveMediaFileID; got != 85 {
			t.Fatalf("played file %d, want Spanish AAC on file 85", got)
		}
	})
	t.Run("ordinary fallback after Auto runs out of copies", func(t *testing.T) {
		source := languageVersionV3(t, 42, 32000, "es", "aac")
		source.CodecVideo, source.VideoTracks[0].Codec = "hevc", "hevc"
		// Auto tries the higher bitrate Spanish copy first. Ordinary fallback
		// tries the higher resolution English copy first.
		surround := languageVersionV3(t, 83, 7000, "es", "ac3")
		surround.Resolution = "720p"
		request := v3HandlerStartRequest()
		request.QualityPreference = playback.QualityAutoV3
		request.BandwidthCapKbps = new(7500)
		_, played := startWithAudioLimitsV3(t, limits, request, source, source, surround, versions[2])
		if played.PlaybackPlan != nil {
			t.Fatalf("played file %d despite no compatible Spanish copy", played.PlaybackPlan.EffectiveMediaFileID)
		}
	})
	for _, operation := range []string{"start", "quality change"} {
		t.Run(operation, func(t *testing.T) {
			request := v3HandlerStartRequest()
			request.AudioTrackIndex = new(0)
			request.QualityPreference = playback.QualityAutoV3
			if operation == "start" {
				request.BandwidthCapKbps = new(7500)
			}
			handler, played := startWithAudioLimitsV3(t, limits, request, large, versions...)
			if operation == "quality change" {
				if played.PlaybackPlan == nil || played.PlaybackPlan.EffectiveMediaFileID != large.ID {
					t.Fatal("expected the full bitrate Spanish version before the cap")
				}
				change := autoAudioQualityChangeV3(request, played.PlaybackPlan).Request
				change.BandwidthCapKbps = new(7500)
				played = replanPlaybackDecisionV2(t, handler, played.SessionID, change)
			}
			if played.PlaybackPlan == nil {
				t.Fatalf("expected Spanish AAC, got %+v", played.Terminal)
			}
			if got := played.PlaybackPlan.EffectiveMediaFileID; got != 85 {
				t.Fatalf("played file %d, want Spanish AAC on file 85", got)
			}
		})
	}
}

func spanishTrackChangeV3(request playback.StartRequestV3, plan *playback.PlanV3) playback.ReplanRequestV3 {
	return playback.ReplanRequestV3{
		ProtocolVersion: playback.ProtocolV3, Operation: playback.ReplanOperationTrackChangeV3,
		PlaybackAttemptID: request.PlaybackAttemptID, ReplanRequestID: "select-spanish",
		FailedPlanID: plan.PlanID, PlanAttemptID: "spanish-attempt", PlanAttemptKey: plan.PlanAttemptKey,
		AttemptCount: 1, Capabilities: request.Capabilities, ClientPlaybackContext: request.ClientPlaybackContext,
		SelectedTracks: playback.SelectedTracksV3{Audio: &playback.TrackIdentityV3{ID: playback.TrackIDV3(plan.EffectiveMediaFileID, "audio", 1), Index: new(1)}},
	}
}

func autoAudioQualityChangeV3(request playback.StartRequestV3, plan *playback.PlanV3) PlaybackReplanCommand {
	change := playback.ReplanRequestV3{
		ProtocolVersion: playback.ProtocolV3, Operation: playback.ReplanOperationQualityChangeV3,
		PlaybackAttemptID: request.PlaybackAttemptID, ReplanRequestID: "audio-quality-change",
		FailedPlanID: plan.PlanID, PlanAttemptID: "audio-quality-attempt", PlanAttemptKey: plan.PlanAttemptKey,
		AttemptCount: 1, QualityPreference: playback.QualityAutoV3, BandwidthCapKbps: new(5100),
		SelectedTracks: plan.SelectedTracks, ClientFeatures: request.ClientFeatures,
		Capabilities: request.Capabilities, ClientPlaybackContext: request.ClientPlaybackContext,
	}
	return PlaybackReplanCommand{Request: change, Digest: "audio-quality-digest"}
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

// A worker can serve HLS but not the progressive copy. If that HLS
// route needs audio conversion, the original AAC sibling should play.
func TestStartV3WorkerRemuxFallsBackWhenAudioConversionIsDisabled(t *testing.T) {
	handler, input, _ := copyOnlyEscalationFixtureV3(t)
	file := input.RequestedFile
	file.CodecAudio, file.AudioChannels = "ac3", 6
	file.AudioTracks = []models.AudioTrack{{Codec: "ac3", Channels: 6, Layout: "5.1(side)", Default: true}}
	plain := v3HandlerFixtureFile(t)
	plain.ID = 85
	plain.Resolution, plain.Bitrate = "720p", 3000
	// This intermediate version needs a progressive remux. The client
	// cannot play HEVC over HLS, so only the last version is usable.
	intermediate := v3HandlerFixtureFile(t)
	intermediate.ID, intermediate.Container, intermediate.CodecVideo = 84, "mkv", "hevc"
	intermediate.FilePath = writePlaybackTestMediaFile(t, "copy.mkv")
	intermediate.VideoTracks[0].Codec = "hevc"
	intermediate.VideoTracks[0].Profile = "main"
	intermediate.VideoTracks[0].Level = 120
	handler.fileResolver = testPlaybackFileResolver{file: file}
	handler.FileVersionFetcher = testPlaybackFileVersionFetcher{byContent: map[string][]*models.MediaFile{file.ContentID: {file, intermediate, plain}}}
	handler.ItemAccess = allowAllPlaybackItemAccess{}
	sessions := playback.NewSessionManager(0, 0)
	sessions.SetLimitProvider(func(context.Context, int) (playback.SessionLimits, error) {
		return playback.SessionLimits{TranscodingDisabled: true, AudioTranscodingDisabled: true}, nil
	})
	handler.sessionMgr = sessions
	request := input.Request
	request.ClientFeatures = append(request.ClientFeatures, playback.FeatureHeaderAuthenticatedMediaV3)
	request.Capabilities.CodecsVideo = []string{"h264", "hevc"}
	request.Capabilities.CodecsVideoHardware = []string{"h264", "hevc"}
	request.Capabilities.VideoDecode = append(request.Capabilities.VideoDecode, playback.VideoDecodeCapabilityV3{Codec: "hevc", Profiles: []string{"main"}, Levels: []int{120}, BitDepths: []int{8}, MaxWidth: 1920, MaxHeight: 1080, MaxFrameRate: 60, MaxBitrateKbps: 20000, Hardware: true})
	request.Capabilities.CodecsAudio = []string{"aac", "ac3"}
	request.ClientPlaybackContext.Deliveries[playback.DeliveryClassHLSV3] = playback.DeliveryCapabilityV3{Enabled: true, SupportedOnDevice: true, VideoCodecs: []string{"h264"}, AudioDecodeCodecs: []string{"aac"}}
	played, err := handler.startPlaybackV2ForTest(t, request)
	if err != nil || played.PlaybackPlan == nil || played.PlaybackPlan.EffectiveMediaFileID != plain.ID {
		t.Fatalf("start error %v, terminal %+v, want AAC alternate", err, played.Terminal)
	}
}

// A playable dub does not authorize changing the language. The viewer can
// select it explicitly after an automatic start refuses the original.
func TestStartV3OriginalAudioNeedsPermissionToConvert(t *testing.T) {
	file := languageVersionV3(t, 42, 8000, "en", "aac")
	file.AudioTracks[0].Default = true
	file.AudioTracks = append(file.AudioTracks, models.AudioTrack{
		Language: "ja", Codec: "truehd", Channels: 6, Layout: "5.1(side)",
	})
	limits := playback.SessionLimits{TranscodingDisabled: true, AudioTranscodingDisabled: true}
	handler := audioLimitsHandlerV3(limits, file, file)
	handler.StoreProvider = testUserStoreProvider{store: newPlaybackTestStore(t)}
	handler.OriginalLangLookup = staticOriginalLanguage("ja")
	caller := PlaybackCaller{UserID: 1, ProfileID: "profile-1", InstallationID: serviceInstallation}
	req := v3HandlerStartRequest()
	req.FileID = file.ID
	req.ClientPlaybackContext.Deliveries[playback.DeliveryClassProgressiveV3] = playback.DeliveryCapabilityV3{Enabled: true, SupportedOnDevice: true}
	refused, err := handler.StartPlaybackV2(newAuthorizedPlaybackContext(), caller, req)
	if err != nil || refused.Terminal == nil || refused.Terminal.Reason != playback.AdmissionReasonAudioTranscodingDisabled {
		t.Fatalf("expected audio conversion refusal, got terminal %+v, err %v", refused.Terminal, err)
	}

	req.PlaybackAttemptID = "attempt-explicit-dub"
	req.AudioTrackIndex = new(0)
	played, err := handler.StartPlaybackV2(newAuthorizedPlaybackContext(), caller, req)
	plan := played.PlaybackPlan
	if err != nil || plan == nil || plan.SelectedTracks.Audio == nil || plan.SelectedTracks.Audio.ID != playback.TrackIDV3(file.ID, "audio", 0) {
		t.Fatalf("expected the selected English dub, got terminal %+v, err %v", played.Terminal, err)
	}
	handler.waitForPlaybackStartSideEffectsV3(t.Context(), plan.SessionID)
}
