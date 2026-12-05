package metadata

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
)

type targetRefreshProvider struct {
	slug             string
	searchResults    []SearchResult
	seasons          []SeasonResult
	episodesBySeason map[int][]EpisodeResult
	episodesErr      error
	episodeRequests  []int
	lastEpisodesReq  EpisodesRequest
}

func (p *targetRefreshProvider) Slug() string {
	if p.slug != "" {
		return p.slug
	}
	return "target-refresh"
}

func (p *targetRefreshProvider) Name() string { return "target-refresh" }

func (p *targetRefreshProvider) ForTypes() []string { return []string{"series"} }

func (p *targetRefreshProvider) Search(context.Context, SearchQuery) ([]SearchResult, error) {
	return append([]SearchResult(nil), p.searchResults...), nil
}

func (p *targetRefreshProvider) GetSeasons(context.Context, SeasonsRequest) ([]SeasonResult, error) {
	return append([]SeasonResult(nil), p.seasons...), nil
}

func (p *targetRefreshProvider) GetEpisodes(_ context.Context, req EpisodesRequest) ([]EpisodeResult, error) {
	p.episodeRequests = append(p.episodeRequests, req.SeasonNumber)
	p.lastEpisodesReq = req
	if p.episodesErr != nil {
		return nil, p.episodesErr
	}
	return append([]EpisodeResult(nil), p.episodesBySeason[req.SeasonNumber]...), nil
}

func seedTargetRefreshHarness(provider *targetRefreshProvider) (*testHarness, string, string, string) {
	h := newTestHarness()
	h.service.seasonRepo = newFakeSeasonRepo()
	h.service.episodeRepo = newFakeEpisodeRepo()

	expiresAt := time.Now().Add(time.Hour)
	h.service.chainCache = map[string]chainCacheEntry{
		"0:series":  {providers: []Provider{provider}, expiresAt: expiresAt},
		"0:season":  {providers: []Provider{provider}, expiresAt: expiresAt},
		"0:episode": {providers: []Provider{provider}, expiresAt: expiresAt},
	}

	seriesID := "series-target-refresh"
	seasonID := "season-s05"
	episodeID := "episode-s05e03"
	h.itemRepo.items[seriesID] = &models.MediaItem{
		ContentID:               seriesID,
		Type:                    "series",
		Title:                   "Target Refresh Show",
		TmdbID:                  "12345",
		Status:                  "matched",
		DefaultMetadataLanguage: "en",
	}
	_ = h.service.seasonRepo.Upsert(context.Background(), &models.Season{
		ContentID:      seasonID,
		SeriesID:       seriesID,
		SeasonNumber:   5,
		MetadataSource: "provider",
	})
	_ = h.service.episodeRepo.Upsert(context.Background(), &models.Episode{
		ContentID:      episodeID,
		SeriesID:       seriesID,
		SeasonID:       seasonID,
		SeasonNumber:   5,
		EpisodeNumber:  3,
		MetadataSource: "provider",
	})
	_ = h.service.episodeRepo.Upsert(context.Background(), &models.Episode{
		ContentID:      "episode-s05e04",
		SeriesID:       seriesID,
		SeasonID:       seasonID,
		SeasonNumber:   5,
		EpisodeNumber:  4,
		Title:          "Old Episode 4",
		MetadataSource: "provider",
	})

	return h, seriesID, seasonID, episodeID
}

func TestRefreshScheduledTargetEpisodePersistsOnlySelectedEpisode(t *testing.T) {
	provider := &targetRefreshProvider{
		seasons: []SeasonResult{{
			SeasonNumber: 5,
			Title:        "Provider Season 5",
		}},
		episodesBySeason: map[int][]EpisodeResult{
			5: {
				{SeasonNumber: 5, EpisodeNumber: 3, Title: "Provider Episode 3", Overview: "Updated only this one"},
				{SeasonNumber: 5, EpisodeNumber: 4, Title: "Provider Episode 4", Overview: "Should not be persisted"},
			},
		},
	}
	h, seriesID, _, episodeID := seedTargetRefreshHarness(provider)
	if err := h.service.episodeRepo.Upsert(context.Background(), &models.Episode{
		ContentID:      episodeID,
		SeriesID:       seriesID,
		SeasonID:       "season-s05",
		SeasonNumber:   5,
		EpisodeNumber:  3,
		Title:          "Episode 3",
		MetadataSource: "scanner_fallback",
	}); err != nil {
		t.Fatalf("seed placeholder episode: %v", err)
	}

	if err := h.service.RefreshScheduledTarget(context.Background(), RefreshTargetEpisode, episodeID); err != nil {
		t.Fatalf("RefreshScheduledTarget episode: %v", err)
	}

	if !reflect.DeepEqual(provider.episodeRequests, []int{5}) {
		t.Fatalf("episode provider requests = %v, want [5]", provider.episodeRequests)
	}
	updated, err := h.service.episodeRepo.GetBySeriesAndNumber(context.Background(), seriesID, 5, 3)
	if err != nil {
		t.Fatalf("GetBySeriesAndNumber S05E03: %v", err)
	}
	if updated.Title != "Provider Episode 3" || updated.Overview != "Updated only this one" {
		t.Fatalf("S05E03 = (%q, %q), want provider metadata", updated.Title, updated.Overview)
	}
	unchanged, err := h.service.episodeRepo.GetBySeriesAndNumber(context.Background(), seriesID, 5, 4)
	if err != nil {
		t.Fatalf("GetBySeriesAndNumber S05E04: %v", err)
	}
	if unchanged.Title != "Old Episode 4" || unchanged.Overview != "" {
		t.Fatalf("S05E04 changed during episode refresh: (%q, %q)", unchanged.Title, unchanged.Overview)
	}
}

func TestRefreshSeriesChildTarget_SecondaryProviderDoesNotCreateExtraSlots(t *testing.T) {
	tvdb := &targetRefreshProvider{
		slug:    "tvdb",
		seasons: []SeasonResult{{SeasonNumber: 1, Title: "TVDB Season 1"}},
		episodesBySeason: map[int][]EpisodeResult{
			1: {{SeasonNumber: 1, EpisodeNumber: 1, Title: "TVDB Ep 1"}},
		},
	}
	tmdb := &targetRefreshProvider{
		slug: "tmdb",
		seasons: []SeasonResult{
			{SeasonNumber: 1, Overview: "TMDB S1 overview"},
			{SeasonNumber: 2, Title: "TMDB Season 2"},
		},
		episodesBySeason: map[int][]EpisodeResult{
			1: {
				{SeasonNumber: 1, EpisodeNumber: 1, Title: "TMDB Ep 1", Overview: "TMDB E1 overview"},
				{SeasonNumber: 1, EpisodeNumber: 35, Title: "Episode 35"},
			},
			2: {
				{SeasonNumber: 2, EpisodeNumber: 1, Title: "TMDB S2E1"},
			},
		},
	}

	h := newTestHarness()
	h.service.seasonRepo = newFakeSeasonRepo()
	h.service.episodeRepo = newFakeEpisodeRepo()
	expiresAt := time.Now().Add(time.Hour)
	providers := []Provider{tvdb, tmdb}
	h.service.chainCache = map[string]chainCacheEntry{
		"0:series":  {providers: providers, expiresAt: expiresAt},
		"0:season":  {providers: providers, expiresAt: expiresAt},
		"0:episode": {providers: providers, expiresAt: expiresAt},
	}

	seriesID := "series-blue-box-scoped"
	season1ID := "season-blue-box-s01"
	season2ID := "season-blue-box-s02"
	ep35ID := "episode-blue-box-s01e35"
	h.itemRepo.items[seriesID] = &models.MediaItem{
		ContentID:               seriesID,
		Type:                    "series",
		Title:                   "Blue Box",
		TvdbID:                  "442254",
		TmdbID:                  "239526",
		Status:                  "matched",
		DefaultMetadataLanguage: "en",
	}
	_ = h.service.seasonRepo.Upsert(context.Background(), &models.Season{ContentID: season1ID, SeriesID: seriesID, SeasonNumber: 1, MetadataSource: "provider"})
	_ = h.service.seasonRepo.Upsert(context.Background(), &models.Season{ContentID: season2ID, SeriesID: seriesID, SeasonNumber: 2, MetadataSource: "provider"})

	// 1. Season 1 refresh must fill S1E1 from TMDB and never create TMDB's S1E35.
	if err := h.service.RefreshScheduledTarget(context.Background(), RefreshTargetSeason, season1ID); err != nil {
		t.Fatalf("RefreshScheduledTarget season 1: %v", err)
	}
	s1e1, err := h.service.episodeRepo.GetBySeriesAndNumber(context.Background(), seriesID, 1, 1)
	if err != nil {
		t.Fatalf("GetBySeriesAndNumber S01E01: %v", err)
	}
	if s1e1.Title != "TVDB Ep 1" || s1e1.Overview != "TMDB E1 overview" {
		t.Fatalf("S01E01 = (%q, %q), want TVDB title + TMDB overview fill", s1e1.Title, s1e1.Overview)
	}
	if _, err := h.service.episodeRepo.GetBySeriesAndNumber(context.Background(), seriesID, 1, 35); !errors.Is(err, catalog.ErrEpisodeNotFound) {
		t.Fatalf("GetBySeriesAndNumber S01E35 err = %v, want ErrEpisodeNotFound", err)
	}

	// 2. Single-episode refresh for a pre-existing S1E35 must not pull TMDB's S1E35.
	_ = h.service.episodeRepo.Upsert(context.Background(), &models.Episode{
		ContentID: ep35ID, SeriesID: seriesID, SeasonID: season1ID,
		SeasonNumber: 1, EpisodeNumber: 35, Title: "Existing S1E35", MetadataSource: "provider",
	})
	if err := h.service.RefreshScheduledTarget(context.Background(), RefreshTargetEpisode, ep35ID); !errors.Is(err, ErrMetadataNotFound) {
		t.Fatalf("RefreshScheduledTarget S01E35 err = %v, want ErrMetadataNotFound", err)
	}
	kept, err := h.service.episodeRepo.GetBySeriesAndNumber(context.Background(), seriesID, 1, 35)
	if err != nil || kept.Title != "Existing S1E35" {
		t.Fatalf("S01E35 after rejected refresh = %+v (err=%v), want Existing S1E35 untouched", kept, err)
	}

	// 3. Season 2 refresh when TVDB only lists Season 1 must not fall through to TMDB's Season 2.
	if err := h.service.RefreshScheduledTarget(context.Background(), RefreshTargetSeason, season2ID); !errors.Is(err, ErrMetadataNotFound) {
		t.Fatalf("RefreshScheduledTarget season 2 err = %v, want ErrMetadataNotFound", err)
	}
	if _, err := h.service.episodeRepo.GetBySeriesAndNumber(context.Background(), seriesID, 2, 1); !errors.Is(err, catalog.ErrEpisodeNotFound) {
		t.Fatalf("GetBySeriesAndNumber S02E01 err = %v, want ErrEpisodeNotFound", err)
	}
}

// A scoped refresh of a library whose Seasons chain lacks the preferred
// provider still numbers episodes by the preferred provider, as a full
// refresh does, so the season provider's extra episodes aren't created.
func TestRefreshSeriesChildTarget_SeasonChainWithoutPreferredProvider(t *testing.T) {
	tvdb := &targetRefreshProvider{
		slug:             "tvdb",
		episodesBySeason: map[int][]EpisodeResult{1: {{SeasonNumber: 1, EpisodeNumber: 1, Title: "TVDB Ep 1"}}},
	}
	tmdb := &targetRefreshProvider{
		slug:    "tmdb",
		seasons: []SeasonResult{{SeasonNumber: 1, Title: "TMDB Season 1"}},
		episodesBySeason: map[int][]EpisodeResult{1: {
			{SeasonNumber: 1, EpisodeNumber: 1, Title: "TMDB Ep 1"},
			{SeasonNumber: 1, EpisodeNumber: 35, Title: "Episode 35"},
		}},
	}
	h := newTestHarness()
	h.service.seasonRepo = newFakeSeasonRepo()
	h.service.episodeRepo = newFakeEpisodeRepo()
	expiresAt := time.Now().Add(time.Hour)
	h.service.chainCache = map[string]chainCacheEntry{
		"0:series":  {providers: []Provider{tvdb, tmdb}, expiresAt: expiresAt},
		"0:season":  {providers: []Provider{tmdb}, expiresAt: expiresAt},
		"0:episode": {providers: []Provider{tvdb, tmdb}, expiresAt: expiresAt},
	}
	seriesID, seasonID := "series-season-chain", "season-season-chain-s01"
	h.itemRepo.items[seriesID] = &models.MediaItem{
		ContentID: seriesID, Type: "series", Title: "Season chain", TvdbID: "1", TmdbID: "2",
		Status: "matched", DefaultMetadataLanguage: "en",
	}
	_ = h.service.seasonRepo.Upsert(context.Background(), &models.Season{ContentID: seasonID, SeriesID: seriesID, SeasonNumber: 1, MetadataSource: "provider"})

	if err := h.service.RefreshScheduledTarget(context.Background(), RefreshTargetSeason, seasonID); err != nil {
		t.Fatalf("RefreshScheduledTarget season 1: %v", err)
	}
	if ep, err := h.service.episodeRepo.GetBySeriesAndNumber(context.Background(), seriesID, 1, 1); err != nil || ep.Title != "TVDB Ep 1" {
		t.Fatalf("S01E01 = %+v (err=%v), want TVDB's", ep, err)
	}
	if _, err := h.service.episodeRepo.GetBySeriesAndNumber(context.Background(), seriesID, 1, 35); !errors.Is(err, catalog.ErrEpisodeNotFound) {
		t.Fatalf("S01E35 err = %v, want ErrEpisodeNotFound", err)
	}
}
