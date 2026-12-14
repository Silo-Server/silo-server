package handlers

import (
	"context"
	"maps"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/metadata"
	"github.com/Silo-Server/silo-server/internal/models"
)

// episodeImageService answers the episode still calls; any other ImageService
// call panics through the nil embedded interface.
type episodeImageService struct {
	ImageService
	stills                []metadata.RemoteImage
	seriesIDs, episodeIDs map[string]string
	season, number        int
	uploaded              *metadata.ApplyUploadedItemImageRequest
}

func (s *episodeImageService) FetchEpisodeImages(_ context.Context, seriesIDs map[string]string, _ string, _ int, season, episode int, episodeIDs map[string]string) ([]metadata.RemoteImage, map[string]string, error) {
	s.season, s.number = season, episode
	s.seriesIDs, s.episodeIDs = seriesIDs, episodeIDs
	return s.stills, nil, nil
}

func (s *episodeImageService) ApplyUploadedItemImage(_ context.Context, req metadata.ApplyUploadedItemImageRequest) (*metadata.ApplyUploadedItemImageResult, error) {
	s.uploaded = &req
	return &metadata.ApplyUploadedItemImageResult{
		ApplyItemImageResult: metadata.ApplyItemImageResult{StoredPath: "artwork/upload-still.jpg", Thumbhash: "th"},
		SourcePath:           "upload://sha256:abc",
	}, nil
}

type episodeItems struct{}

func (episodeItems) GetByID(_ context.Context, id string) (*models.MediaItem, error) {
	if id == "series-1" {
		return &models.MediaItem{ContentID: "series-1", Type: "series", TmdbID: "95396", PosterPath: "series-poster.jpg"}, nil
	}
	return nil, catalog.ErrItemNotFound
}

func (s *episodeImageService) ImageProviderIDs(_ context.Context, item *models.MediaItem, _ *models.Season, _ *models.Episode) map[string]string {
	if item.ContentID != "series-1" {
		return nil
	}
	return map[string]string{"tmdb": item.TmdbID, "archive": "show-42"}
}

type episodeSeasons struct{}

func (episodeSeasons) GetByID(context.Context, string) (*models.Season, error) {
	return nil, catalog.ErrSeasonNotFound
}

type episodeRows struct{}

func (episodeRows) GetByID(_ context.Context, id string) (*models.Episode, error) {
	if id != "episode-1" {
		return nil, catalog.ErrEpisodeNotFound
	}
	return &models.Episode{
		ContentID: "episode-1", SeriesID: "series-1", SeasonNumber: 1, EpisodeNumber: 2,
		StillPath: "artwork/current-still.jpg", TmdbID: "987",
	}, nil
}

type recordingArtworkPublisher struct{ selection *catalog.ArtworkSelection }

func (p *recordingArtworkPublisher) PublishArtworkSelection(_ context.Context, s catalog.ArtworkSelection) error {
	p.selection = &s
	return nil
}

func (p *recordingArtworkPublisher) QueueArtworkRevisionGC(context.Context, string, string, time.Time) error {
	return nil
}

func newEpisodeImageHandler(svc *episodeImageService, pub *recordingArtworkPublisher) *AdminImageHandler {
	return &AdminImageHandler{
		items: episodeItems{}, seasons: episodeSeasons{}, episodes: episodeRows{},
		imageSvc: svc, detailSvc: pub,
	}
}

func TestAdminEpisodeImagesListStillsAndCurrentStill(t *testing.T) {
	svc := &episodeImageService{stills: []metadata.RemoteImage{
		{ProviderID: "tmdb", URL: "/tmdb-still.jpg", Type: metadata.ImageStill},
		{ProviderID: "tvdb", URL: "https://tvdb.example/still.jpg", Type: metadata.ImageStill},
	}}
	view, err := newEpisodeImageHandler(svc, &recordingArtworkPublisher{}).GetAdminItemImages(context.Background(), "episode-1")
	if err != nil {
		t.Fatal(err)
	}
	wantSeries := map[string]string{"tmdb": "95396", "archive": "show-42"}
	if !maps.Equal(svc.seriesIDs, wantSeries) || !maps.Equal(svc.episodeIDs, map[string]string{"tmdb": "987"}) {
		t.Fatalf("still lookup used series IDs %v and episode IDs %v, want %v and tmdb 987", svc.seriesIDs, svc.episodeIDs, wantSeries)
	}
	if svc.season != 1 || svc.number != 2 {
		t.Fatalf("stills asked for S%dE%d, want S1E2", svc.season, svc.number)
	}
	if len(view.Images) != 2 || view.Images[0].Type != "still" || view.Images[1].ProviderID != "tvdb" {
		t.Fatalf("images = %+v, want the two provider stills", view.Images)
	}
	if view.Current.StillURL != "artwork/current-still.jpg" || view.Current.PosterURL != "" {
		t.Fatalf("current = %+v, want only the episode's still", view.Current)
	}
}

func TestAdminEpisodeStillUpload(t *testing.T) {
	svc := &episodeImageService{}
	pub := &recordingArtworkPublisher{}
	_, err := newEpisodeImageHandler(svc, pub).UploadAdminItemImage(context.Background(), "episode-1", "still", []byte("jpeg bytes"))
	if err != nil {
		t.Fatal(err)
	}
	up := svc.uploaded
	if up == nil || up.ContentID != "series-1" || up.ImageType != metadata.ImageStill ||
		up.SeasonNumber == nil || *up.SeasonNumber != 1 || up.EpisodeNumber == nil || *up.EpisodeNumber != 2 {
		t.Fatalf("upload request = %+v, want the series' S1E2 still", up)
	}
	sel := pub.selection
	if sel == nil || sel.TargetType != "episode" || sel.TargetContentID != "episode-1" || sel.ImageType != "still" ||
		sel.StoredPath != "artwork/upload-still.jpg" || sel.SourcePath != "upload://sha256:abc" {
		t.Fatalf("published = %+v, want the uploaded still on episode-1", sel)
	}
}

func TestAdminEpisodeUploadRefusesOtherSlots(t *testing.T) {
	_, err := newEpisodeImageHandler(&episodeImageService{}, &recordingArtworkPublisher{}).
		UploadAdminItemImage(context.Background(), "episode-1", "poster", []byte("jpeg bytes"))
	if err == nil {
		t.Fatal("an episode poster upload was accepted; episodes only have stills")
	}
}

type seriesImageService struct {
	ImageService
	ids map[string]string
}

func (s *seriesImageService) ImageProviderIDs(context.Context, *models.MediaItem, *models.Season, *models.Episode) map[string]string {
	return s.ids
}

func (*seriesImageService) FetchItemImagesWithLocal(context.Context, map[string]string, string, string, int, string) ([]metadata.RemoteImage, map[string]string, error) {
	return []metadata.RemoteImage{{Type: metadata.ImagePoster, URL: "file:///show/poster.jpg"}}, nil, nil
}

func (*seriesImageService) LocalImagePreview(context.Context, string, string) (string, error) {
	return "preview", nil
}

func TestAdminImagesReportFailedIDLookupAlongsideLocalChoices(t *testing.T) {
	svc := &seriesImageService{}
	handler := &AdminImageHandler{items: episodeItems{}, imageSvc: svc}
	view, err := handler.GetAdminItemImages(t.Context(), "series-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(view.Images) != 1 || view.Images[0].URL != "preview" || view.ProviderErrors["chain"] == "" {
		t.Fatalf("failed lookup: got images %v and errors %v, want local preview and chain error", view.Images, view.ProviderErrors)
	}

	svc.ids = map[string]string{}
	view, err = handler.GetAdminItemImages(t.Context(), "series-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(view.ProviderErrors) != 0 {
		t.Fatalf("successful lookup without IDs reported errors: %v", view.ProviderErrors)
	}
}
