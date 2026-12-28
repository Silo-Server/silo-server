package handlers

import (
	"context"
	"slices"
	"testing"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/recommendations"
	"github.com/Silo-Server/silo-server/internal/sections"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

type watchTonightReader struct {
	recommendationsReader
	items []recommendations.ScoredItem
}

func (r watchTonightReader) GetWatchTonight(context.Context, int, string, int, catalog.AccessFilter) (recommendations.WatchTonightResult, error) {
	return recommendations.WatchTonightResult{Items: r.items}, nil
}

type watchTonightStore struct {
	userstore.UserStore
	progress []userstore.WatchProgress
}

func (s watchTonightStore) ListProgress(_ context.Context, _, _ string, limit, offset int) ([]userstore.WatchProgress, error) {
	start := min(offset, len(s.progress))
	return s.progress[start:min(start+limit, len(s.progress))], nil
}

func (watchTonightStore) ItemUserFlags(context.Context, string, []string, []string, []string) (map[string]userstore.ItemUserFlags, bool, error) {
	return nil, true, nil
}

type watchTonightNextUp struct{ items []*models.MediaItem }

func (f watchTonightNextUp) FetchNextUpItems(context.Context, int, string, *int, []int, catalog.AccessFilter, int) ([]*models.MediaItem, map[string]sections.SectionItemMeta, error) {
	meta := make(map[string]sections.SectionItemMeta, len(f.items))
	for _, item := range f.items {
		meta[item.ContentID] = sections.SectionItemMeta{}
	}
	return f.items, meta, nil
}

func (watchTonightNextUp) FilterDroppedProgress(_ context.Context, _ int, _ string, entries []userstore.WatchProgress) ([]userstore.WatchProgress, error) {
	return entries, nil
}

// A started or next-up title that is also recommended ranks above those that
// are not, and never above a more urgent group.
func TestWatchTonightRanksRecommendedStartedTitlesFirst(t *testing.T) {
	movie := func(id string) *models.MediaItem { return &models.MediaItem{ContentID: id, Type: "movie", Title: id} }
	h := NewRecommendationsHandler(nil,
		watchTonightReader{items: []recommendations.ScoredItem{
			{MediaItemID: "recommended", Score: 1}, {MediaItemID: "next-recommended", Score: 0.95}, {MediaItemID: "started-recommended", Score: 0.9},
		}},
		testUserStoreProvider{store: watchTonightStore{progress: []userstore.WatchProgress{
			{MediaItemID: "started", UpdatedAt: "2026-12-02T00:00:00Z"},
			{MediaItemID: "started-recommended", UpdatedAt: "2026-12-01T00:00:00Z"},
		}}}, nil, nil, true)
	h.WatchTonightFetcher = watchTonightNextUp{items: []*models.MediaItem{movie("next"), movie("next-recommended")}}
	h.Fetcher = stubDiscoverFetcher{items: []*models.MediaItem{
		movie("recommended"), movie("next-recommended"), movie("started-recommended"), movie("started"), movie("next"),
	}}

	view, err := h.WatchTonight(t.Context(), 7, "profile-1", catalog.AccessFilter{}, 5)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, item := range view.Items {
		got = append(got, item.ContentID)
	}
	want := []string{"started-recommended", "started", "next-recommended", "next", "recommended"}
	if !slices.Equal(got, want) {
		t.Fatalf("Watch Tonight = %v, want %v", got, want)
	}
}
