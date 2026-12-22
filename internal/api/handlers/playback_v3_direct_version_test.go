package handlers

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/tonemap"
)

func TestPlanStartV3PrefersDirectPlayVersion(t *testing.T) {
	runDirectVersionCasesV3(t, []directVersionCaseV3{
		{name: "video conversion"},
		{name: "only the audio is converted", want: playback.PlayRemux, change: func(_ *playback.StartRequestV3, v versionPairV3) {
			v.source.Bitrate, v.source.VideoTracks[0].Bitrate = 8_000, 8_000
			v.source.CodecAudio, v.source.AudioTracks[0].Codec = "ac3", "ac3"
		}},
		{name: "explicit quality", want: playback.PlayTranscode, change: func(req *playback.StartRequestV3, _ versionPairV3) {
			req.QualityPreference = "1080p"
		}},
		{name: "explicit version", want: playback.PlayTranscode, change: func(req *playback.StartRequestV3, _ versionPairV3) {
			req.AllowAlternateVersions = new(false)
		}},
		{name: "inaccessible sibling", want: playback.PlayTranscode, change: func(_ *playback.StartRequestV3, v versionPairV3) {
			v.sibling.MediaFolderID = 2
		}},
		{name: "another presentation part", want: playback.PlayTranscode, change: func(_ *playback.StartRequestV3, v versionPairV3) {
			v.sibling.PresentationPartIndex, v.sibling.PresentationPartTotal = 2, 2
		}},
		{name: "different runtime", want: playback.PlayTranscode, change: func(_ *playback.StartRequestV3, v versionPairV3) {
			v.sibling.Duration = v.source.Duration - 6
		}},
		{name: "unknown runtimes", want: playback.PlayTranscode, change: func(_ *playback.StartRequestV3, v versionPairV3) {
			v.source.Duration, v.sibling.Duration = 0, 0
		}},
		{name: "much lower bitrate", want: playback.PlayTranscode, change: func(_ *playback.StartRequestV3, v versionPairV3) {
			v.sibling.Bitrate, v.sibling.VideoTracks[0].Bitrate = 1_500, 1_500
		}},
		{name: "within the bandwidth budget", change: func(req *playback.StartRequestV3, _ versionPairV3) {
			req.BandwidthEstimateKbps = new(12_000)
		}},
		{name: "over the bandwidth budget", want: playback.PlayTranscode, change: func(req *playback.StartRequestV3, _ versionPairV3) {
			req.BandwidthEstimateKbps = new(9_000)
		}},
		{name: "sibling needs a remux", want: playback.PlayTranscode, change: func(_ *playback.StartRequestV3, v versionPairV3) {
			v.sibling.Container = "mkv"
		}},
		// The start fixture fails the test if planning this one probes tone mapping.
		{name: "HDR sibling the client can't play", want: playback.PlayTranscode, change: func(_ *playback.StartRequestV3, v versionPairV3) {
			v.sibling.CodecVideo = "hevc"
			track := &v.sibling.VideoTracks[0]
			track.Codec, track.Profile, track.Level, track.BitDepth = "hevc", "main 10", 120, 10
			track.VideoRange, track.VideoRangeType = "HDR", "HDR10"
		}},
		{name: "fewer channels than the conversion", want: playback.PlayTranscode, change: func(_ *playback.StartRequestV3, v versionPairV3) {
			v.source.AudioTracks[0].Channels, v.source.AudioTracks[0].Layout = 6, "5.1"
		}},
	})
}

func TestPlanStartV3PrefersDirectVersionKeepingTracks(t *testing.T) {
	runDirectVersionCasesV3(t, []directVersionCaseV3{
		{name: "another regional language", want: playback.PlayTranscode, change: func(_ *playback.StartRequestV3, v versionPairV3) {
			v.source.AudioTracks[0].Language, v.sibling.AudioTracks[0].Language = "es-419", "es-ES"
		}},
		{name: "regional language beside a bare one", change: func(_ *playback.StartRequestV3, v versionPairV3) {
			v.source.AudioTracks[0].Language = "en-US"
		}},
		{name: "audio languages unknown", want: playback.PlayTranscode, change: func(_ *playback.StartRequestV3, v versionPairV3) {
			v.source.AudioTracks[0].Language, v.sibling.AudioTracks[0].Language = "", ""
		}},
		{name: "only audio description on the sibling", want: playback.PlayTranscode, change: func(_ *playback.StartRequestV3, v versionPairV3) {
			v.sibling.AudioTracks[0].Title = "English Audio Description"
		}},
		{name: "same commentary", change: func(_ *playback.StartRequestV3, v versionPairV3) {
			v.source.AudioTracks[0].Title, v.sibling.AudioTracks[0].Title = "Director Commentary", "Director Commentary"
		}},
		{name: "another commentary", want: playback.PlayTranscode, change: func(_ *playback.StartRequestV3, v versionPairV3) {
			v.source.AudioTracks[0].Title, v.sibling.AudioTracks[0].Title = "Director Commentary", "Cast Commentary"
		}},
		{name: "selected subtitle only for the hard of hearing", want: playback.PlayTranscode, change: func(_ *playback.StartRequestV3, v versionPairV3) {
			v.sibling.ExternalSubtitles = []models.ExternalSubtitle{{Language: "eng", Format: "vtt", HearingImpaired: true}}
		}},
		{name: "selected subtitle needs burn-in", want: playback.PlayTranscode, change: func(_ *playback.StartRequestV3, v versionPairV3) {
			v.sibling.ExternalSubtitles = nil
			v.sibling.SubtitleTracks = []models.SubtitleTrack{{Language: "eng", Codec: "hdmv_pgs_subtitle"}}
		}},
		{name: "subtitles off and none on the sibling", want: playback.PlayTranscode, change: func(req *playback.StartRequestV3, v versionPairV3) {
			req.SubtitleTrackIndex, v.sibling.ExternalSubtitles = nil, nil
		}},
		{name: "subtitles off and only forced on the sibling", want: playback.PlayTranscode, change: func(req *playback.StartRequestV3, v versionPairV3) {
			req.SubtitleTrackIndex = nil
			v.sibling.ExternalSubtitles = []models.ExternalSubtitle{{Language: "eng", Format: "vtt", Forced: true}}
		}},
		{name: "unselected forced subtitle missing", want: playback.PlayTranscode, change: func(_ *playback.StartRequestV3, v versionPairV3) {
			v.source.ExternalSubtitles = append(v.source.ExternalSubtitles, models.ExternalSubtitle{Language: "eng", Format: "vtt", Forced: true})
		}},
		{name: "unplayable forced subtitle missing", change: func(_ *playback.StartRequestV3, v versionPairV3) {
			v.source.SubtitleTracks = []models.SubtitleTrack{{Language: "eng", Codec: "arib_caption", Forced: true}}
		}},
		{name: "subtitles in other languages missing", change: func(_ *playback.StartRequestV3, v versionPairV3) {
			v.source.SubtitleTracks = []models.SubtitleTrack{{Language: "fre", Codec: "subrip"}, {Language: "ger", Codec: "subrip", Forced: true}, {Codec: "subrip", Forced: true}}
		}},
		{name: "unselected audio language missing", want: playback.PlayTranscode, change: func(_ *playback.StartRequestV3, v versionPairV3) {
			v.source.AudioTracks = append(v.source.AudioTracks, models.AudioTrack{Language: "de", Codec: "aac", Channels: 2, Layout: "stereo"})
		}},
	})
}

// versionPairV3 is the requested file, whose video the client needs converted,
// and an 8 Mbps sibling the client plays directly.
type versionPairV3 struct{ source, sibling *models.MediaFile }

type directVersionCaseV3 struct {
	name   string
	change func(*playback.StartRequestV3, versionPairV3)
	// want is how the requested file plays; empty means the sibling plays directly.
	want playback.PlayMethod
}

// runDirectVersionCasesV3 plans an Auto start of each case's pair, with the
// only audio track and an external subtitle selected.
func runDirectVersionCasesV3(t *testing.T, cases []directVersionCaseV3) {
	t.Helper()
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			source, sibling := videoConversionVersionsV3(t)
			sibling.Duration -= 3
			for _, file := range []*models.MediaFile{source, sibling} {
				file.MediaFolderID = 1
				file.ExternalSubtitles = []models.ExternalSubtitle{{Language: "eng", Format: "vtt"}}
			}
			handler, req := videoConversionStartV3(t, source, sibling)
			req.AudioTrackIndex, req.SubtitleTrackIndex = new(0), new(0)
			if tt.change != nil {
				tt.change(&req, versionPairV3{source, sibling})
			}
			ctx := access.SetScope(t.Context(), access.Scope{AllowedLibraryIDs: []int{1}})
			planned := planVideoConversionStartV3(t, ctx, handler, req, source)
			plan := planned.result.Plan
			t.Logf("requested file %d, plays file %d by %s", plan.RequestedMediaFileID, plan.EffectiveMediaFileID, planned.result.PlayMethod)
			if tt.want != "" {
				if plan.EffectiveMediaFileID != source.ID || planned.result.PlayMethod != tt.want {
					t.Fatalf("want file %d by %s", source.ID, tt.want)
				}
				return
			}
			if plan.EffectiveMediaFileID != sibling.ID || planned.result.PlayMethod != playback.PlayDirect {
				t.Fatalf("want file %d by %s", sibling.ID, playback.PlayDirect)
			}
			if tracks := plan.SelectedTracks; tracks.Audio == nil || tracks.Audio.ID != playback.TrackIDV3(sibling.ID, "audio", 0) ||
				tracks.Subtitle == nil || tracks.Subtitle.ID != playback.TrackIDV3(sibling.ID, "subtitle", 0) {
				t.Fatalf("selected tracks = %+v, want the sibling's audio and subtitle", tracks)
			}
			if len(plan.AvailableQualities) < 2 {
				t.Fatalf("qualities = %+v, want the original and lower ones", plan.AvailableQualities)
			}
		})
	}
}

// The requested file already plays, so the start passes over a version that
// needs a metadata repair or sits on an offline drive for one that is ready.
func TestPlanStartV3PrefersOnlyReadyDirectVersions(t *testing.T) {
	root := t.TempDir()
	for _, tc := range []struct {
		name  string
		block func(*models.MediaFile)
	}{
		{"metadata needs a probe", func(file *models.MediaFile) { file.ProbeSource = "" }},
		{"drive is offline", func(file *models.MediaFile) { file.FilePath = filepath.Join(root, "unmounted", "movie.mp4") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source, blocked := videoConversionVersionsV3(t)
			blocked.ProbeSource, blocked.ProbeUpdatedAt = "local", new(time.Now())
			blocked.Chapters, blocked.VideoTracks[0].ColorRange = []models.MediaChapter{}, "tv"
			ready := lowerAlternateFileV3(blocked)
			ready.ID, ready.Bitrate = 85, 7_000
			tc.block(blocked)
			handler, req := videoConversionStartV3(t, source, blocked, ready)
			handler.ProbeEnsurer = repairingProbeEnsurer{}
			planned := planVideoConversionStartV3(t, withSourceReachV3(t.Context()), handler, req, source)
			if planned.file.ID != ready.ID || planned.result.PlayMethod != playback.PlayDirect {
				t.Fatalf("planned file %d by %s, want %d by %s", planned.file.ID, planned.result.PlayMethod, ready.ID, playback.PlayDirect)
			}
		})
	}
}

// A version its stored metadata already rules out isn't looked for on disk,
// so its offline drive costs the start nothing.
func TestPlanStartV3ChecksOnlyEligibleDirectVersionsOnDisk(t *testing.T) {
	source, lower := videoConversionVersionsV3(t)
	lower.VideoTracks[0].Width, lower.VideoTracks[0].Height = 854, 480
	lower.FilePath = filepath.Join(t.TempDir(), "unmounted", "movie.mp4")
	handler, req := videoConversionStartV3(t, source, lower)
	ctx := withSourceReachV3(t.Context())
	planVideoConversionStartV3(t, ctx, handler, req, source)
	if sourceOutOfReachV3(ctx, lower) {
		t.Fatal("the start looked for a version it could not choose")
	}
}

// A start that named no audio track plays a sibling's other track in the same
// language when only that one plays as it is, and later replans remember it,
// whether compatibility or the bandwidth budget chose the sibling.
func TestStartPlaybackV2RefinesAudioOnDirectVersion(t *testing.T) {
	for _, tc := range []struct {
		name         string
		estimateKbps *int
	}{
		{name: "no estimate"},
		{name: "bandwidth estimate", estimateKbps: new(12_000)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source, sibling := languageVersionV3(t, 42, 32_000, "en", "ac3"), languageVersionV3(t, 84, 8_000, "en", "aac")
			sibling.AudioTracks = append(sibling.AudioTracks, models.AudioTrack{Language: "en", Codec: "ac3", Channels: 2, Layout: "stereo"})
			_, request := videoConversionStartV3(t, source)
			request.BandwidthEstimateKbps = tc.estimateKbps
			handler := audioLimitsHandlerV3(playback.SessionLimits{}, source, source, sibling)
			presetLocalRegistryV3(handler, videoConversionRegistryV3())
			played, err := handler.StartPlaybackV2(newAuthorizedPlaybackContext(), PlaybackCaller{UserID: 1, ProfileID: "profile-1", InstallationID: serviceInstallation}, request)
			if err != nil {
				t.Fatalf("start: %v", err)
			}
			plan := played.PlaybackPlan
			if plan == nil {
				t.Fatalf("expected a playable plan, got terminal %+v", played.Terminal)
			}
			if plan.EffectiveMediaFileID != sibling.ID || plan.SelectedTracks.Audio == nil ||
				plan.SelectedTracks.Audio.ID != playback.TrackIDV3(sibling.ID, "audio", 0) {
				t.Fatalf("played file %d with audio %+v, want the AAC track of file %d", plan.EffectiveMediaFileID, plan.SelectedTracks.Audio, sibling.ID)
			}
			record, err := handler.PlanStoreV3.GetAttemptByPlaybackAttemptID(t.Context(), request.PlaybackAttemptID)
			if err != nil || record.DesiredTracks == nil {
				t.Fatalf("attempt = %+v, err = %v, want its desired tracks", record, err)
			}
			if got := record.DesiredTracks.AlternateAudio; got == nil || got.FileID != sibling.ID || got.Index != 0 {
				t.Fatalf("remembered audio = %+v, want track 0 of file %d", got, sibling.ID)
			}
		})
	}
}

// videoConversionVersionsV3 is a 32 Mbps file the start fixture's client needs
// converted, and an 8 Mbps version (ID 84) it plays directly.
func videoConversionVersionsV3(t *testing.T) (source, sibling *models.MediaFile) {
	t.Helper()
	source = languageVersionV3(t, 42, 32_000, "eng", "aac")
	sibling = lowerAlternateFileV3(source)
	sibling.AudioTracks = []models.AudioTrack{{Language: "en", Codec: "aac", Channels: 2, Layout: "stereo", Default: true}}
	return source, sibling
}

func videoConversionRegistryV3() *playback.TransformationRegistryV3 {
	return playback.NewTransformationRegistryV3([]playback.TransformationSpecV3{
		{Name: playback.TransformationAudioToAACV3, RecipeVersion: playback.TransformationAudioToAACRecipeVersionV3, Available: true},
		{Name: playback.TransformationVideoToH264V3, RecipeVersion: playback.TransformationVideoToH264RecipeVersionV3, Available: true},
	})
}

// videoConversionStartV3 is an Auto start of source beside siblings. It fails
// the test on any tone-map check.
func videoConversionStartV3(t *testing.T, source *models.MediaFile, siblings ...*models.MediaFile) (*PlaybackHandler, playback.StartRequestV3) {
	t.Helper()
	handler := newKeyedPlaybackHandler(playback.NewSessionManager(0, 0))
	handler.PlaybackConfig = playbackTestConfig("", "")
	handler.v3ToneMapProbe = func(context.Context, string, string, string) (tonemap.ProbeResult, error) {
		t.Error("the start checked tone mapping")
		return tonemap.ProbeResult{}, nil
	}
	presetLocalRegistryV3(handler, videoConversionRegistryV3())
	handler.FileVersionFetcher = testPlaybackFileVersionFetcher{byContent: map[string][]*models.MediaFile{
		source.ContentID: append([]*models.MediaFile{source}, siblings...),
	}}
	req := v3HandlerStartRequest()
	req.QualityPreference = playback.QualityAutoV3
	req.ClientPlaybackContext.Deliveries[playback.DeliveryClassHLSV3] = playback.DeliveryCapabilityV3{
		Enabled: true, SupportedOnDevice: true, Containers: []string{"hls"},
		VideoCodecs: []string{"h264"}, AudioDecodeCodecs: []string{"aac"},
		Subtitles: playback.DeliverySubtitleCapabilitiesV3{SidecarText: true},
	}
	return handler, req
}

// planVideoConversionStartV3 plans a start of source and returns the version chosen.
func planVideoConversionStartV3(t *testing.T, ctx context.Context, handler *PlaybackHandler, req playback.StartRequestV3, source *models.MediaFile) alternateCandidateV3 {
	t.Helper()
	planning := planningV3{plannerRequestedFile: source, settings: playback.PlannerSettingsV3{TranscodeEnabled: true, HardwareToneMapEnabled: true}}
	planned, warnings := handler.planStartV3(httptest.NewRequest(http.MethodPost, "/", nil).WithContext(ctx), planning, req, source, source, 0)
	if planned.result.Plan == nil || len(warnings) != 0 {
		t.Fatalf("want a playable plan without warnings, got terminal %+v and %+v", planned.result.Terminal, warnings)
	}
	return planned
}
