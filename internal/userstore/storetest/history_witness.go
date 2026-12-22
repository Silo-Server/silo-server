package storetest

import (
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/userstore"
)

// RunHistoryWitness verifies grouping before pagination for both stores.
func RunHistoryWitness(t *testing.T, newStore func(*testing.T) userstore.UserStore) {
	const (
		movieID      = "movie"
		episodeTwoID = "ep2"
		missingID    = "missing"
		seriesID     = "series"
	)
	ctx := t.Context()
	store := newStore(t)
	for _, id := range []string{"p1", "p2"} {
		if err := store.CreateProfile(ctx, userstore.Profile{ID: id, Name: id}); err != nil {
			t.Fatal(err)
		}
	}
	entries := []userstore.WatchHistoryEntry{
		{ID: "movie-new", ProfileID: "p1", MediaItemID: movieID, WatchedAt: "2026-01-05T00:00:00Z"},
		{ID: "series-z", ProfileID: "p1", MediaItemID: episodeTwoID, WatchedAt: "2026-01-04T00:00:00Z"},
		{ID: "series-a", ProfileID: "p1", MediaItemID: "ep1", WatchedAt: "2026-01-04T00:00:00Z"},
		{ID: "movie-old", ProfileID: "p1", MediaItemID: movieID, WatchedAt: "2026-01-03T00:00:00Z"},
		{ID: "series-old", ProfileID: "p1", MediaItemID: episodeTwoID, WatchedAt: "2026-01-02T00:00:00Z"},
		{ID: "other-profile", ProfileID: "p2", MediaItemID: movieID, WatchedAt: "2026-01-06T00:00:00Z"},
	}
	for _, e := range entries {
		if err := store.AddHistory(ctx, e); err != nil {
			t.Fatal(err)
		}
	}
	groups := map[string][]string{movieID: {movieID}, seriesID: {seriesID, "ep1", episodeTwoID}, missingID: {missingID}}
	got, err := store.LatestHistoryIDs(ctx, "p1", groups)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{movieID: "movie-new", seriesID: "series-z"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("witnesses = %v, want %v", got, want)
	}
	// Older repeats straddle the cursor; their global witnesses stay before it.
	page, err := store.ListHistoryPage(ctx, "p1", &userstore.HistoryKey{WatchedAt: entries[1].WatchedAt, ID: entries[1].ID}, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(page) != 3 {
		t.Fatalf("later window = %v", page)
	}
	for _, e := range page {
		if e.ID == got[movieID] || e.ID == got[seriesID] {
			t.Fatalf("older repeat became witness: %v", e)
		}
	}
	// Hidden watches must not suppress a visible sibling episode.
	if err := store.RemoveHistoryItems(ctx, "p1", []string{episodeTwoID}, time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}
	got, err = store.LatestHistoryIDs(ctx, "p1", groups)
	if err != nil {
		t.Fatal(err)
	}
	if got[seriesID] != "series-a" {
		t.Fatalf("hidden witness survived: %v", got)
	}
}

// RunHistoryWitnessPrefersCompleted records a partial and a completed play
// in one second, for a movie and across two episodes of a series, with the
// partial row's ID sorting last. The completed play must be the witness both
// within one item and across a group's members.
func RunHistoryWitnessPrefersCompleted(t *testing.T, newStore func(*testing.T) userstore.UserStore) {
	ctx := t.Context()
	store := newStore(t)
	if err := store.CreateProfile(ctx, userstore.Profile{ID: "p1", Name: "p1"}); err != nil {
		t.Fatal(err)
	}
	const (
		film, show, showE1, showE2 = "film", "show", "show-e1", "show-e2"
		second                     = "2026-01-05T00:00:00Z"
	)
	for _, e := range []userstore.WatchHistoryEntry{
		{ID: "film-completed", MediaItemID: film, Completed: true},
		{ID: "film-partial", MediaItemID: film},
		{ID: "show-completed", MediaItemID: showE1, Completed: true},
		{ID: "show-partial", MediaItemID: showE2},
	} {
		e.ProfileID, e.WatchedAt = "p1", second
		if err := store.AddHistory(ctx, e); err != nil {
			t.Fatal(err)
		}
	}
	got, err := store.LatestHistoryIDs(ctx, "p1", map[string][]string{film: {film}, show: {show, showE1, showE2}})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{film: "film-completed", show: "show-completed"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("witnesses = %v, want %v", got, want)
	}
}

// RunCompletedHistoryPage walks ListCompletedHistory by key in pages that
// split a watched_at tie and two sub-second neighbors. Every completed play
// comes back exactly once; a whole-second key would repeat or skip one.
func RunCompletedHistoryPage(t *testing.T, newStore func(*testing.T) userstore.UserStore) {
	ctx := t.Context()
	store := newStore(t)
	if err := store.CreateProfile(ctx, userstore.Profile{ID: "p1", Name: "p1"}); err != nil {
		t.Fatal(err)
	}
	add := func(id string, at time.Time, completed bool) {
		t.Helper()
		entry := userstore.WatchHistoryEntry{ID: id, ProfileID: "p1", MediaItemID: "m-" + id, WatchedAt: at.Format(time.RFC3339Nano), Completed: completed}
		if err := store.AddHistory(ctx, entry); err != nil {
			t.Fatalf("AddHistory(%s): %v", id, err)
		}
	}
	base := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	want := []string{"tie-a", "tie-b", "tie-c", "quarter", "three-quarters", "next-second"}
	for i, at := range []time.Time{base, base, base, base.Add(250 * time.Millisecond), base.Add(750 * time.Millisecond), base.Add(time.Second)} {
		add(want[i], at, true)
	}
	add("unfinished", base, false)

	query := userstore.CompletedHistoryQuery{ProfileID: "p1", Limit: 2}
	var got []string
	for pages := 0; ; pages++ {
		if pages > len(want) {
			t.Fatalf("walk did not end; read %v", got)
		}
		rows, err := store.ListCompletedHistory(ctx, query)
		if err != nil {
			t.Fatalf("ListCompletedHistory(after %+v): %v", query.After, err)
		}
		for _, row := range rows {
			got = append(got, row.ID)
		}
		if len(rows) < query.Limit {
			break
		}
		query.After = rows[len(rows)-1].CompletedHistoryKey()
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("walk read %v, want each of %v once", got, want)
	}
}
