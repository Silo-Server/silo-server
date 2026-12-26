package catalog

import (
	"context"
	"testing"

	"github.com/Silo-Server/silo-server/internal/userstore"
)

// visFakeItems maps content IDs to item types.
type visFakeItems map[string]string

func (f visFakeItems) ListSeriesIDs(_ context.Context, ids []string) ([]string, error) {
	var out []string
	for _, id := range ids {
		if f[id] == "series" {
			out = append(out, id)
		}
	}
	return out, nil
}

type visFakeEpisodes map[string][]string

func (f visFakeEpisodes) ListIDsBySeriesIDs(_ context.Context, seriesIDs []string) (map[string][]string, error) {
	out := make(map[string][]string, len(seriesIDs))
	for _, id := range seriesIDs {
		if eps, ok := f[id]; ok {
			out[id] = eps
		}
	}
	return out, nil
}

func (f visFakeEpisodes) LastIDsBySeriesIDs(_ context.Context, seriesIDs []string) (map[string][]string, error) {
	out := make(map[string][]string, len(seriesIDs))
	for _, id := range seriesIDs {
		if eps := f[id]; len(eps) > 0 {
			out[id] = eps[len(eps)-1:]
		}
	}
	return out, nil
}

type visFakeStore struct {
	removeWatched bool
	progress      map[string]userstore.WatchProgress
}

func (f *visFakeStore) RemoveWatchedFromWatchlist(context.Context, string) (bool, error) {
	return f.removeWatched, nil
}

func (f *visFakeStore) ListProgressByMediaItems(_ context.Context, _ string, ids []string) (map[string]userstore.WatchProgress, error) {
	out := make(map[string]userstore.WatchProgress, len(ids))
	for _, id := range ids {
		if p, ok := f.progress[id]; ok {
			out[id] = p
		}
	}
	return out, nil
}

func visCompleted() userstore.WatchProgress { return userstore.WatchProgress{Completed: true} }

func TestHiddenSeriesIDsHidesFullyWatchedSeries(t *testing.T) {
	v := NewWatchlistVisibility(
		visFakeItems{
			"series-full":    "series",
			"series-partial": "series",
			"series-skipped": "series",
			"movie-1":        "movie",
		},
		visFakeEpisodes{
			"series-full":    {"f1", "f2"},
			"series-partial": {"p1", "p2"},
			"series-skipped": {"s1", "s2"},
		},
	)
	store := &visFakeStore{
		removeWatched: true,
		progress: map[string]userstore.WatchProgress{
			"f1": visCompleted(), "f2": visCompleted(),
			"p1": visCompleted(), // p2 unwatched
			"s2": visCompleted(), // s1 skipped
		},
	}

	hidden, err := v.HiddenSeriesIDs(context.Background(), store, "profile-1",
		[]string{"series-full", "series-partial", "series-skipped", "movie-1"})
	if err != nil {
		t.Fatalf("HiddenSeriesIDs: %v", err)
	}
	if _, ok := hidden["series-full"]; !ok {
		t.Fatal("fully-watched series must be hidden")
	}
	if _, ok := hidden["series-partial"]; ok {
		t.Fatal("partially-watched series must stay visible")
	}
	if _, ok := hidden["series-skipped"]; ok {
		t.Fatal("a series with a skipped earlier episode must stay visible")
	}
	if _, ok := hidden["movie-1"]; ok {
		t.Fatal("movies must never be hidden")
	}
}
