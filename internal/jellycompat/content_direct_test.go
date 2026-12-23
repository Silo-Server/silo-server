package jellycompat

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// stubBrowseSource is a deterministic browseSource for testing
// directContentService without a Postgres pool.
type stubBrowseSource struct {
	items            []*models.MediaItem
	total            int
	calls            []stubBrowseCall
	crossLibraryCall []stubCrossLibraryCall
}

type stubBrowseCall struct {
	filters      catalog.BrowseFilters
	includeTotal bool
}

type stubCrossLibraryCall struct {
	base       catalog.BrowseFilters
	libraryIDs []int
}

func (s *stubBrowseSource) BrowsePage(_ context.Context, filters catalog.BrowseFilters, includeTotal bool) (*catalog.BrowseResult, error) {
	s.calls = append(s.calls, stubBrowseCall{filters: filters, includeTotal: includeTotal})

	start := min(max(filters.Offset, 0), len(s.items))
	end := min(start+max(filters.Limit, 0), len(s.items))
	total := 0
	if includeTotal {
		total = s.total
	}
	return &catalog.BrowseResult{
		Items:   append([]*models.MediaItem(nil), s.items[start:end]...),
		Total:   total,
		HasMore: end < len(s.items),
	}, nil
}

func (s *stubBrowseSource) BrowseRecentlyAddedAcrossLibraries(_ context.Context, base catalog.BrowseFilters, libraryIDs []int) (*catalog.BrowseResult, error) {
	s.crossLibraryCall = append(s.crossLibraryCall, stubCrossLibraryCall{base: base, libraryIDs: libraryIDs})
	end := min(max(base.Limit, 0), len(s.items))
	return &catalog.BrowseResult{
		Items:   append([]*models.MediaItem(nil), s.items[:end]...),
		Total:   s.total,
		HasMore: end < len(s.items),
	}, nil
}

func (s *stubBrowseSource) ListGenres(_ context.Context, _ catalog.BrowseFilters) ([]string, error) {
	return nil, nil
}

type recordingCatalogSearchProvider struct {
	requests []catalog.CatalogSearchRequest
	result   *catalog.CatalogSearchResult
}

func (p *recordingCatalogSearchProvider) Search(_ context.Context, req catalog.CatalogSearchRequest) (*catalog.CatalogSearchResult, error) {
	p.requests = append(p.requests, req)
	if p.result != nil {
		return p.result, nil
	}
	return &catalog.CatalogSearchResult{}, nil
}

func TestSearchItemsUsesCatalogSearchProviderWithCompatScope(t *testing.T) {
	libraryID := 7
	provider := &recordingCatalogSearchProvider{
		result: &catalog.CatalogSearchResult{
			Items: []*models.MediaItem{{
				ContentID: "movie-1",
				Type:      "movie",
				Title:     "Dune",
			}},
			Total:   12,
			HasMore: true,
		},
	}
	svc := &directContentService{
		searchProvider: provider,
		accessFilter: func(context.Context, int, string) catalog.AccessFilter {
			return catalog.AccessFilter{
				AllowedLibraryIDs:  []int{1, 2},
				ExcludedMediaTypes: []string{"ebook"},
				MaturityLimits:     access.MaturityLimits{MaxContentRating: "PG-13"},
			}
		},
	}

	result, err := svc.SearchItems(context.Background(), &Session{
		StreamAppUserID: 22,
		ProfileID:       "profile-1",
	}, SearchItemsOptions{
		Query:     "dune",
		Limit:     5,
		Offset:    10,
		LibraryID: &libraryID,
		SkipTotal: true,
	})
	if err != nil {
		t.Fatalf("SearchItems error: %v", err)
	}
	if len(provider.requests) != 1 {
		t.Fatalf("provider requests = %d, want 1", len(provider.requests))
	}
	req := provider.requests[0]
	if req.Query != "dune" || req.Limit != 5 || req.Offset != 10 || !req.SkipTotal {
		t.Fatalf("provider request shape = %#v", req)
	}
	if want := []string{"movie", "series", "episode"}; !slices.Equal(req.ItemTypes, want) {
		t.Fatalf("ItemTypes = %#v, want %#v", req.ItemTypes, want)
	}
	if req.Access.PresentationLibraryID == nil || *req.Access.PresentationLibraryID != libraryID {
		t.Fatalf("PresentationLibraryID = %#v, want %d", req.Access.PresentationLibraryID, libraryID)
	}
	for _, mediaType := range []string{"ebook", "audiobook", "podcast"} {
		if !slices.Contains(req.Access.ExcludedMediaTypes, mediaType) {
			t.Fatalf("ExcludedMediaTypes = %#v, missing %q", req.Access.ExcludedMediaTypes, mediaType)
		}
	}
	if result.Total != 12 || !result.HasMore || len(result.Items) != 1 || result.Items[0].Title != "Dune" {
		t.Fatalf("result = %#v", result)
	}
}

// rollupPageStore answers the series rollup query from counts, or fails it
// with err. It has no progress, and every item is a favorite. It is also its own store provider.
type rollupPageStore struct {
	userstore.UserStore
	userstore.SeriesEpisodeRollupStore
	counts map[string]userstore.SeriesWatchCounts
	err    error
}

func (s *rollupPageStore) ForUser(context.Context, int) (userstore.UserStore, error) { return s, nil }
func (s *rollupPageStore) Close() error                                              { return nil }

func (s *rollupPageStore) SeriesEpisodeWatchCounts(_ context.Context, _ string, ids []string) (map[string]userstore.SeriesWatchCounts, error) {
	counts := make(map[string]userstore.SeriesWatchCounts, len(ids))
	for _, id := range ids {
		counts[id] = s.counts[id]
	}
	return counts, s.err
}

func (s *rollupPageStore) ListFavoritesByMediaItems(_ context.Context, _ string, ids []string) (map[string]bool, error) {
	favorites := make(map[string]bool, len(ids))
	for _, id := range ids {
		favorites[id] = true
	}
	return favorites, nil
}

func (s *rollupPageStore) ListProgressByMediaItems(context.Context, string, []string) (map[string]userstore.WatchProgress, error) {
	return nil, nil
}

func (s *rollupPageStore) ListCompletedHistoryItems(context.Context, userstore.CompletedHistoryItemQuery) ([]userstore.CompletedHistoryItem, error) {
	return nil, nil
}

// oneEpisodeSeries is an episode source in which every series has one episode.
type oneEpisodeSeries struct{ episodeListSource }

func (oneEpisodeSeries) ListBySeriesIDs(_ context.Context, ids []string) (map[string][]*models.Episode, error) {
	out := make(map[string][]*models.Episode, len(ids))
	for _, id := range ids {
		out[id] = []*models.Episode{{ContentID: id + "-ep"}}
	}
	return out, nil
}

// TestEnrichSeriesUserDataRollsUpEveryPageSeriesInSQL: a browse without Limit
// reads 1,000-row pages (#5312), so the SQL rollup covers every series on a
// page. Only the per-episode fallback, which loads each series' episodes, stops
// at 250 series.
func TestEnrichSeriesUserDataRollsUpEveryPageSeriesInSQL(t *testing.T) {
	const seriesCount = 300
	items := make([]upstreamListItem, 0, seriesCount)
	counts := make(map[string]userstore.SeriesWatchCounts, seriesCount)
	for i := range seriesCount {
		id := fmt.Sprintf("series-%03d", i)
		items = append(items, upstreamListItem{ContentID: id, Type: "series", Title: id})
		counts[id] = userstore.SeriesWatchCounts{TotalEpisodes: 2, WatchedCount: 2}
	}
	for _, tc := range []struct {
		name string
		err  error
		want int
	}{
		{name: "sql rollup", want: seriesCount},
		{name: "per-episode fallback", err: errors.New("rollup unavailable"), want: 250},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := &directContentService{
				episodeRepo:   oneEpisodeSeries{},
				storeProvider: &rollupPageStore{counts: counts, err: tc.err},
			}
			page := slices.Clone(items)
			svc.EnrichSeriesUserData(t.Context(), &Session{StreamAppUserID: 1, ProfileID: "profile-1"}, page)

			got := 0
			for _, item := range page {
				if item.UserData != nil {
					got++
				}
			}
			if got != tc.want {
				t.Fatalf("series with watch state = %d of %d, want %d", got, seriesCount, tc.want)
			}
		})
	}
}
