// Package storetest provides a shared conformance test suite for UserStore
// implementations. Both SQLite and Postgres backends run these same tests.
package storetest

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/userstore"
)

// RunMarkWatchedBatch checks series and season mark-watched behavior on each backend.
func RunMarkWatchedBatch(t *testing.T, newStore func(t *testing.T) userstore.UserStore) {
	t.Run("MarkWatchedBatch", func(t *testing.T) {
		testMarkWatchedBatch(t, newStore)
	})
}

// testMarkWatchedBatch pins the batch mark-watched path used by the series and
// season mark-watched handlers. It must be equivalent to a MarkWatched +
// AddVisibleHistory loop: per-target durations land on progress rows, exactly
// one history row appears per target, the hidden-history watermark still
// pushes a mark after a removal back into visibility, and a zero duration
// leaves a known duration alone (jellycompat's mark-played supplies none).
func testMarkWatchedBatch(t *testing.T, newStore func(t *testing.T) userstore.UserStore) {
	const secondEpisodeID = "ep-2"
	ctx := context.Background()
	store := newStore(t)
	if err := store.CreateProfile(ctx, userstore.Profile{ID: "p1", Name: "Test"}); err != nil {
		t.Fatalf("CreateProfile: %v", err)
	}

	watchedAt := time.Date(2026, 5, 2, 9, 0, 0, 0, time.UTC)
	targets := []userstore.MarkWatchedTarget{
		{MediaItemID: "ep-1", DurationSeconds: 1200},
		{MediaItemID: secondEpisodeID, DurationSeconds: 1500},
	}
	entries := []userstore.WatchHistoryEntry{
		{
			ProfileID:       "p1",
			MediaItemID:     "ep-1",
			WatchedAt:       watchedAt.Format(time.RFC3339),
			DurationSeconds: 1200,
			Completed:       true,
			Source:          userstore.WatchHistorySourceManual,
		},
		{
			ProfileID:       "p1",
			MediaItemID:     secondEpisodeID,
			WatchedAt:       watchedAt.Format(time.RFC3339),
			DurationSeconds: 1500,
			Completed:       true,
			Source:          userstore.WatchHistorySourceManual,
		},
	}

	written, err := userstore.MarkWatchedBatch(ctx, store, "p1", targets, entries)
	if err != nil {
		t.Fatalf("MarkWatchedBatch: %v", err)
	}
	if len(written) != 2 {
		t.Fatalf("MarkWatchedBatch returned %d entries, want 2", len(written))
	}
	for _, entry := range written {
		if entry.ID == "" {
			t.Fatalf("returned entry %s has no ID; callers relay these to watch providers", entry.MediaItemID)
		}
		if entry.WatchedAt == "" {
			t.Fatalf("returned entry %s has no WatchedAt", entry.MediaItemID)
		}
	}

	for _, want := range targets {
		progress, err := store.GetProgress(ctx, "p1", want.MediaItemID)
		if err != nil {
			t.Fatalf("GetProgress(%s): %v", want.MediaItemID, err)
		}
		if progress == nil || !progress.Completed {
			t.Fatalf("GetProgress(%s) = %+v, want completed", want.MediaItemID, progress)
		}
		if progress.DurationSeconds != want.DurationSeconds {
			t.Fatalf("GetProgress(%s) duration = %v, want %v — per-target durations must survive the batch",
				want.MediaItemID, progress.DurationSeconds, want.DurationSeconds)
		}
		if progress.PositionSeconds != 0 {
			t.Fatalf("GetProgress(%s) position = %v, want 0", want.MediaItemID, progress.PositionSeconds)
		}
	}

	history, err := store.ListHistory(ctx, "p1", 50, 0)
	if err != nil {
		t.Fatalf("ListHistory: %v", err)
	}
	counts := map[string]int{}
	for _, entry := range history {
		counts[entry.MediaItemID]++
	}
	if counts["ep-1"] != 1 || counts[secondEpisodeID] != 1 {
		t.Fatalf("history counts = %v, want exactly one row per target", counts)
	}

	// A retry reaches the store directly: it must not produce a second play
	// or return another entry for outbound provider synchronization.
	replay, err := userstore.MarkWatchedBatch(ctx, store, "p1", targets, entries)
	if err != nil || len(replay) != 0 {
		t.Fatalf("completed retry: %+v %v", replay, err)
	}
	history, err = store.ListHistory(ctx, "p1", 50, 0)
	if err != nil || len(history) != 2 {
		t.Fatalf("history after retry: %+v %v", history, err)
	}

	// A rewatch in progress (completed, with a resume position) is left alone
	// unless the target asks to record it: then the mark records another play
	// and clears the position, and a repeat with no new position in between
	// records nothing.
	if err := store.SetProgress(ctx, "p1", "ep-1", 300, 1200, userstore.ProgressThresholds{}); err != nil {
		t.Fatalf("SetProgress(ep-1 rewatch): %v", err)
	}
	if progress, err := store.GetProgress(ctx, "p1", "ep-1"); err != nil || progress == nil || !progress.Completed || progress.PositionSeconds != 300 {
		t.Fatalf("rewatch progress = %+v, %v; want completed with a resume position", progress, err)
	}
	rewatchEntry := entries[0]
	rewatchEntry.ID = ""
	rewatchEntry.WatchedAt = watchedAt.Add(2 * time.Hour).Format(time.RFC3339)
	rewatchTarget := targets[0]
	for attempt, want := range []struct {
		recordRewatch bool
		entries       int
	}{{false, 0}, {true, 1}, {true, 0}} {
		rewatchTarget.RecordRewatch = want.recordRewatch
		rewatched, err := userstore.MarkWatchedBatch(ctx, store, "p1", []userstore.MarkWatchedTarget{rewatchTarget}, []userstore.WatchHistoryEntry{rewatchEntry})
		if err != nil || len(rewatched) != want.entries {
			t.Fatalf("rewatch mark %d (record %v): %+v %v; want %d entries", attempt, want.recordRewatch, rewatched, err, want.entries)
		}
	}
	if progress, err := store.GetProgress(ctx, "p1", "ep-1"); err != nil || progress == nil || !progress.Completed || progress.PositionSeconds != 0 {
		t.Fatalf("rewatch mark progress = %+v, %v; want completed with no resume position", progress, err)
	}
	history, err = store.ListHistory(ctx, "p1", 50, 0)
	if err != nil || len(history) != 3 {
		t.Fatalf("history after rewatch mark: %+v %v; want one more play", history, err)
	}

	// Start incomplete so the zero-duration mark must update the row.
	if err := store.SetProgressAt(ctx, "p1", "known-duration", 120, 1200, false, watchedAt); err != nil {
		t.Fatal(err)
	}
	marked, err := userstore.MarkWatchedBatch(ctx, store, "p1",
		[]userstore.MarkWatchedTarget{{MediaItemID: "known-duration"}},
		[]userstore.WatchHistoryEntry{{
			ProfileID: "p1", MediaItemID: "known-duration",
			WatchedAt: watchedAt.Add(time.Hour).Format(time.RFC3339),
			Completed: true, Source: userstore.WatchHistorySourceJellycompat,
		}},
	)
	if err != nil || len(marked) != 1 {
		t.Fatalf("zero-duration mark: %+v %v", marked, err)
	}
	progress, err := store.GetProgress(ctx, "p1", "known-duration")
	if err != nil || progress == nil || !progress.Completed || progress.PositionSeconds != 0 || progress.DurationSeconds != 1200 {
		t.Fatalf("zero-duration mark must complete and preserve duration: %+v %v", progress, err)
	}

	// Marking watched after a history removal must land after the hidden
	// watermark, otherwise the new mark is invisible.
	removedAt := time.Date(2026, 5, 3, 9, 0, 0, 0, time.UTC)
	if err := store.RemoveHistoryItems(ctx, "p1", []string{secondEpisodeID}, removedAt); err != nil {
		t.Fatalf("RemoveHistoryItems(ep-2): %v", err)
	}
	remarked, err := userstore.MarkWatchedBatch(ctx, store, "p1",
		[]userstore.MarkWatchedTarget{{MediaItemID: secondEpisodeID, DurationSeconds: 1500}},
		[]userstore.WatchHistoryEntry{{
			ProfileID:       "p1",
			MediaItemID:     secondEpisodeID,
			WatchedAt:       watchedAt.Format(time.RFC3339), // older than the removal
			DurationSeconds: 1500,
			Completed:       true,
			Source:          userstore.WatchHistorySourceManual,
		}},
	)
	if err != nil {
		t.Fatalf("MarkWatchedBatch(after removal): %v", err)
	}
	if len(remarked) != 1 {
		t.Fatalf("re-mark returned %d entries, want 1", len(remarked))
	}
	if remarked[0].WatchedAt <= removedAt.Format(time.RFC3339) {
		t.Fatalf("re-marked WatchedAt = %q, want later than the %q removal watermark",
			remarked[0].WatchedAt, removedAt.Format(time.RFC3339))
	}
	completed, err := store.ListCompletedHistoryItems(ctx, userstore.CompletedHistoryItemQuery{
		ProfileID:    "p1",
		MediaItemIDs: []string{secondEpisodeID},
	})
	if err != nil {
		t.Fatalf("ListCompletedHistoryItems(ep-2): %v", err)
	}
	if len(completed) != 1 {
		t.Fatalf("ep-2 completed history = %v, want the re-mark to be visible", completed)
	}

	// Blank IDs are compacted out rather than reaching SQL.
	if _, err := userstore.MarkWatchedBatch(ctx, store, "p1",
		[]userstore.MarkWatchedTarget{{MediaItemID: "  "}, {MediaItemID: ""}},
		nil,
	); err != nil {
		t.Fatalf("MarkWatchedBatch(blank IDs): %v", err)
	}
	if blank, err := store.GetProgress(ctx, "p1", ""); err != nil {
		t.Fatalf("GetProgress(blank): %v", err)
	} else if blank != nil {
		t.Fatalf("GetProgress(blank) = %+v, want nil", blank)
	}
}

// RunProgressPage checks the keyset walk behind the progress listing.
func RunProgressPage(t *testing.T, newStore func(t *testing.T) userstore.UserStore) {
	t.Run("KeysetPage", func(t *testing.T) {
		testProgressPage(t, newStore)
	})
}

func testProgressPage(t *testing.T, newStore func(t *testing.T) userstore.UserStore) {
	ctx := context.Background()
	store := newStore(t)
	if err := store.CreateProfile(ctx, userstore.Profile{ID: "p1", Name: "Test"}); err != nil {
		t.Fatalf("CreateProfile: %v", err)
	}
	base := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	// m-b and m-d share a timestamp; m-done is completed with position 0 and
	// must not appear in the in_progress listing.
	writes := []struct {
		id        string
		position  float64
		completed bool
		at        time.Time
	}{
		{"m-a", 10, false, base.Add(3 * time.Minute)},
		{"m-b", 10, false, base.Add(2 * time.Minute)},
		{"m-d", 10, false, base.Add(2 * time.Minute)},
		{"m-c", 10, false, base.Add(time.Minute)},
		{"m-done", 0, true, base.Add(4 * time.Minute)},
		{"m-e", 10, false, base},
	}
	for _, w := range writes {
		if err := store.SetProgressAt(ctx, "p1", w.id, w.position, 1000, w.completed, w.at); err != nil {
			t.Fatalf("write %s: %v", w.id, err)
		}
	}

	var got []string
	var after *userstore.ProgressKey
	for pages := 0; ; pages++ {
		if pages > 10 {
			t.Fatal("paging did not terminate")
		}
		rows, err := store.ListProgressPage(ctx, "p1", "in_progress", after, 2)
		if err != nil {
			t.Fatalf("ListProgressPage: %v", err)
		}
		for _, r := range rows {
			got = append(got, r.MediaItemID)
		}
		if len(rows) < 2 {
			break
		}
		last := rows[len(rows)-1]
		after = &userstore.ProgressKey{UpdatedAt: last.UpdatedAt, MediaItemID: last.MediaItemID}
	}
	want := []string{"m-a", "m-d", "m-b", "m-c", "m-e"}
	if len(got) != len(want) {
		t.Fatalf("paged ids = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("paged ids = %v, want %v", got, want)
		}
	}

	// The full listing includes the completed row, newest first.
	all, err := store.ListProgressPage(ctx, "p1", "", nil, 10)
	if err != nil {
		t.Fatalf("ListProgressPage(all): %v", err)
	}
	if len(all) != 6 || all[0].MediaItemID != "m-done" {
		t.Fatalf("all = %d rows, first %q", len(all), all[0].MediaItemID)
	}
	// A key resumes strictly after itself even when it is the newest row.
	rest, err := store.ListProgressPage(ctx, "p1", "", &userstore.ProgressKey{UpdatedAt: all[0].UpdatedAt, MediaItemID: all[0].MediaItemID}, 10)
	if err != nil {
		t.Fatalf("ListProgressPage(after newest): %v", err)
	}
	if len(rest) != 5 || rest[0].MediaItemID != want[0] {
		t.Fatalf("rest = %d rows, first %q", len(rest), rest[0].MediaItemID)
	}

	// The unpaged item listing matches the full listing and stays within the
	// profile: another profile on the same account keeps its own progress.
	if err := store.CreateProfile(ctx, userstore.Profile{ID: "p2", Name: "Other"}); err != nil {
		t.Fatalf("CreateProfile(p2): %v", err)
	}
	if err := store.SetProgressAt(ctx, "p2", "m-other", 10, 1000, false, base); err != nil {
		t.Fatalf("write m-other: %v", err)
	}
	itemIDs, err := store.ListProgressItemIDs(ctx, "p1")
	if err != nil {
		t.Fatalf("ListProgressItemIDs: %v", err)
	}
	slices.Sort(itemIDs)
	if wantIDs := []string{"m-a", "m-b", "m-c", "m-d", "m-done", "m-e"}; !slices.Equal(itemIDs, wantIDs) {
		t.Fatalf("ListProgressItemIDs = %v, want %v", itemIDs, wantIDs)
	}
}
