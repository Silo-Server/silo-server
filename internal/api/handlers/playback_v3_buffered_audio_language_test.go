package handlers

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/playback"
)

// A lower buffered version saves bandwidth, but never by swapping the
// language the viewer hears: an English dub source next to a smaller
// Japanese-only release keeps the dub and is transcoded down instead.
func TestLowerBufferedVersionKeepsAudioLanguage(t *testing.T) {
	settings := playback.PlannerSettingsV3{TranscodeEnabled: true, Allow4KTranscode: true}
	cases := []struct {
		name            string
		sourceLanguage  string
		siblingLanguage string
		desired         bool
		wantSibling     bool
	}{
		{name: "other language is declined", sourceLanguage: "en", siblingLanguage: "ja"},
		{name: "other language is declined for a replan's desired track", sourceLanguage: "en", siblingLanguage: "ja", desired: true},
		{name: "same language in another spelling is taken", sourceLanguage: "en", siblingLanguage: "eng", wantSibling: true},
		{name: "same language is taken for a replan's desired track", sourceLanguage: "en", siblingLanguage: "en-US", desired: true, wantSibling: true},
		{name: "untagged sibling is taken", sourceLanguage: "en", siblingLanguage: "", wantSibling: true},
		{name: "untagged source is taken", sourceLanguage: "und", siblingLanguage: "ja", wantSibling: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			handler, source, alternate, startRequest := cellularMultiVersionFixtureV3(t)
			source.AudioTracks = []models.AudioTrack{{Codec: "aac", Channels: 2, Layout: "stereo", Default: true, Language: tc.sourceLanguage}}
			alternate.AudioTracks = []models.AudioTrack{{Codec: "aac", Channels: 2, Layout: "stereo", Default: true, Language: tc.siblingLanguage}}
			startRequest.QualityPreference = playback.QualityAutoV3
			startRequest.BandwidthCapKbps = new(10_000)

			var desired *playback.DesiredTracksV3
			if tc.desired {
				desired = &playback.DesiredTracksV3{Audio: &playback.DesiredAudioTrackV3{FileID: source.ID, Index: 0, Track: source.AudioTracks[0]}}
			}
			req := httptest.NewRequest(http.MethodPost, "/", nil).WithContext(newAuthorizedPlaybackContext())
			chosen, _, _ := handler.lowerBufferedVersionForIntent(req, startRequest, source, source, 0, settings, desired)

			want := source.ID
			if tc.wantSibling {
				want = alternate.ID
			}
			if chosen.ID != want {
				t.Fatalf("chose file %d, want %d (source %d, sibling %d)", chosen.ID, want, source.ID, alternate.ID)
			}
		})
	}
}

func TestStartPlaybackV2AutoUnderCapTranscodesRatherThanSwitchLanguage(t *testing.T) {
	handler, source, alternate, startRequest := cellularMultiVersionFixtureV3(t)
	// A source the server can transcode down, so the start has a choice
	// between that and the smaller sibling (an HDR source this fixture cannot
	// tone map would be refused, and a refusal takes another path).
	source.CodecVideo, source.Resolution, source.Bitrate = "h264", "1080p", 20_000
	source.VideoTracks = []models.VideoTrack{{
		Codec: "h264", Profile: "high", Level: 41, Width: 1920, Height: 1080,
		FrameRate: "24000/1001", Bitrate: 20_000, BitDepth: 8, VideoRange: "SDR", VideoRangeType: "SDR",
	}}
	source.SubtitleTracks = nil
	source.AudioTracks = []models.AudioTrack{{Codec: "aac", Channels: 2, Layout: "stereo", Default: true, Language: "en"}}
	alternate.AudioTracks = []models.AudioTrack{{Codec: "aac", Channels: 2, Layout: "stereo", Default: true, Language: "ja"}}
	startRequest.QualityPreference = playback.QualityAutoV3
	startRequest.BandwidthCapKbps = new(10_000)

	started, err := handler.startPlaybackV2ForTest(t, startRequest)
	if err != nil || started.PlaybackPlan == nil {
		t.Fatalf("start under Auto / 10 Mbps: err=%v response=%#v", err, started)
	}
	t.Cleanup(func() { handler.tm.CloseTranscodeSession(started.SessionID, "") })

	if started.PlaybackPlan.EffectiveMediaFileID != source.ID || started.PlaybackPlan.Delivery != playback.DeliveryTranscodeHLSV3 {
		t.Fatalf("played file %d via %s, want the English source %d transcoded down, not the Japanese sibling %d",
			started.PlaybackPlan.EffectiveMediaFileID, started.PlaybackPlan.Delivery, source.ID, alternate.ID)
	}
}

// A lower quality on a 4K file can be served by its 1080p version: always when
// 4K transcoding is off, and for transcodes when the server prefers the lower
// version. When that version carries only another language (a dub), a 4K
// transcode in the viewer's language beats it, and the dub plays only when
// nothing else can deliver the quality.
func TestLowerVersionFallbackKeepsAudioLanguage(t *testing.T) {
	cases := []struct {
		name           string
		lowerLanguage  string
		settings       map[string]string
		wantLower      bool
		wantTranscode4 bool
	}{
		{
			name: "preferred 1080p dub is passed over for a 4K transcode", lowerLanguage: "fr",
			settings:       map[string]string{"allow_4k_transcode": "true", "prefer_lower_version_transcode": "true"},
			wantTranscode4: true,
		},
		{
			name: "preferred 1080p in the same language is taken", lowerLanguage: "en",
			settings:  map[string]string{"allow_4k_transcode": "true", "prefer_lower_version_transcode": "true"},
			wantLower: true,
		},
		{
			name: "1080p dub is the last resort when 4K transcoding is off", lowerLanguage: "fr",
			settings:  map[string]string{"allow_4k_transcode": "false"},
			wantLower: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newVersionChangeFixtureV3(t, func(f *versionChangeFixtureV3) {
				f.source.AudioTracks = []models.AudioTrack{{Language: "en", Codec: "aac", Channels: 6, Layout: "5.1", Default: true}}
				f.source.ExternalSubtitles = nil
				f.alternate.AudioTracks = []models.AudioTrack{{Language: tc.lowerLanguage, Codec: "aac", Channels: 2, Layout: "stereo", Default: true}}
				english := 0
				f.startRequest.AudioTrackIndex = &english
				f.startRequest.AudioTrackID = playback.TrackIDV3(f.source.ID, "audio", english)
				f.startRequest.SubtitleTrackIndex, f.startRequest.SubtitleTrackID = nil, ""
				f.startRequest.QualityPreference = "1080p"
				f.handler.SettingsRepo = &mutablePlaybackSettingsV3{values: tc.settings}
				f.handler.PlaybackConfig = playbackTestConfig(writePlaybackTestFFmpeg(t), t.TempDir())
				presetLocalRegistryV3(f.handler, playback.NewTransformationRegistryV3([]playback.TransformationSpecV3{
					{Name: playback.TransformationVideoToH264V3, RecipeVersion: playback.TransformationVideoToH264RecipeVersionV3, Available: true},
					{Name: playback.TransformationAudioToAACV3, RecipeVersion: playback.TransformationAudioToAACRecipeVersionV3, Available: true},
				}))
				delivery := f.startRequest.ClientPlaybackContext.Deliveries[playback.DeliveryClassHLSV3]
				delivery.ValidatedClaims = append(delivery.ValidatedClaims, playback.ClaimClientSelectedAudioTrackV3)
				f.startRequest.ClientPlaybackContext.Deliveries[playback.DeliveryClassHLSV3] = delivery
			})
			t.Cleanup(func() { f.handler.tm.CloseTranscodeSession(f.started.SessionID, "") })

			plan := f.started.PlaybackPlan
			want := f.source.ID
			if tc.wantLower {
				want = f.alternate.ID
			}
			if plan.EffectiveMediaFileID != want {
				t.Fatalf("played file %d via %s, want %d (4K source %d, 1080p version %d)",
					plan.EffectiveMediaFileID, plan.Delivery, want, f.source.ID, f.alternate.ID)
			}
			if tc.wantTranscode4 && plan.Delivery != playback.DeliveryTranscodeHLSV3 {
				t.Fatalf("4K source played via %s, want a transcode to the picked quality", plan.Delivery)
			}
		})
	}
}

func dubFallbackFixtureV3(t *testing.T, lowerLanguage string, settings map[string]string, configure func(*versionChangeFixtureV3)) *versionChangeFixtureV3 {
	t.Helper()
	f := newVersionChangeFixtureV3(t, func(f *versionChangeFixtureV3) {
		f.source.AudioTracks = []models.AudioTrack{{Language: "en", Codec: "aac", Channels: 6, Layout: "5.1", Default: true}}
		f.source.ExternalSubtitles = nil
		f.alternate.AudioTracks = []models.AudioTrack{{Language: lowerLanguage, Codec: "aac", Channels: 2, Layout: "stereo", Default: true}}
		f.alternate.ExternalSubtitles, f.alternate.SubtitleTracks = nil, nil
		english := 0
		f.startRequest.AudioTrackIndex = &english
		f.startRequest.AudioTrackID = playback.TrackIDV3(f.source.ID, "audio", english)
		f.startRequest.SubtitleTrackIndex, f.startRequest.SubtitleTrackID = nil, ""
		f.handler.SettingsRepo = &mutablePlaybackSettingsV3{values: settings}
		f.handler.PlaybackConfig = playbackTestConfig(writePlaybackTestFFmpeg(t), t.TempDir())
		presetLocalRegistryV3(f.handler, playback.NewTransformationRegistryV3([]playback.TransformationSpecV3{
			{Name: playback.TransformationVideoToH264V3, RecipeVersion: playback.TransformationVideoToH264RecipeVersionV3, Available: true},
			{Name: playback.TransformationAudioToAACV3, RecipeVersion: playback.TransformationAudioToAACRecipeVersionV3, Available: true},
		}))
		if configure != nil {
			configure(f)
		}
	})
	t.Cleanup(func() { f.handler.tm.CloseTranscodeSession(f.started.SessionID, "") })
	return f
}

func hasWarningV3(plan *playback.PlanV3, code string) bool {
	for _, warning := range plan.DegradationWarnings {
		if warning.Code == code {
			return true
		}
	}
	return false
}

// A dub played as the last resort still reports the subtitle it could not
// carry.
func TestLowerVersionDubLastResortReportsDroppedSubtitle(t *testing.T) {
	f := dubFallbackFixtureV3(t, "fr", map[string]string{"allow_4k_transcode": "false"}, func(f *versionChangeFixtureV3) {
		f.source.ExternalSubtitles = []models.ExternalSubtitle{{Path: writePlaybackTestMediaFile(t, "movie.eng.srt"), Language: "eng", Format: "srt"}}
		subtitle := 0
		f.startRequest.SubtitleTrackIndex = &subtitle
		f.startRequest.SubtitleTrackID = playback.TrackIDV3(f.source.ID, "subtitle", subtitle)
		f.startRequest.QualityPreference = "1080p"
	})
	plan := f.started.PlaybackPlan
	if plan.EffectiveMediaFileID != f.alternate.ID {
		t.Fatalf("played file %d, want the 1080p version %d as the last resort", plan.EffectiveMediaFileID, f.alternate.ID)
	}
	if !hasWarningV3(plan, playback.SubtitleTrackUnavailableWarningV3().Code) {
		t.Fatalf("warnings = %+v, want %s", plan.DegradationWarnings, playback.SubtitleTrackUnavailableWarningV3().Code)
	}
}

// When the 4K file is refused only for its subtitle, it plays without the
// subtitle in the viewer's language before a dub that lacks the subtitle too.
func TestSubtitleRefusalPrefersRequestedFileOverDub(t *testing.T) {
	f := dubFallbackFixtureV3(t, "fr", map[string]string{"allow_4k_transcode": "false"}, func(f *versionChangeFixtureV3) {
		f.source.SubtitleTracks = []models.SubtitleTrack{{Index: 3, Codec: "hdmv_pgs_subtitle", Language: "eng"}}
		subtitle := 0
		f.startRequest.SubtitleTrackIndex = &subtitle
		f.startRequest.SubtitleTrackID = playback.TrackIDV3(f.source.ID, "subtitle", subtitle)
		f.startRequest.QualityPreference = playback.QualityOriginalV3
	})
	plan := f.started.PlaybackPlan
	if plan.EffectiveMediaFileID != f.source.ID || plan.SelectedTracks.Subtitle != nil {
		t.Fatalf("played file %d with subtitle %v, want the English 4K file %d without its subtitle",
			plan.EffectiveMediaFileID, plan.SelectedTracks.Subtitle, f.source.ID)
	}
	if !hasWarningV3(plan, playback.SubtitleNotShownWarningV3().Code) {
		t.Fatalf("warnings = %+v, want %s", plan.DegradationWarnings, playback.SubtitleNotShownWarningV3().Code)
	}
}

// A quality replan follows the same rule as a start: with the lower version
// preferred for transcodes, a 1080p pick transcodes the English 4K file rather
// than playing the French 1080p version.
func TestQualityReplanPassesOverPreferredDub(t *testing.T) {
	f := dubFallbackFixtureV3(t, "fr", map[string]string{"allow_4k_transcode": "true", "prefer_lower_version_transcode": "true"}, func(f *versionChangeFixtureV3) {
		f.startRequest.QualityPreference = playback.QualityOriginalV3
	})
	if f.started.PlaybackPlan.EffectiveMediaFileID != f.source.ID {
		t.Fatalf("start played file %d, want the 4K source %d", f.started.PlaybackPlan.EffectiveMediaFileID, f.source.ID)
	}
	replanned := f.replan(t, f.started, "dub-quality-0001", playback.ReplanOperationQualityChangeV3, "1080p", f.started.PlaybackPlan.SelectedTracks)
	t.Cleanup(func() { f.handler.tm.CloseTranscodeSession(replanned.SessionID, "") })
	plan := replanned.PlaybackPlan
	if plan.EffectiveMediaFileID != f.source.ID || plan.Delivery != playback.DeliveryTranscodeHLSV3 {
		t.Fatalf("1080p replan played file %d via %s, want the English 4K file %d transcoded",
			plan.EffectiveMediaFileID, plan.Delivery, f.source.ID)
	}
}

func TestSameAudioLanguageV3(t *testing.T) {
	cases := []struct {
		a, b string
		want bool
	}{
		{"en", "fr", false},
		{"en", "eng", true},
		{"zh", "cmn", true},
		{"chi", "cmn", true},
		{"zh", "yue", false},
		{"ar", "arb", true},
		{"en", "mul", true},
		{"en", "zxx", true},
		{"en", "und", true},
		{"en", "qaa", true},
		{"en", "", true},
		{"en", "jp", false},
		{"en", "cz", false},
		{"jp", "jp", true},
	}
	for _, tc := range cases {
		if got := sameAudioLanguageV3(tc.a, tc.b); got != tc.want {
			t.Errorf("sameAudioLanguageV3(%q, %q) = %v, want %v", tc.a, tc.b, got, tc.want)
		}
	}
}

// A replan judges another version against the language the viewer chose, not
// the file being replaced: a session that fell back to a French dub and is
// refused there goes back to English when an English version plays.
func TestAlternateVersionUsesViewersChosenLanguage(t *testing.T) {
	f := dubFallbackFixtureV3(t, "fr", map[string]string{"allow_4k_transcode": "true"}, func(f *versionChangeFixtureV3) {
		f.startRequest.QualityPreference = playback.QualityOriginalV3
	})
	english := *f.alternate
	english.ID = 126
	english.AudioTracks = []models.AudioTrack{{Language: "en", Codec: "aac", Channels: 2, Layout: "stereo", Default: true}}
	otherDub := *f.alternate
	otherDub.ID = 127

	ctx := newAuthorizedPlaybackContext()
	settings, err := f.handler.plannerSettingsV3Result(ctx)
	if err != nil {
		t.Fatal(err)
	}
	planning := planningV3{plannerRequestedFile: f.source, settings: settings}
	refused := alternateCandidateV3{
		file: f.alternate, request: f.startRequest, audioIndex: 0,
		result: playback.PlannerResultV3{Terminal: &playback.TerminalV3{Reason: playback.TerminalNoAlternateVersionV3}},
	}
	for _, tc := range []struct {
		name     string
		language string
		want     int
	}{
		{name: "desired English", language: "en", want: english.ID},
		{name: "no desired track falls back to the refused file's language", language: "", want: otherDub.ID},
	} {
		t.Run(tc.name, func(t *testing.T) {
			chosen, _, _ := f.handler.planAlternateVersionV3(ctx, alternateFallbackV3{
				planning: planning, alternates: []*models.MediaFile{&otherDub, &english},
				mapTracks: func(*models.MediaFile, *playback.StartRequestV3) (int, bool, error) {
					return 0, false, nil
				},
				audioLanguage: tc.language,
			}, refused)
			if chosen.file == nil || chosen.file.ID != tc.want {
				t.Fatalf("chose %+v, want file %d", chosen.file, tc.want)
			}
		})
	}
}
