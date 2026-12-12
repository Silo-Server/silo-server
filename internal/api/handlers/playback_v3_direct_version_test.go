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

func TestPlanStartV3PrefersDirectPlayVersion(t *testing.T) {
	tests := []struct {
		name       string
		change     func(*playback.StartRequestV3, *models.MediaFile)
		wantMethod playback.PlayMethod
	}{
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
		{name: "sibling over bandwidth budget", change: func(req *playback.StartRequestV3, _ *models.MediaFile) {
			req.BandwidthEstimateKbps = new(9_000)
		}},
		{name: "sibling within bandwidth budget", wantMethod: playback.PlayDirect, change: func(req *playback.StartRequestV3, _ *models.MediaFile) {
			req.BandwidthEstimateKbps = new(12_000)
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
			handler.v3Registry = playback.NewTransformationRegistryV3([]playback.TransformationSpecV3{
				{Name: playback.TransformationAudioToAACV3, RecipeVersion: playback.TransformationAudioToAACRecipeVersionV3, Available: true},
				{Name: playback.TransformationVideoToH264V3, RecipeVersion: playback.TransformationVideoToH264RecipeVersionV3, Available: true},
			})
			handler.FileVersionFetcher = testPlaybackFileVersionFetcher{byContent: map[string][]*models.MediaFile{
				source.ContentID: {source, sibling},
			}}

			req := v3HandlerStartRequest()
			req.QualityPreference = playback.QualityAutoV3
			req.AudioTrackIndex, req.SubtitleTrackIndex = new(0), new(0)
			req.ClientPlaybackContext.Deliveries[playback.DeliveryClassHLSV3] = playback.DeliveryCapabilityV3{
				Enabled: true, SupportedOnDevice: true, Containers: []string{"hls"},
				VideoCodecs: []string{"h264"}, AudioDecodeCodecs: []string{"aac"},
				Subtitles: playback.DeliverySubtitleCapabilitiesV3{SidecarText: true},
			}
			if tt.change != nil {
				tt.change(&req, sibling)
			}

			r := httptest.NewRequest(http.MethodPost, "/", nil)
			r = r.WithContext(access.SetScope(r.Context(), access.Scope{AllowedLibraryIDs: []int{1}}))
			settings := playback.PlannerSettingsV3{TranscodeEnabled: true, Allow4KTranscode: true}
			planned, warnings := handler.planStartV3(r, planningV3{plannerRequestedFile: source, settings: settings}, req, source, source, 0)
			checkDirectPlayVersionPlan(t, planned, warnings, source.ID, sibling.ID, tt.wantMethod)
		})
	}
}

func checkDirectPlayVersionPlan(t *testing.T, planned alternateCandidateV3, warnings []playback.DegradationWarningV3, sourceID, siblingID int, method playback.PlayMethod) {
	t.Helper()
	plan := planned.result.Plan
	if plan == nil {
		t.Fatalf("expected playable plan, got terminal %+v", planned.result.Terminal)
	}
	excerpt, err := json.Marshal(struct {
		RequestedID    int                       `json:"requested_media_file_id"`
		EffectiveID    int                       `json:"effective_media_file_id"`
		Delivery       playback.DeliveryV3       `json:"delivery"`
		SelectedTracks playback.SelectedTracksV3 `json:"selected_tracks"`
	}{plan.RequestedMediaFileID, plan.EffectiveMediaFileID, plan.Delivery, plan.SelectedTracks})
	if err != nil {
		t.Fatal(err)
	}
	t.Log(string(excerpt))
	wantID, wantMethod := sourceID, playback.PlayTranscode
	if method != "" {
		wantID, wantMethod = siblingID, method
	}
	if plan.RequestedMediaFileID != sourceID || plan.EffectiveMediaFileID != wantID || planned.result.PlayMethod != wantMethod || len(warnings) != 0 {
		t.Fatalf("expected effective file %d via %s without fallback warnings", wantID, wantMethod)
	}
	if plan.SelectedTracks.Audio == nil || plan.SelectedTracks.Audio.ID != playback.TrackIDV3(wantID, "audio", 0) ||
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
