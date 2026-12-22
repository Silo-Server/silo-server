package pgstore

import (
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/userstore"
)

// An import skips the watches CheckImportedWatches settles, so a check that
// settles more than the writes would refuse loses a play, and one that settles
// less writes unchanged history on every sync. Each case's answer is compared
// with what the two writes then do.
func TestPostgresCheckImportedWatchesAgreesWithTheWritesDB(t *testing.T) {
	pool := testPool(t)
	ctx := t.Context()
	store := newStore(pool, seedTestUser(t, pool, "check-imported"))
	const profileID = "p1"
	if err := store.CreateProfile(ctx, userstore.Profile{ID: profileID, Name: "Viewer"}); err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 3, 1, 20, 0, 0, 500_000_000, time.UTC)
	progress := func(item string, when time.Time) {
		t.Helper()
		if _, err := store.SetProgressIfNewer(ctx, profileID, item, 0, 7200, true, when); err != nil {
			t.Fatal(err)
		}
	}
	history := func(item string, when time.Time, completed bool) {
		t.Helper()
		if _, err := store.AddHistoryIfMissing(ctx, importedEntry(profileID, item, when, completed)); err != nil {
			t.Fatal(err)
		}
	}
	stored := func(item string, when time.Time) {
		t.Helper()
		progress(item, when)
		history(item, when, true)
	}
	cases := map[string]struct {
		setup func(item string)
		want  userstore.ImportedWatchState
	}{
		"never watched": {func(string) {}, userstore.ImportedWatchState{}},
		"already stored": {func(item string) { stored(item, at) },
			userstore.ImportedWatchState{ProgressSettled: true, HistorySettled: true}},
		"stored earlier in the second": {func(item string) { stored(item, at.Add(-100*time.Millisecond)) },
			userstore.ImportedWatchState{HistorySettled: true}},
		"watched again since": {func(item string) { stored(item, at.Add(-time.Hour)) }, userstore.ImportedWatchState{}},
		"newer progress without the play": {func(item string) { progress(item, at.Add(time.Hour)) },
			userstore.ImportedWatchState{ProgressSettled: true}},
		"only a partial play in the second": {func(item string) { progress(item, at); history(item, at, false) },
			userstore.ImportedWatchState{ProgressSettled: true}},
		"removed afterwards": {func(item string) {
			stored(item, at)
			if err := store.RemoveHistoryItems(ctx, profileID, []string{item}, at.Add(time.Minute)); err != nil {
				t.Fatal(err)
			}
		}, userstore.ImportedWatchState{ProgressSettled: true, HistorySettled: true}},
		"marked unwatched earlier in the second": {func(item string) {
			stored(item, at.Add(-200*time.Millisecond))
			if err := store.ClearWatchedState(ctx, profileID, []string{item}, at.Add(-100*time.Millisecond)); err != nil {
				t.Fatal(err)
			}
		}, userstore.ImportedWatchState{}},
	}
	var watches []userstore.ImportedWatch
	for name, tc := range cases {
		tc.setup(name)
		watches = append(watches, userstore.ImportedWatch{MediaItemID: name, WatchedAt: at})
	}
	states, err := store.CheckImportedWatches(ctx, profileID, watches)
	if err != nil {
		t.Fatal(err)
	}
	if len(states) != len(watches) {
		t.Fatalf("states = %d, want one for each of %d watches", len(states), len(watches))
	}
	for i, watch := range watches {
		name := watch.MediaItemID
		if states[i] != cases[name].want {
			t.Errorf("%s: state = %+v, want %+v", name, states[i], cases[name].want)
		}
		wrote, err := store.SetProgressIfNewer(ctx, profileID, name, 0, 7200, true, at)
		if err != nil {
			t.Fatal(err)
		}
		created, err := store.AddHistoryIfMissing(ctx, importedEntry(profileID, name, at, true))
		if err != nil {
			t.Fatal(err)
		}
		if got := (userstore.ImportedWatchState{ProgressSettled: !wrote, HistorySettled: !created}); got != states[i] {
			t.Errorf("%s: the writes did %+v, the check said %+v", name, got, states[i])
		}
	}
}

func importedEntry(profileID, item string, at time.Time, completed bool) userstore.WatchHistoryEntry {
	return userstore.WatchHistoryEntry{
		ProfileID: profileID, MediaItemID: item, WatchedAt: at.Format(time.RFC3339Nano),
		DurationSeconds: 7200, Completed: completed, Source: userstore.WatchHistorySourceTrakt,
	}
}
