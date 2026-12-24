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

	if err := h.service.RefreshScheduledTargetForLibrary(context.Background(), RefreshTargetEpisode, episodeID, 0, ""); err != nil {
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

// A refresh of one episode adds the season's episodes with no row yet, such as
// the next one to air. Reset to Provider changes only its target, and a target
// no provider lists is still not found. When the new episodes can't be stored
// the refresh fails and the series owes one that adds them, also after the
// scheduled batch's debt sweep, but the target is updated.
func TestEpisodeRefreshStoresNewSeasonEpisodes(t *testing.T) {
	target := EpisodeResult{SeasonNumber: 5, EpisodeNumber: 3, Title: "Provider Episode 3"}
	upcoming := EpisodeResult{SeasonNumber: 5, EpisodeNumber: 5, Title: "Next week", AirDate: "2099-01-05",
		ProviderIDs: map[string]string{"tmdb": "505"}}
	season := []SeasonResult{{SeasonNumber: 5, Title: "Provider Season 5"}}
	insertErr := errors.New("connection reset")
	for _, tt := range []struct {
		name      string
		seasons   []SeasonResult
		episodes  []EpisodeResult
		reset     bool
		insertErr error
		wantErr   error
		wantNew   bool
	}{
		{name: "refresh", seasons: season, episodes: []EpisodeResult{target, upcoming}, wantNew: true},
		{name: "reset", seasons: season, episodes: []EpisodeResult{target, upcoming}, reset: true},
		{name: "target not listed", episodes: []EpisodeResult{upcoming}, wantErr: ErrMetadataNotFound},
		{name: "insert fails", seasons: season, episodes: []EpisodeResult{target, upcoming}, insertErr: insertErr, wantErr: insertErr},
	} {
		t.Run(tt.name, func(t *testing.T) {
			provider := &targetRefreshProvider{seasons: tt.seasons, episodesBySeason: map[int][]EpisodeResult{5: tt.episodes}}
			h, seriesID, _, episodeID := seedTargetRefreshHarness(provider)
			h.service.episodeRepo.(*fakeEpisodeRepo).insertMissingErr = tt.insertErr
			debts := newFakeRefreshDebtRepo()
			h.service.refreshDebtRepo = debts
			batchCtx, flush := h.service.BeginScheduledRefreshBatch(t.Context())
			refresh := func(ctx context.Context) error {
				return h.service.RefreshScheduledTargetForLibrary(ctx, RefreshTargetEpisode, episodeID, 0, "")
			}
			if tt.reset {
				refresh = func(ctx context.Context) error {
					return h.service.ResetTargetForLibrary(ctx, RefreshTargetEpisode, episodeID, 0)
				}
			}
			if err := refresh(batchCtx); !errors.Is(err, tt.wantErr) {
				t.Fatalf("refresh error = %v, want %v", err, tt.wantErr)
			}
			flush(t.Context())
			if tt.insertErr != nil {
				if own, err := h.service.episodeRepo.GetByID(t.Context(), episodeID); err != nil || own.Title != target.Title {
					t.Fatalf("target = %+v, %v; want it updated", own, err)
				}
				if _, err := debts.GetTarget(t.Context(), RefreshTargetItem, seriesID); err != nil {
					t.Fatalf("series refresh debt: %v, want the retry that adds S05E05", err)
				}
			}
			added, err := h.service.episodeRepo.GetBySeriesAndNumber(t.Context(), seriesID, 5, 5)
			if !tt.wantNew {
				if !errors.Is(err, catalog.ErrEpisodeNotFound) {
					t.Fatalf("S05E05 = %+v, %v; want it not stored", added, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("S05E05 was not stored: %v", err)
			}
			if added.Title != "Next week" || added.AirDate == nil {
				t.Fatalf("S05E05 = (%q, %v), want the provider's title and air date", added.Title, added.AirDate)
			}
			// Once its file arrives it gets its own refresh, which looks for
			// the episodes after it.
			added.StillPath = "https://image.invalid/still.jpg"
			if !EpisodeHasActionableMetadataDebt(added, *added.AirDate) {
				t.Fatal("S05E05 owes no refresh of its own")
			}
			if err := h.service.RefreshScheduledTargetForLibrary(t.Context(), RefreshTargetEpisode, added.ContentID, 0, ""); err != nil {
				t.Fatal(err)
			}
			if own, err := h.service.episodeRepo.GetByID(t.Context(), added.ContentID); err != nil || own.MetadataSource != "provider" {
				t.Fatalf("S05E05 after its own refresh = %+v, %v; want source provider", own, err)
			}
		})
	}
}

// Two refreshes of one season can both find an episode missing. The one that
// comes second leaves the stored row alone.
func TestSiblingWriteSkipsRowsStoredMeanwhile(t *testing.T) {
	ahead := &models.Episode{MetadataSource: episodeSourceSeasonList}
	own := &models.Episode{MetadataSource: "provider"}
	for _, tt := range []struct {
		name     string
		write    siblingWrite
		existing *models.Episode
		want     bool
	}{
		{"add missing", siblingAdd, nil, false},
		{"add stored", siblingAdd, ahead, true},
		{"translate added", siblingTranslate, ahead, false},
		{"translate refreshed", siblingTranslate, own, true},
		{"translate missing", siblingTranslate, nil, true},
		{"target", siblingNone, own, false},
	} {
		if got := tt.write.skips(tt.existing); got != tt.want {
			t.Errorf("%s: skips = %v, want %v", tt.name, got, tt.want)
		}
	}
}
