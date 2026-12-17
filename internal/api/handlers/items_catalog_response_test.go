package handlers

import (
	"context"
	"reflect"
	"testing"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/imagesize"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/overlays"
)

type countingItemListImageResolver struct {
	singleCalls int
	batchCalls  int
	batchPaths  []string
}

func (r *countingItemListImageResolver) ResolveImageURL(_ context.Context, path string, variant string) string {
	r.singleCalls++
	return "single:" + variant + ":" + path
}

func (r *countingItemListImageResolver) ResolveImageURLs(_ context.Context, paths []string, variant string) map[string]string {
	resolved := r.ResolveImageURLsWithExpiry(context.Background(), paths, variant)
	out := make(map[string]string, len(resolved))
	for path, value := range resolved {
		out[path] = value.URL
	}
	return out
}

func (r *countingItemListImageResolver) ResolveImageURLWithExpiry(_ context.Context, path string, variant string) catalog.ResolvedImageURL {
	r.singleCalls++
	return catalog.ResolvedImageURL{URL: "single:" + variant + ":" + path}
}

func (r *countingItemListImageResolver) ResolveImageURLsWithExpiry(_ context.Context, paths []string, variant string) map[string]catalog.ResolvedImageURL {
	r.batchCalls++
	r.batchPaths = append(r.batchPaths, paths...)
	out := make(map[string]catalog.ResolvedImageURL, len(paths))
	for _, path := range paths {
		out[path] = catalog.ResolvedImageURL{URL: "batch:" + variant + ":" + path}
	}
	return out
}

// Listing logos resolve in one batch, deduplicated, at the featured hint, and
// a card with no logo gets none.
func TestSignListingLogosBatchesAtItemDetailHint(t *testing.T) {
	resolver := &countingItemListImageResolver{}
	detailSvc := &catalog.DetailService{}
	detailSvc.SetImageResolver(resolver)

	urls := signListingLogos(context.Background(), detailSvc, map[string]string{
		"movie-1": "tmdb/movies/1/logo/original.png",
		"movie-2": "tmdb/movies/1/logo/original.png",
		"movie-3": "",
		"movie-4": "-",
	}, imagesize.Unset)

	if resolver.batchCalls != 1 || resolver.singleCalls != 0 {
		t.Fatalf("resolver calls: batch = %d, single = %d, want 1 and 0", resolver.batchCalls, resolver.singleCalls)
	}
	if got := len(resolver.batchPaths); got != 1 {
		t.Fatalf("batch path count = %d, want the shared logo once", got)
	}
	const want = "batch:featured:tmdb/movies/1/logo/w500.png"
	for _, id := range []string{"movie-1", "movie-2"} {
		if got := urls[id]; got != want {
			t.Errorf("%s logo URL = %q, want %q", id, got, want)
		}
	}
	if len(urls) != 2 {
		t.Errorf("urls = %v, want only the cards with a logo", urls)
	}
}

func TestSetListingLogosFillsCollectionCards(t *testing.T) {
	detailSvc := &catalog.DetailService{}
	detailSvc.SetImageResolver(&countingItemListImageResolver{})
	handler := &LibraryCollectionHandler{detailSvc: detailSvc}

	cards := []itemListResponse{{ContentID: "movie-1"}, {ContentID: "movie-2"}}
	items := []*models.MediaItem{
		{ContentID: "movie-2"},
		{ContentID: "movie-1", LogoPath: "tmdb/movies/1/logo/original.png"},
	}
	handler.setListingLogos(context.Background(), cards, items, catalog.AccessFilter{})

	if got := cards[0].LogoURL; got != "batch:featured:tmdb/movies/1/logo/w500.png" {
		t.Errorf("movie-1 logo URL = %q", got)
	}
	if got := cards[1].LogoURL; got != "" {
		t.Errorf("movie-2 logo URL = %q, want none", got)
	}
}

type overlayFastPathFileRepo struct {
	fullContentCalls    int
	overlayContentCalls int
	overlayEpisodeCalls int
}

func (r *overlayFastPathFileRepo) GetByContentID(context.Context, string) ([]*models.MediaFile, error) {
	return nil, nil
}

func (r *overlayFastPathFileRepo) GetByEpisodeID(context.Context, string) ([]*models.MediaFile, error) {
	return nil, nil
}

func (r *overlayFastPathFileRepo) ListByContentIDs(context.Context, []string) (map[string][]*models.MediaFile, error) {
	r.fullContentCalls++
	return nil, nil
}

func (r *overlayFastPathFileRepo) ListOverlayFilesByContentIDs(context.Context, []string) (map[string][]*models.MediaFile, error) {
	r.overlayContentCalls++
	return map[string][]*models.MediaFile{
		"movie-1": {
			{
				ContentID:      "movie-1",
				Resolution:     "4k",
				CodecVideo:     "hevc",
				CodecAudio:     "eac3",
				AudioChannels:  6,
				HDR:            true,
				Container:      "mkv",
				MediaFolderID:  1,
				AudioTracks:    []models.AudioTrack{{Codec: "eac3", Channels: 6, Default: true}},
				SubtitleTracks: []models.SubtitleTrack{{Language: "en"}},
			},
		},
	}, nil
}

func (r *overlayFastPathFileRepo) ListOverlayFilesByEpisodeIDs(context.Context, []string) (map[string][]*models.MediaFile, error) {
	r.overlayEpisodeCalls++
	return map[string][]*models.MediaFile{
		"episode-1": {
			{
				EpisodeID:     "episode-1",
				Resolution:    "1080p",
				CodecVideo:    "h264",
				Container:     "mp4",
				MediaFolderID: 1,
			},
		},
	}, nil
}

func TestListOverlaySummariesUsesOverlayFileProjection(t *testing.T) {
	repo := &overlayFastPathFileRepo{}
	handler := &ItemsHandler{fileRepo: repo}

	summaries := handler.listOverlaySummaries(context.Background(), []*models.MediaItem{
		{ContentID: "movie-1", Type: "movie"},
		{ContentID: "episode-1", Type: "episode"},
	}, catalog.AccessFilter{})

	if repo.fullContentCalls != 0 {
		t.Fatalf("full content file calls = %d, want 0", repo.fullContentCalls)
	}
	if repo.overlayContentCalls != 1 {
		t.Fatalf("overlay content calls = %d, want 1", repo.overlayContentCalls)
	}
	if repo.overlayEpisodeCalls != 1 {
		t.Fatalf("overlay episode calls = %d, want 1", repo.overlayEpisodeCalls)
	}
	if got := summaries["movie-1"].Resolution; got != "2160p" {
		t.Fatalf("movie overlay resolution = %q, want 2160p", got)
	}
	if got := summaries["movie-1"].VideoCodec; got != "H.265" {
		t.Fatalf("movie overlay video codec = %q, want H.265", got)
	}
	if got := summaries["episode-1"].VideoCodec; got != "H.264" {
		t.Fatalf("episode overlay video codec = %q, want H.264", got)
	}
}

// fullFileOnlyRepo lists full files in file ID order, as the scanner's
// repository does, and has no light overlay projection.
type fullFileOnlyRepo struct {
	byContent map[string][]*models.MediaFile
	byEpisode map[string][]*models.MediaFile
}

func (r *fullFileOnlyRepo) GetByContentID(context.Context, string) ([]*models.MediaFile, error) {
	return nil, nil
}

func (r *fullFileOnlyRepo) GetByEpisodeID(context.Context, string) ([]*models.MediaFile, error) {
	return nil, nil
}

func (r *fullFileOnlyRepo) ListByContentIDs(context.Context, []string) (map[string][]*models.MediaFile, error) {
	return r.byContent, nil
}

func (r *fullFileOnlyRepo) ListByEpisodeIDs(context.Context, []string) (map[string][]*models.MediaFile, error) {
	return r.byEpisode, nil
}

// Badges built from full files break rank ties as the overlay query does:
// a series uses the lowest episode ID, an episode served by its own file
// and a multi-episode file takes the one whose episode sorts first, and a
// file with no episode comes after the episodes, whatever the file IDs.
func TestListOverlaySummariesFullFileFallbackKeepsTieOrder(t *testing.T) {
	unlinked := &models.MediaFile{ID: 1, ContentID: "series-1", Resolution: "1080p", CodecAudio: "opus"}
	direct := &models.MediaFile{ID: 2, ContentID: "series-1", EpisodeID: "episode-b", Resolution: "1080p", CodecAudio: "aac"}
	span := &models.MediaFile{ID: 3, ContentID: "series-1", EpisodeID: "episode-a", Resolution: "1080p", CodecAudio: "eac3",
		MultiEpisodeStart: 1, MultiEpisodeEnd: 2}
	// The episode link can survive a missing series link. SQL sorts NULL content IDs last.
	episodeOnly := &models.MediaFile{ID: 4, EpisodeID: "episode-b", Resolution: "1080p", CodecAudio: "flac"}
	repo := &fullFileOnlyRepo{
		byContent: map[string][]*models.MediaFile{"series-1": {unlinked, direct, span}},
		byEpisode: map[string][]*models.MediaFile{"episode-a": {span}, "episode-b": {direct, span, episodeOnly}},
	}
	handler := &ItemsHandler{fileRepo: repo}

	summaries := handler.listOverlaySummaries(context.Background(), []*models.MediaItem{
		{ContentID: "series-1", Type: "series"},
		{ContentID: "episode-b", Type: "episode"},
	}, catalog.AccessFilter{})

	want := overlays.BuildSummary([]*models.MediaFile{span})
	for _, loser := range []*models.MediaFile{unlinked, direct, episodeOnly} {
		if reflect.DeepEqual(overlays.BuildSummary([]*models.MediaFile{loser}), want) {
			t.Fatalf("file %d badges like the winner; the fixture cannot tell them apart", loser.ID)
		}
	}
	for _, id := range []string{"series-1", "episode-b"} {
		if got := summaries[id]; !reflect.DeepEqual(got, want) {
			t.Fatalf("%s overlay summary = %+v, want the multi-episode file's %+v", id, got, want)
		}
	}
	episodes := handler.buildEpisodeResponses(t.Context(), ItemViewer{}, []*models.Episode{
		{ContentID: "episode-a", SeriesID: "series-1", SeasonNumber: 1, EpisodeNumber: 1},
		{ContentID: "episode-b", SeriesID: "series-1", SeasonNumber: 1, EpisodeNumber: 2},
	})
	if len(episodes) != 2 {
		t.Fatalf("got %d season rows, want both episodes", len(episodes))
	}
	if !reflect.DeepEqual(episodes[1].OverlaySummary, want) {
		t.Fatalf("season row badges = %+v, want catalog badges %+v", episodes[1].OverlaySummary, want)
	}
	if got := repo.byEpisode["episode-b"]; got[0] != direct || got[1] != span {
		t.Fatalf("full-file list reordered to %v, want file ID order kept for its other readers", got)
	}
}
