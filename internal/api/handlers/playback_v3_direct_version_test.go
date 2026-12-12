package handlers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/playback"
)

func TestPlanStartV3PrefersDirectPlayVersion(t *testing.T) {
	tests := []struct {
		name       string
		change     func(*playback.StartRequestV3, *models.MediaFile)
		wantDirect bool
	}{
		{name: "automatic", wantDirect: true},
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
			checkDirectPlayVersionPlan(t, planned, warnings, source.ID, sibling.ID, tt.wantDirect)
		})
	}
}

func checkDirectPlayVersionPlan(t *testing.T, planned alternateCandidateV3, warnings []playback.DegradationWarningV3, sourceID, siblingID int, direct bool) {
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
	if direct {
		wantID, wantMethod = siblingID, playback.PlayDirect
	}
	if plan.RequestedMediaFileID != sourceID || plan.EffectiveMediaFileID != wantID || planned.result.PlayMethod != wantMethod || len(warnings) != 0 {
		t.Fatalf("expected effective file %d via %s without fallback warnings", wantID, wantMethod)
	}
	if plan.SelectedTracks.Audio == nil || plan.SelectedTracks.Audio.ID != playback.TrackIDV3(wantID, "audio", 0) ||
		plan.SelectedTracks.Subtitle == nil || plan.SelectedTracks.Subtitle.ID != playback.TrackIDV3(wantID, "subtitle", 0) {
		t.Fatal("expected selected audio and subtitle to be preserved")
	}
}
