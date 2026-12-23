package catalog

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"testing"
	"time"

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

func (f visFakeEpisodes) LastIDsBySeriesIDs(_ context.Context, seriesIDs []string) (map[string]string, error) {
	out := make(map[string]string, len(seriesIDs))
	for _, id := range seriesIDs {
		if eps := f[id]; len(eps) > 0 {
			out[id] = eps[len(eps)-1]
		}
	}
	return out, nil
}

// visCountingEpisodes records the series whose every episode was read.
type visCountingEpisodes struct {
	visFakeEpisodes
	fullyRead []string
}

func (c *visCountingEpisodes) ListIDsBySeriesIDs(ctx context.Context, seriesIDs []string) (map[string][]string, error) {
	c.fullyRead = append(c.fullyRead, seriesIDs...)
	return c.visFakeEpisodes.ListIDsBySeriesIDs(ctx, seriesIDs)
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
			"movie-1":        "movie",
		},
		visFakeEpisodes{
			"series-full":    {"f1", "f2"},
			"series-partial": {"p1", "p2"},
		},
	)
	store := &visFakeStore{
		removeWatched: true,
		progress: map[string]userstore.WatchProgress{
			"f1": visCompleted(), "f2": visCompleted(),
			"p1": visCompleted(), // p2 unwatched
		},
	}

	hidden, err := v.HiddenSeriesIDs(context.Background(), store, "profile-1",
		[]string{"series-full", "series-partial", "movie-1"})
	if err != nil {
		t.Fatalf("HiddenSeriesIDs: %v", err)
	}
	if _, ok := hidden["series-full"]; !ok {
		t.Fatal("fully-watched series must be hidden")
	}
	if _, ok := hidden["series-partial"]; ok {
		t.Fatal("partially-watched series must stay visible")
	}
	if _, ok := hidden["movie-1"]; ok {
		t.Fatal("movies must never be hidden")
	}
}

func TestHiddenSeriesIDsResurfacesOnNewEpisode(t *testing.T) {
	// The same series with one extra (unwatched) episode is no longer hidden —
	// the "new episode brings the series back" behavior.
	items := visFakeItems{"series-1": "series"}
	store := &visFakeStore{
		removeWatched: true,
		progress:      map[string]userstore.WatchProgress{"e1": visCompleted(), "e2": visCompleted()},
	}

	before := NewWatchlistVisibility(items, visFakeEpisodes{
		"series-1": {"e1", "e2"},
	})
	hidden, err := before.HiddenSeriesIDs(context.Background(), store, "p", []string{"series-1"})
	if err != nil || len(hidden) != 1 {
		t.Fatalf("expected series hidden before new episode: hidden=%v err=%v", hidden, err)
	}

	after := NewWatchlistVisibility(items, visFakeEpisodes{
		"series-1": {"e1", "e2", "e3-new"},
	})
	hidden, err = after.HiddenSeriesIDs(context.Background(), store, "p", []string{"series-1"})
	if err != nil || len(hidden) != 0 {
		t.Fatalf("series with a new unwatched episode must be visible: hidden=%v err=%v", hidden, err)
	}
}

func TestHiddenSeriesIDsRespectsPreferenceOff(t *testing.T) {
	v := NewWatchlistVisibility(
		visFakeItems{"series-1": "series"},
		visFakeEpisodes{"series-1": {"e1"}},
	)
	store := &visFakeStore{
		removeWatched: false,
		progress:      map[string]userstore.WatchProgress{"e1": visCompleted()},
	}
	hidden, err := v.HiddenSeriesIDs(context.Background(), store, "p", []string{"series-1"})
	if err != nil || len(hidden) != 0 {
		t.Fatalf("preference off must hide nothing: hidden=%v err=%v", hidden, err)
	}
}

func TestHiddenSeriesIDsKeepsSeriesWithoutEpisodes(t *testing.T) {
	v := NewWatchlistVisibility(
		visFakeItems{"series-1": "series"},
		visFakeEpisodes{},
	)
	store := &visFakeStore{removeWatched: true}
	hidden, err := v.HiddenSeriesIDs(context.Background(), store, "p", []string{"series-1"})
	if err != nil || len(hidden) != 0 {
		t.Fatalf("a series with no available episodes must stay visible: hidden=%v err=%v", hidden, err)
	}
}

// A watchlist holds thousands of episodes across its series. Only a series
// whose last episode is completed can be hidden, so only that one may cost a
// read of all its episodes; and an unwatched earlier episode still keeps it.
func TestHiddenSeriesIDsReadsAllEpisodesOnlyWhenTheLastIsWatched(t *testing.T) {
	episodes := &visCountingEpisodes{visFakeEpisodes: visFakeEpisodes{
		"unstarted": {"u1", "u2"},
		"midway":    {"m1", "m2"},
		"skipped":   {"s1", "s2"},
		"finished":  {"f1", "f2"},
	}}
	store := &visFakeStore{removeWatched: true, progress: map[string]userstore.WatchProgress{
		"m1": visCompleted(),
		"s2": visCompleted(),
		"f1": visCompleted(), "f2": visCompleted(),
	}}
	ids := []string{"unstarted", "midway", "skipped", "finished"}
	items := visFakeItems{}
	for _, id := range ids {
		items[id] = "series"
	}
	hidden, err := NewWatchlistVisibility(items, episodes).HiddenSeriesIDs(t.Context(), store, "p", ids)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := hidden["finished"]; !ok || len(hidden) != 1 {
		t.Fatalf("hidden = %v, want only finished", hidden)
	}
	if want := []string{"skipped", "finished"}; !slices.Equal(episodes.fullyRead, want) {
		t.Fatalf("read every episode of %v, want %v", episodes.fullyRead, want)
	}
}

// The last episode is the last one a library holds, not a later file-less row.
func TestLastIDsBySeriesIDsSkipsUnavailableEpisodesDB(t *testing.T) {
	pool := newBatchEquivTestPool(t)
	ctx := t.Context()
	p := fmt.Sprintf("last-ep-%d-", time.Now().UnixNano())
	var folder int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name) VALUES ('series', $1) RETURNING id`, p).Scan(&folder); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx := context.Background()
		_, _ = pool.Exec(ctx, `DELETE FROM media_items WHERE content_id LIKE $1 || '%'`, p)
		_, _ = pool.Exec(ctx, `DELETE FROM media_folders WHERE id = $1`, folder)
	})
	batchEquivExec(t, pool, `INSERT INTO media_items (content_id, type, title) VALUES ($1, 'series', 'Held'), ($2, 'series', 'Empty')`, p+"held", p+"empty")
	batchEquivExec(t, pool, `INSERT INTO episodes (content_id, series_id, season_number, episode_number, title) VALUES
		($1 || '1x9', $1 || 'held', 1, 9, ''), ($1 || '2x1', $1 || 'held', 2, 1, ''), ($1 || '2x2', $1 || 'held', 2, 2, ''),
		($1 || 'e1', $1 || 'empty', 1, 1, '')`, p)
	batchEquivExec(t, pool, `INSERT INTO episode_libraries (episode_id, media_folder_id) VALUES ($1 || '1x9', $2), ($1 || '2x1', $2)`, p, folder)
	got, err := NewEpisodeRepository(pool).LastIDsBySeriesIDs(ctx, []string{p + "held", p + "empty"})
	if err != nil {
		t.Fatal(err)
	}
	if want := map[string]string{p + "held": p + "2x1"}; !maps.Equal(got, want) {
		t.Fatalf("last episodes = %v, want %v", got, want)
	}
}
