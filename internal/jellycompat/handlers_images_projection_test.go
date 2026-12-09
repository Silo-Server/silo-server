package jellycompat

import (
	"context"
	"net/http"
	"testing"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
)

type narrowArtworkItemRepo struct {
	items        map[string]*models.MediaItem
	fullCalls    int
	artworkCalls int
}

func (r *narrowArtworkItemRepo) GetByID(_ context.Context, _ string) (*models.MediaItem, error) {
	r.fullCalls++
	return nil, catalog.ErrItemNotFound
}

func (r *narrowArtworkItemRepo) GetArtworkByID(_ context.Context, contentID string) (*models.MediaItem, error) {
	r.artworkCalls++
	item, ok := r.items[contentID]
	if !ok {
		return nil, catalog.ErrItemNotFound
	}
	return item, nil
}

func (r *narrowArtworkItemRepo) EnsureAccessible(_ context.Context, _ string, _ catalog.AccessFilter) error {
	return nil
}

type narrowArtworkEpisodeRepo struct {
	episodes     map[string]*models.Episode
	fullCalls    int
	artworkCalls int
}

func (r *narrowArtworkEpisodeRepo) GetByID(_ context.Context, _ string) (*models.Episode, error) {
	r.fullCalls++
	return nil, catalog.ErrEpisodeNotFound
}

func (r *narrowArtworkEpisodeRepo) GetArtworkByID(_ context.Context, contentID string) (*models.Episode, error) {
	r.artworkCalls++
	ep, ok := r.episodes[contentID]
	if !ok {
		return nil, catalog.ErrEpisodeNotFound
	}
	return ep, nil
}

type narrowArtworkSeasonRepo struct {
	seasons      map[string]*models.Season
	fullCalls    int
	artworkCalls int
}

func (r *narrowArtworkSeasonRepo) GetByID(_ context.Context, _ string) (*models.Season, error) {
	r.fullCalls++
	return nil, catalog.ErrSeasonNotFound
}

func (r *narrowArtworkSeasonRepo) GetArtworkByID(_ context.Context, contentID string) (*models.Season, error) {
	r.artworkCalls++
	season, ok := r.seasons[contentID]
	if !ok {
		return nil, catalog.ErrSeasonNotFound
	}
	return season, nil
}

type narrowArtworkExtraRepo struct {
	extras       map[string]*models.MediaExtra
	fullCalls    int
	artworkCalls int
}

func (r *narrowArtworkExtraRepo) GetByID(_ context.Context, _ string) (*models.MediaExtra, error) {
	r.fullCalls++
	return nil, catalog.ErrExtraNotFound
}

func (r *narrowArtworkExtraRepo) GetArtworkByID(_ context.Context, contentID string) (*models.MediaExtra, error) {
	r.artworkCalls++
	extra, ok := r.extras[contentID]
	if !ok {
		return nil, catalog.ErrExtraNotFound
	}
	return extra, nil
}

func TestImagesHandlerUsesNarrowArtworkProjection(t *testing.T) {
	itemRepo := &narrowArtworkItemRepo{
		items: map[string]*models.MediaItem{
			"movie-1": {
				ContentID:  "movie-1",
				Type:       "movie",
				PosterPath: "tmdb/movie/1/poster/original.r1.webp",
			},
			"series-1": {
				ContentID:    "series-1",
				Type:         "series",
				BackdropPath: "tmdb/series/1/backdrop/original.r1.webp",
				LogoPath:     "tmdb/series/1/logo/original.r1.webp",
			},
			"book-1": {
				ContentID:  "book-1",
				Type:       "audiobook",
				PosterPath: "tmdb/book/1/poster/original.r1.webp",
			},
		},
	}
	episodeRepo := &narrowArtworkEpisodeRepo{
		episodes: map[string]*models.Episode{
			"ep-1": {
				ContentID: "ep-1",
				SeriesID:  "series-1",
				StillPath: "tmdb/ep/1/still/original.r1.webp",
			},
		},
	}
	seasonRepo := &narrowArtworkSeasonRepo{
		seasons: map[string]*models.Season{
			"season-1": {
				ContentID:  "season-1",
				SeriesID:   "series-1",
				PosterPath: "tmdb/season/1/poster/original.r1.webp",
			},
		},
	}
	extraRepo := &narrowArtworkExtraRepo{
		extras: map[string]*models.MediaExtra{
			"extra-1": {
				ContentID: "extra-1",
				ParentID:  "series-1",
				StillPath: "tmdb/extra/1/still/original.r1.webp",
			},
		},
	}

	detailSvc := &catalog.DetailService{}
	detailSvc.SetImageResolver(&countingImageResolver{})
	h := &ImagesHandler{
		codec:       NewResourceIDCodec(),
		imageTags:   newImageTagSigner("projection-secret"),
		detailSvc:   detailSvc,
		itemRepo:    itemRepo,
		episodeRepo: episodeRepo,
		seasonRepo:  seasonRepo,
		extraRepo:   extraRepo,
	}

	for _, tc := range []struct {
		name      string
		kind      EncodedIDType
		id        string
		imageType string
		wantCode  int
	}{
		{"movie primary", EncodedIDItem, "movie-1", compatImagePrimary, http.StatusFound},
		{"episode primary", EncodedIDItem, "ep-1", compatImagePrimary, http.StatusFound},
		{"episode parent logo", EncodedIDItem, "ep-1", compatImageLogo, http.StatusFound},
		{"season primary", EncodedIDSeason, "season-1", compatImagePrimary, http.StatusFound},
		{"extra primary", EncodedIDItem, "extra-1", compatImagePrimary, http.StatusFound},
		{"excluded audiobook anonymous", EncodedIDItem, "book-1", compatImagePrimary, http.StatusNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			routeID := h.codec.EncodeStringID(tc.kind, tc.id)
			rec := serveAccessRequest(h, http.MethodGet, routeID, tc.imageType, "", nil, "")
			if rec.Code != tc.wantCode {
				t.Fatalf("status = %d, want %d", rec.Code, tc.wantCode)
			}
		})
	}

	if itemRepo.fullCalls != 0 || episodeRepo.fullCalls != 0 || seasonRepo.fullCalls != 0 || extraRepo.fullCalls != 0 {
		t.Fatalf("ImagesHandler invoked full GetByID: item=%d ep=%d season=%d extra=%d",
			itemRepo.fullCalls, episodeRepo.fullCalls, seasonRepo.fullCalls, extraRepo.fullCalls)
	}
	if itemRepo.artworkCalls == 0 || episodeRepo.artworkCalls == 0 || seasonRepo.artworkCalls == 0 || extraRepo.artworkCalls == 0 {
		t.Fatalf("expected narrow GetArtworkByID calls for all kinds: item=%d ep=%d season=%d extra=%d",
			itemRepo.artworkCalls, episodeRepo.artworkCalls, seasonRepo.artworkCalls, extraRepo.artworkCalls)
	}
}

func TestCompatDetailBatchOptionsSkipUnrequestedLoads(t *testing.T) {
	// Typical Jellyfin NextUp / Items with MediaSources,People (no Chapters/Trickplay).
	got := compatDetailBatchOptions(detailBatchOptions{
		Fields: parseRequestedFields("MediaSources,People"),
	})
	if got.SkipCredits || !got.SkipFolderPaths || !got.SkipSubtitleDefaults ||
		!got.SkipPlaybackPreviews || !got.SkipChapters || !got.SkipMarkers || !got.SkipRatingSources ||
		got.SkipAudioPreferences {
		t.Fatalf("MediaSources,People options = %+v", got)
	}

	// List request with ProviderIds,Overview only (no MediaSources/MediaStreams/Chapters/Trickplay/People).
	gotLight := compatDetailBatchOptions(detailBatchOptions{
		Fields: parseRequestedFields("ProviderIds,Overview"),
	})
	if !gotLight.SkipCredits || !gotLight.SkipPlaybackPreviews || !gotLight.SkipChapters ||
		!gotLight.SkipMarkers || !gotLight.SkipRatingSources || !gotLight.SkipAudioPreferences {
		t.Fatalf("ProviderIds,Overview options = %+v", gotLight)
	}

	// Explicit Chapters + Trickplay keeps both while still omitting Markers and RatingSources.
	gotFullFields := compatDetailBatchOptions(detailBatchOptions{
		Fields:           parseRequestedFields("MediaSources,Chapters,Trickplay"),
		SubtitleDefaults: true,
	})
	if gotFullFields.SkipChapters || gotFullFields.SkipPlaybackPreviews || gotFullFields.SkipSubtitleDefaults ||
		gotFullFields.SkipAudioPreferences || !gotFullFields.SkipMarkers || !gotFullFields.SkipRatingSources {
		t.Fatalf("MediaSources,Chapters,Trickplay options = %+v", gotFullFields)
	}

	// Nil Fields (all fields) keeps Credits, Chapters, Trickplay, AudioPreferences;
	// still skips Markers, RatingSources, FolderPaths.
	gotAll := compatDetailBatchOptions(detailBatchOptions{Fields: nil})
	if gotAll.SkipCredits || gotAll.SkipChapters || gotAll.SkipPlaybackPreviews || gotAll.SkipAudioPreferences ||
		!gotAll.SkipMarkers || !gotAll.SkipRatingSources || !gotAll.SkipFolderPaths {
		t.Fatalf("nil Fields options = %+v", gotAll)
	}
}
