package metadata

import (
	"context"

	"maps"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/models"
)

func foundResult(rating string) *MetadataResult {
	return &MetadataResult{HasMetadata: true, ContentRating: rating}
}

type recordingVideoRepo struct {
	mu    sync.Mutex
	calls int
}

func (r *recordingVideoRepo) ReplaceByContentID(context.Context, string, []models.ItemVideo) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls++
	return nil
}

func (r *recordingVideoRepo) ReplaceFromProviders(ctx context.Context, contentID string, videos []models.ItemVideo, _, _ []string) error {
	return r.ReplaceByContentID(ctx, contentID, videos)
}

func TestPersistEnrichmentIsNotARefresh(t *testing.T) {
	const contentID = "movie:tmdb:42"
	h := newTestHarness()
	videos := &recordingVideoRepo{}
	h.service.videoRepo = videos
	seedMovieItem(t, h, contentID, "Title", 1999)
	lastRefreshed := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	matchedAt := lastRefreshed.Add(-time.Hour)
	imdb := 7.1
	item := h.itemRepo.items[contentID]
	item.TmdbID = "42"
	item.LastRefreshed = &lastRefreshed
	item.MatchedAt = &matchedAt
	item.RefreshFailures = 2
	episodesCheckedAt := lastRefreshed.Add(time.Hour)
	item.EpisodeMetadataIncomplete = true
	item.EpisodeMetadataLastCheckedAt = &episodesCheckedAt
	item.MetadataS3Path = "metadata/movie-tmdb-42.json"
	item.MetadataEtag = "etag-1"
	item.RatingIMDB = &imdb
	item.Studios = []string{"Stored Studio"}
	item.LockedFields = []int{int(FieldContentRating)}
	// Cached artwork, and a local backdrop still waiting to be cached (no
	// path yet, only its source), which a write without images must keep.
	item.PosterPath = "cache/items/movie-tmdb-42/poster.webp"
	item.PosterSourcePath = "tmdb://poster/abc.jpg"
	item.PosterThumbhash = "posterhash"
	item.BackdropSourcePath = "file:///media/movies/Example/fanart.jpg"
	item.BackdropThumbhash = "backdrophash"
	item.LogoPath = "tmdb://logo/logo.png"
	item.LogoSourcePath = "tmdb://logo/logo.png"
	wantArtwork := []string{item.PosterPath, item.PosterSourcePath, item.PosterThumbhash,
		item.BackdropPath, item.BackdropSourcePath, item.BackdropThumbhash, item.LogoPath, item.LogoSourcePath}

	result := &MetadataResult{
		HasMetadata:   true,
		ContentRating: "R",
		Runtime:       120,
		Ratings:       Ratings{IMDB: 9.9, RTCritic: 91},
		Studios:       []string{"Provider Studio"},
		Videos:        []RemoteVideo{{Provider: "mdblist", ProviderKey: "v", Site: "youtube", SiteKey: "yt"}},
	}
	candidate := enrichmentCandidate{ContentID: contentID, Type: "movie", ProviderIDs: map[string]string{"tmdb": "42"}}
	if err := h.service.persistEnrichment(context.Background(), candidate, "mdblist", result); err != nil {
		t.Fatalf("persistEnrichment() error = %v", err)
	}

	got := h.itemRepo.items[contentID]
	switch {
	case got.Runtime != 120:
		t.Errorf("runtime = %d, want 120 filled", got.Runtime)
	case got.RatingRTCritic == nil || *got.RatingRTCritic != 91:
		t.Errorf("rt critic = %v, want 91 filled", got.RatingRTCritic)
	case got.RatingIMDB == nil || *got.RatingIMDB != 7.1:
		t.Errorf("imdb = %v, want the stored 7.1 kept (fill-empty)", got.RatingIMDB)
	case got.ContentRating != "":
		t.Errorf("content rating = %q, want the lock to keep it empty", got.ContentRating)
	case !slices.Equal(got.Studios, []string{"Stored Studio", "Provider Studio"}):
		t.Errorf("studios = %v, want the provider's added to the stored", got.Studios)
	case got.LastRefreshed == nil || !got.LastRefreshed.Equal(lastRefreshed):
		t.Errorf("last refreshed = %v, want %v kept", got.LastRefreshed, lastRefreshed)
	case got.MatchedAt == nil || !got.MatchedAt.Equal(matchedAt):
		t.Errorf("matched at = %v, want %v kept", got.MatchedAt, matchedAt)
	case got.RefreshFailures != 2:
		t.Errorf("refresh failures = %d, want 2 kept", got.RefreshFailures)
	case got.Status != "matched":
		t.Errorf("status = %q, want matched", got.Status)
	case !got.EpisodeMetadataIncomplete || got.EpisodeMetadataLastCheckedAt == nil || !got.EpisodeMetadataLastCheckedAt.Equal(episodesCheckedAt):
		t.Errorf("episode state = (%v, %v), want (true, %v) kept", got.EpisodeMetadataIncomplete, got.EpisodeMetadataLastCheckedAt, episodesCheckedAt)
	case got.MetadataS3Path != "metadata/movie-tmdb-42.json" || got.MetadataEtag != "etag-1":
		t.Errorf("metadata object = (%q, %q), want the stored one kept", got.MetadataS3Path, got.MetadataEtag)
	}
	if videos.calls != 0 {
		t.Errorf("videos replaced %d times, want never from an enrichment write", videos.calls)
	}
	gotArtwork := []string{got.PosterPath, got.PosterSourcePath, got.PosterThumbhash,
		got.BackdropPath, got.BackdropSourcePath, got.BackdropThumbhash, got.LogoPath, got.LogoSourcePath}
	if !slices.Equal(gotArtwork, wantArtwork) {
		t.Errorf("artwork = %q, want the stored %q untouched", gotArtwork, wantArtwork)
	}
}

func TestPersistEnrichmentDoesNotRecreateADeletedItem(t *testing.T) {
	h := newTestHarness()
	candidate := enrichmentCandidate{ContentID: "movie:tmdb:gone", Type: "movie", ProviderIDs: map[string]string{"tmdb": "1"}}
	if err := h.service.persistEnrichment(context.Background(), candidate, "mdblist", foundResult("PG")); err == nil {
		t.Fatal("persistEnrichment() error = nil, want an error for a missing item")
	}
	if _, ok := h.itemRepo.items[candidate.ContentID]; ok {
		t.Fatal("persistEnrichment() created the missing item")
	}
}

func TestPersistEnrichmentKeepsTheStoredProviderIDs(t *testing.T) {
	const contentID = "movie:tmdb:42"
	h := newTestHarness()
	seedMovieItem(t, h, contentID, "Title", 1999)
	h.itemRepo.items[contentID].TmdbID = "42"
	providerRepo := newFakeProviderIDRepo()
	providerRepo.set(contentID, &models.MediaItemProviderID{
		ContentID: contentID, ItemType: "movie", Provider: "tmdb", ProviderID: "42",
	})
	h.service.providerIDRepo = providerRepo

	// IDs the item lacks, which could belong to other items.
	result := &MetadataResult{
		HasMetadata:   true,
		ContentRating: "PG",
		ProviderIDs:   map[string]string{"imdb": "tt0000999", "tvdb": "999", "mdblist": "m-1"},
	}
	candidate := enrichmentCandidate{ContentID: contentID, Type: "movie", ProviderIDs: map[string]string{"tmdb": "42"}}
	if err := h.service.persistEnrichment(context.Background(), candidate, "mdblist", result); err != nil {
		t.Fatalf("persistEnrichment() error = %v", err)
	}

	if got := providerRepo.lastReplace[contentID]; !maps.Equal(got, map[string]string{"tmdb": "42"}) {
		t.Errorf("persisted provider IDs = %v, want only the stored tmdb", got)
	}
	got := h.itemRepo.items[contentID]
	if got.ImdbID != "" || got.TvdbID != "" {
		t.Errorf("item IDs = (imdb %q, tvdb %q), want none added", got.ImdbID, got.TvdbID)
	}
	if got.ContentRating != "PG" {
		t.Errorf("content rating = %q, want PG filled", got.ContentRating)
	}
}
