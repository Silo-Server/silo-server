package handlers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/playback"
)

type directPlayVersionCaseV3 struct {
	name             string
	change           func(*playback.StartRequestV3, *models.MediaFile)
	wantMethod       playback.PlayMethod
	audioConversion  bool
	oversizedSibling bool
	hdr              bool
	wantOriginal     bool
	wantWarnings     []string
	preferAudio      bool
}

func TestPlanStartV3PrefersDirectPlayVersion(t *testing.T) {
	tests := []directPlayVersionCaseV3{
		{name: "automatic", wantMethod: playback.PlayDirect},
		{name: "explicit quality", change: func(req *playback.StartRequestV3, _ *models.MediaFile) {
			req.QualityPreference = "1080p"
		}},
		{name: "lower resolution without estimate", change: func(_ *playback.StartRequestV3, sibling *models.MediaFile) {
			sibling.Resolution = "480p"
			sibling.VideoTracks[0].Width, sibling.VideoTracks[0].Height = 854, 480
			sibling.Bitrate, sibling.VideoTracks[0].Bitrate = 1200, 1200
		}},
		{name: "lower resolution on fast link", change: func(req *playback.StartRequestV3, sibling *models.MediaFile) {
			req.BandwidthEstimateKbps = new(100_000)
			sibling.Resolution = "480p"
			sibling.VideoTracks[0].Width, sibling.VideoTracks[0].Height = 854, 480
			sibling.Bitrate, sibling.VideoTracks[0].Bitrate = 1200, 1200
		}},
		{name: "sibling over bandwidth budget", audioConversion: true, wantOriginal: true, wantMethod: playback.PlayRemux, wantWarnings: []string{"quality_reduction_unavailable", "audio_converted"}, change: func(req *playback.StartRequestV3, _ *models.MediaFile) {
			req.BandwidthEstimateKbps = new(9_000)
		}},
		{name: "sibling within bandwidth budget", audioConversion: true, wantMethod: playback.PlayDirect, change: func(req *playback.StartRequestV3, _ *models.MediaFile) {
			req.BandwidthEstimateKbps = new(12_000)
		}},
		{name: "sibling exceeds device resolution", oversizedSibling: true, wantMethod: playback.PlayDirect},
		{name: "copy remux exceeds device resolution", oversizedSibling: true, wantMethod: playback.PlayRemux, change: func(req *playback.StartRequestV3, _ *models.MediaFile) {
			delete(req.ClientPlaybackContext.Deliveries, playback.DeliveryClassOriginalHTTPV3)
		}},
		{name: "HDR copy remux exceeds device resolution", oversizedSibling: true, audioConversion: true, hdr: true, wantMethod: playback.PlayRemux, change: func(req *playback.StartRequestV3, _ *models.MediaFile) {
			delete(req.ClientPlaybackContext.Deliveries, playback.DeliveryClassOriginalHTTPV3)
		}},
		{name: "copy remux refines preferred audio", wantMethod: playback.PlayRemux, audioConversion: true, preferAudio: true,
			change: func(req *playback.StartRequestV3, sibling *models.MediaFile) {
				delete(req.ClientPlaybackContext.Deliveries, playback.DeliveryClassOriginalHTTPV3)
				req.AudioTrackIndex = nil
				sibling.CodecAudio = "ac3"
				sibling.AudioTracks = []models.AudioTrack{
					{Language: "eng", Codec: "ac3", Channels: 2, Layout: "stereo", Default: true},
					{Language: "en", Codec: "aac", Channels: 2, Layout: "stereo"},
				}
			}},
		{name: "copy remux", wantMethod: playback.PlayRemux, change: func(req *playback.StartRequestV3, sibling *models.MediaFile) {
			delete(req.ClientPlaybackContext.Deliveries, playback.DeliveryClassOriginalHTTPV3)
			sibling.Container = "mkv"
		}},
		{name: "runtime outside alias tolerance", change: func(_ *playback.StartRequestV3, sibling *models.MediaFile) {
			sibling.Duration -= 3
		}},
		{name: "pinned", change: func(req *playback.StartRequestV3, _ *models.MediaFile) {
			req.AllowAlternateVersions = new(false)
		}},
		{name: "inaccessible sibling", change: func(_ *playback.StartRequestV3, sibling *models.MediaFile) {
			sibling.MediaFolderID = 2
		}},
		{name: "different runtime", change: func(_ *playback.StartRequestV3, sibling *models.MediaFile) {
			sibling.Duration += 30
		}},
		{name: "unknown runtime", change: func(_ *playback.StartRequestV3, sibling *models.MediaFile) {
			sibling.Duration = 0
		}},
		{name: "different audio language", change: func(_ *playback.StartRequestV3, sibling *models.MediaFile) {
			sibling.AudioTracks[0].Language = "fra"
		}},
		{name: "missing subtitle", change: func(_ *playback.StartRequestV3, sibling *models.MediaFile) {
			sibling.ExternalSubtitles = nil
		}},
		{name: "subtitle needs burn-in", change: func(_ *playback.StartRequestV3, sibling *models.MediaFile) {
			sibling.ExternalSubtitles = nil
			sibling.SubtitleTracks = []models.SubtitleTrack{{Language: "eng", Codec: "hdmv_pgs_subtitle"}}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			testDirectPlayVersionV3(t, tt)
		})
	}
}

func testDirectPlayVersionV3(t *testing.T, tt directPlayVersionCaseV3) {
	t.Helper()
	source := v3HandlerFixtureFile(t)
	source.MediaFolderID = 1
	source.Bitrate, source.VideoTracks[0].Bitrate = 32_000, 32_000
	source.AudioTracks[0].Language = "eng"
	source.ExternalSubtitles = []models.ExternalSubtitle{{Language: "eng", Format: "vtt"}}

	sibling := lowerAlternateFileV3(source)
	sibling.Duration -= 3
	sibling.AudioTracks = []models.AudioTrack{{Language: "en", Codec: "aac", Channels: 2, Layout: "stereo", Default: true}}
	handler := newKeyedPlaybackHandler(playback.NewSessionManager(0, 0))
	handler.PlaybackConfig = playbackTestConfig("", "")
	transformations := []playback.TransformationSpecV3{
		{Name: playback.TransformationAudioToAACV3, RecipeVersion: playback.TransformationAudioToAACRecipeVersionV3, Available: true},
	}
	if tt.audioConversion {
		source.Bitrate, source.VideoTracks[0].Bitrate = 8_000, 8_000
		source.CodecAudio, source.AudioTracks[0].Codec = "ac3", "ac3"
	} else {
		transformations = append(transformations, playback.TransformationSpecV3{
			Name: playback.TransformationVideoToH264V3, RecipeVersion: playback.TransformationVideoToH264RecipeVersionV3, Available: true,
		})
	}
	handler.v3Registry = playback.NewTransformationRegistryV3(transformations)
	versions := []*models.MediaFile{source, sibling}
	if tt.oversizedSibling {
		oversized := uhdSourceFileV3(t)
		oversized.ID, oversized.MediaFolderID = 85, source.MediaFolderID
		oversized.Bitrate, oversized.VideoTracks[0].Bitrate = 16_000, 16_000
		oversized.AudioTracks, oversized.ExternalSubtitles = sibling.AudioTracks, sibling.ExternalSubtitles
		versions = append(versions, oversized)
	}
	handler.FileVersionFetcher = testPlaybackFileVersionFetcher{byContent: map[string][]*models.MediaFile{
		source.ContentID: versions,
	}}

	req := v3HandlerStartRequest()
	req.QualityPreference = playback.QualityAutoV3
	req.AudioTrackIndex, req.SubtitleTrackIndex = new(0), new(0)
	req.ClientPlaybackContext.Deliveries[playback.DeliveryClassHLSV3] = playback.DeliveryCapabilityV3{
		Enabled: true, SupportedOnDevice: true, Containers: []string{"hls"},
		VideoCodecs: []string{"h264"}, AudioDecodeCodecs: []string{"aac"},
		Subtitles: playback.DeliverySubtitleCapabilitiesV3{SidecarText: true},
	}
	if tt.oversizedSibling {
		decode := &req.Capabilities.VideoDecode[0]
		decode.Levels = []int{41, 51}
		decode.MaxWidth, decode.MaxHeight = 3840, 2160
	}
	if tt.hdr {
		configureHDRCopyVersionsV3(&req, versions)
	}
	if tt.change != nil {
		tt.change(&req, sibling)
	}

	r := httptest.NewRequest(http.MethodPost, "/", nil)
	r = r.WithContext(access.SetScope(r.Context(), access.Scope{AllowedLibraryIDs: []int{1}}))
	settings := playback.PlannerSettingsV3{TranscodeEnabled: true, Allow4KTranscode: !tt.oversizedSibling}
	planning := planningV3{plannerRequestedFile: source, settings: settings}
	wantAudio := 0
	if tt.preferAudio {
		planning.preferredAudio = new(0)
		wantAudio = 1
	}
	planned, warnings := handler.planStartV3(r, planning, req, source, source, 0)
	wantID, wantMethod := sibling.ID, tt.wantMethod
	if wantMethod == "" {
		wantID, wantMethod = source.ID, playback.PlayTranscode
	}
	if tt.wantOriginal {
		wantID = source.ID
	}
	checkDirectPlayVersionPlan(t, planned, warnings, source.ID, wantID, wantMethod, tt.wantWarnings, wantAudio)
	if tt.hdr && planned.result.Plan.EffectiveRecipe.DynamicRange != playback.DynamicRangeHDR10V3 {
		t.Fatal("expected the copy remux to preserve HDR10")
	}
	if tt.audioConversion && tt.wantOriginal && !planned.result.TranscodeAudio {
		t.Fatal("expected the original plan to convert audio")
	}
}

func configureHDRCopyVersionsV3(req *playback.StartRequestV3, versions []*models.MediaFile) {
	for _, file := range versions {
		file.CodecVideo = "hevc"
		track := &file.VideoTracks[0]
		track.Codec, track.Profile, track.Level, track.BitDepth = "hevc", "main 10", 153, 10
		track.VideoRange, track.VideoRangeType = "HDR", "HDR10"
	}
	req.Capabilities.CodecsVideo = []string{"hevc"}
	req.Capabilities.CodecsVideoHardware = []string{"hevc"}
	decode := &req.Capabilities.VideoDecode[0]
	decode.Codec, decode.Profiles, decode.Levels, decode.BitDepths = "hevc", []string{"main 10"}, []int{153}, []int{10}
	hdr := &playback.HDRCapabilitiesV3{HDR10: true}
	req.Capabilities.HDRDetails = hdr
	req.ClientPlaybackContext.Output.HDRDetails = hdr
	hls := req.ClientPlaybackContext.Deliveries[playback.DeliveryClassHLSV3]
	hls.VideoCodecs, hls.HDRDetails = []string{"hevc"}, hdr
	req.ClientPlaybackContext.Deliveries[playback.DeliveryClassHLSV3] = hls
}

func checkDirectPlayVersionPlan(t *testing.T, planned alternateCandidateV3, warnings []playback.DegradationWarningV3, sourceID, wantID int, wantMethod playback.PlayMethod, wantWarnings []string, wantAudio int) {
	t.Helper()
	plan := planned.result.Plan
	if plan == nil {
		t.Fatalf("expected playable plan, got terminal %+v", planned.result.Terminal)
	}
	excerpt, err := json.Marshal(struct {
		RequestedID    int                             `json:"requested_media_file_id"`
		EffectiveID    int                             `json:"effective_media_file_id"`
		Delivery       playback.DeliveryV3             `json:"delivery"`
		SelectedTracks playback.SelectedTracksV3       `json:"selected_tracks"`
		Height         int                             `json:"source_height"`
		DynamicRange   string                          `json:"dynamic_range"`
		Warnings       []playback.DegradationWarningV3 `json:"degradation_warnings,omitempty"`
	}{plan.RequestedMediaFileID, plan.EffectiveMediaFileID, plan.Delivery, plan.SelectedTracks, plan.Source.Height, plan.EffectiveRecipe.DynamicRange, plan.DegradationWarnings})
	if err != nil {
		t.Fatal(err)
	}
	t.Log(string(excerpt))
	if plan.RequestedMediaFileID != sourceID || plan.EffectiveMediaFileID != wantID || planned.result.PlayMethod != wantMethod || len(warnings) != 0 {
		t.Fatalf("expected effective file %d via %s without alternate warnings", wantID, wantMethod)
	}
	var gotWarnings []string
	for _, warning := range plan.DegradationWarnings {
		gotWarnings = append(gotWarnings, warning.Code)
	}
	if !slices.Equal(gotWarnings, wantWarnings) {
		t.Fatalf("plan warnings = %v, want %v", gotWarnings, wantWarnings)
	}
	if plan.SelectedTracks.Audio == nil || plan.SelectedTracks.Audio.ID != playback.TrackIDV3(wantID, "audio", wantAudio) ||
		plan.SelectedTracks.Subtitle == nil || plan.SelectedTracks.Subtitle.ID != playback.TrackIDV3(wantID, "subtitle", 0) {
		t.Fatal("expected selected audio and subtitle to be preserved")
	}
}

func TestRankPlaybackVersionsV3PrefersSourceRangeThenBitrate(t *testing.T) {
	source := uhdSourceFileV3(t)
	source.VideoTracks[0].VideoRange, source.VideoTracks[0].VideoRangeType = "HDR", "HDR10"
	lowerHDR := lowerAlternateFileV3(source)
	higherHDR := lowerAlternateFileV3(source)
	higherHDR.ID = 85
	higherHDR.VideoTracks[0].Bitrate = 12_000
	higherSDR := lowerAlternateFileV3(source)
	higherSDR.ID = 86
	higherSDR.VideoTracks[0].Bitrate = 16_000
	higherSDR.VideoTracks[0].VideoRange, higherSDR.VideoTracks[0].VideoRangeType = "SDR", "SDR"
	fallback := alternateFallbackV3{
		planning:   planningV3{plannerRequestedFile: source},
		alternates: []*models.MediaFile{higherSDR, lowerHDR, higherHDR},
	}
	handler := newKeyedPlaybackHandler(playback.NewSessionManager(0, 0))
	ranked := handler.rankPlaybackVersionsV3(t.Context(), fallback, playback.SourceDescriptorFromFileV3(source, 0),
		func(*models.MediaFile, playback.SourceDescriptorV3) bool { return true })
	if !slices.Equal(ranked, []*models.MediaFile{higherHDR, lowerHDR, higherSDR}) {
		t.Fatal("expected the two HDR versions in descending bitrate order, followed by SDR")
	}
}

func TestFindAlternateFilesReusesStartRowsAndRechecksAccess(t *testing.T) {
	source := &models.MediaFile{ID: 42, ContentID: "movie-1", MediaFolderID: 1}
	sibling := &models.MediaFile{ID: 84, ContentID: source.ContentID, MediaFolderID: 2}
	rows := map[string][]*models.MediaFile{source.ContentID: {source, sibling}}
	handler := &PlaybackHandler{FileVersionFetcher: testPlaybackFileVersionFetcher{byContent: rows}}
	ctx := withPlaybackVersionRowsV3(t.Context())

	restricted, err := handler.findAlternateFiles(ctx, source, catalog.AccessFilter{AllowedLibraryIDs: []int{1}})
	if err != nil || len(restricted) != 0 {
		t.Fatalf("restricted candidates = %v, error = %v", restricted, err)
	}
	delete(rows, source.ContentID)

	allowed, err := handler.findAlternateFiles(ctx, source, catalog.AccessFilter{AllowedLibraryIDs: []int{1, 2}})
	if err != nil || !slices.Equal(allowed, []*models.MediaFile{sibling}) {
		t.Fatalf("expected the authorized sibling from the cached rows, got %v, error = %v", allowed, err)
	}
}
