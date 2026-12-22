package storetest

import (
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Silo-Server/silo-server/internal/userstore"
)

// stopStep stops a session that last played after minutes. Without a session it
// saves position as a sync write does.
type stopStep struct {
	session  string
	after    int
	position float64
}

// RunStopOrder covers an explicit stop that arrives after another device has
// played the same item. The session that played most recently keeps the resume
// point; a change a person made does not hold a stop back.
func RunStopOrder(t *testing.T, store userstore.UserStore) {
	t.Helper()
	ctx := t.Context()
	if err := store.CreateProfile(ctx, userstore.Profile{ID: "p1", Name: unmarkViewer}); err != nil {
		t.Fatal(err)
	}
	const phone, tv = "phone", "tv"
	base := time.Now().UTC().Add(-10 * time.Minute).Truncate(time.Second)
	stop := func(t *testing.T, item, session string, lastPlayed time.Time, position float64) {
		t.Helper()
		if _, _, err := userstore.CommitPlaybackStop(ctx, store, userstore.PlaybackStopWrite{
			Entry: userstore.WatchHistoryEntry{ID: uuid.NewString(), ProfileID: "p1", MediaItemID: item,
				WatchedAt: time.Now().UTC().Format(time.RFC3339), DurationSeconds: 1000, Completed: position > 900,
				Source: userstore.WatchHistorySourcePlayback},
			ReplayUntil: time.Now().Add(time.Hour), PositionSeconds: position,
			Hints: userstore.VersionHints{FileID: int(position)},
			Stop:  &userstore.PlaybackSample{SessionID: session, AcceptedAt: lastPlayed},
		}); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name      string
		steps     []stopStep
		want      float64
		completed bool
		plays     int
	}{
		{name: "late stop keeps the newer play", steps: []stopStep{{phone, 2, 600}, {tv, 1, 300}}, want: 600, plays: 2},
		{name: "most recent play wins", steps: []stopStep{{phone, 1, 600}, {tv, 2, 300}}, want: 300, plays: 2},
		{name: "third device still loses to the newest", steps: []stopStep{{phone, 3, 600}, {tv, 1, 300}, {"laptop", 2, 450}}, want: 600, plays: 3},
		{name: "late stop that finishes marks watched", steps: []stopStep{{phone, 2, 600}, {tv, 1, 950}}, want: 600, completed: true, plays: 2},
		{name: "late stop after another device finished", steps: []stopStep{{phone, 2, 950}, {tv, 1, 300}}, want: 0, completed: true, plays: 2},
		{name: "sync write does not hold a stop back", steps: []stopStep{{"", 0, 600}, {tv, 1, 300}}, want: 300, plays: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			item := uuid.NewString()
			for _, step := range tc.steps {
				if step.session == "" {
					if err := store.SetProgress(ctx, "p1", item, step.position, 1000, userstore.ProgressThresholds{}); err != nil {
						t.Fatal(err)
					}
					continue
				}
				stop(t, item, step.session, base.Add(time.Duration(step.after)*time.Minute), step.position)
			}
			got, err := store.GetProgress(ctx, "p1", item)
			if err != nil || got == nil {
				t.Fatalf("progress = %+v, %v", got, err)
			}
			if got.PositionSeconds != tc.want || got.Completed != tc.completed {
				t.Errorf("saved %v completed=%t, want %v completed=%t", got.PositionSeconds, got.Completed, tc.want, tc.completed)
			}
			if tc.want > 0 && tc.steps[0].session != "" && (got.LastFileID == nil || *got.LastFileID != int(tc.want)) {
				t.Errorf("last file = %v, want the file of the play that kept the point (%v)", got.LastFileID, tc.want)
			}
			history, err := store.ListHistory(ctx, "p1", 100, 0)
			if err != nil {
				t.Fatal(err)
			}
			plays := 0
			for _, entry := range history {
				if entry.MediaItemID == item {
					plays++
				}
			}
			if plays != tc.plays {
				t.Errorf("history has %d plays, want %d", plays, tc.plays)
			}
		})
	}
}

// RunFilePosition covers the point inside the last played file, which a
// multipart item saves beside its whole-item position. Any writer that replaces
// the point without naming the file must not leave the old one behind.
func RunFilePosition(t *testing.T, store userstore.UserStore) {
	t.Helper()
	ctx := t.Context()
	if err := store.CreateProfile(ctx, userstore.Profile{ID: "p1", Name: unmarkViewer}); err != nil {
		t.Fatal(err)
	}
	save := func(t *testing.T, item string, position, inFile float64, file int) {
		t.Helper()
		if _, _, err := userstore.CommitPlaybackStop(ctx, store, userstore.PlaybackStopWrite{
			Entry: userstore.WatchHistoryEntry{ID: uuid.NewString(), ProfileID: "p1", MediaItemID: item,
				WatchedAt: time.Now().UTC().Format(time.RFC3339), DurationSeconds: 240, Source: userstore.WatchHistorySourcePlayback},
			ReplayUntil: time.Now().Add(time.Hour), PositionSeconds: position,
			Hints: userstore.VersionHints{FileID: file, FilePositionSeconds: &inFile},
		}); err != nil {
			t.Fatal(err)
		}
	}
	read := func(t *testing.T, item string) userstore.WatchProgress {
		t.Helper()
		got, err := store.GetProgress(ctx, "p1", item)
		if err != nil || got == nil {
			t.Fatalf("progress = %+v, %v", got, err)
		}
		listed, err := store.ListProgressByMediaItems(ctx, "p1", []string{item})
		if err != nil || len(listed) != 1 {
			t.Fatalf("listed progress = %+v, %v", listed, err)
		}
		if (got.FilePositionSeconds == nil) != (listed[item].FilePositionSeconds == nil) {
			t.Fatalf("single read has %v, list has %v", got.FilePositionSeconds, listed[item].FilePositionSeconds)
		}
		return *got
	}

	item := uuid.NewString()
	save(t, item, 155, 35, 2)
	if got := read(t, item); got.PositionSeconds != 155 || got.FilePositionSeconds == nil || *got.FilePositionSeconds != 35 || got.LastFileID == nil || *got.LastFileID != 2 {
		t.Fatalf("saved %+v, want 155 with 35 inside file 2", got)
	}

	// Ahead of every save below, however slowly they run.
	now := time.Now().UTC().Add(time.Minute)
	for name, replace := range map[string]func(item string) error{
		"set": func(item string) error {
			return store.SetProgress(ctx, "p1", item, 90, 240, userstore.ProgressThresholds{})
		},
		"dated":        func(item string) error { return store.SetProgressAt(ctx, "p1", item, 90, 240, false, now) },
		"mark watched": func(item string) error { return store.MarkWatched(ctx, "p1", item, 240) },
		"mark batch":   func(item string) error { return store.MarkProgressBatch(ctx, "p1", []string{item}, now) },
		"clear batch":  func(item string) error { return store.ClearProgressBatch(ctx, "p1", []string{item}, now) },
		"sync": func(item string) error {
			_, err := store.SetProgressIfNewer(ctx, "p1", item, 90, 240, false, now)
			return err
		},
		"mark watched batch": func(item string) error {
			_, err := userstore.MarkWatchedBatch(ctx, store, "p1", []userstore.MarkWatchedTarget{{MediaItemID: item, DurationSeconds: 240}}, nil)
			return err
		},
		"other file's hints": func(item string) error {
			return store.UpdateProgressHints(ctx, "p1", item, userstore.VersionHints{FileID: 9})
		},
	} {
		t.Run(name, func(t *testing.T) {
			item := uuid.NewString()
			save(t, item, 155, 35, 2)
			if err := replace(item); err != nil {
				t.Fatal(err)
			}
			if got := read(t, item); got.FilePositionSeconds != nil {
				t.Errorf("replaced point still has %v inside file %v: %+v", *got.FilePositionSeconds, got.LastFileID, got)
			}
		})
	}
}

// RunPlaybackReports covers clients whose reports carry no order. Their latest
// report applies, and their session takes part in the order of stops.
func RunPlaybackReports(t *testing.T, store userstore.UserStore, undate func(t *testing.T, item string, updatedAt time.Time)) {
	t.Helper()
	ctx := t.Context()
	if err := store.CreateProfile(ctx, userstore.Profile{ID: "p1", Name: unmarkViewer}); err != nil {
		t.Fatal(err)
	}
	earlier := time.Now().UTC().Add(-10 * time.Minute)
	report := func(t *testing.T, item, session string, position float64, stop bool, started time.Time) bool {
		t.Helper()
		completed, err := userstore.SavePlaybackReport(ctx, store, userstore.PlaybackReport{
			ProfileID: "p1", MediaItemID: item, Position: position, Duration: 1000, Stop: stop,
			Hints:   &userstore.VersionHints{FileID: 2, FilePositionSeconds: &position},
			Session: userstore.PlaybackSample{SessionID: session, AcceptedAt: started},
		})
		if err != nil {
			t.Fatal(err)
		}
		return completed
	}
	want := func(t *testing.T, step, item string, position float64, completed bool) {
		t.Helper()
		got, err := store.GetProgress(ctx, "p1", item)
		if err != nil || got == nil || got.PositionSeconds != position || got.Completed != completed {
			t.Fatalf("%s: saved %+v, %v, want %v completed=%t", step, got, err, position, completed)
		}
	}

	item := uuid.NewString()
	report(t, item, "app", 600, false, time.Time{})
	report(t, item, "app", 400, false, time.Time{})
	want(t, "rewind", item, 400, false)
	// A native stop from a session that last played before those reports.
	if _, _, err := userstore.CommitPlaybackStop(ctx, store, userstore.PlaybackStopWrite{
		Entry: userstore.WatchHistoryEntry{ID: uuid.NewString(), ProfileID: "p1", MediaItemID: item,
			WatchedAt: time.Now().UTC().Format(time.RFC3339), DurationSeconds: 1000, Source: userstore.WatchHistorySourcePlayback},
		ReplayUntil: time.Now().Add(time.Hour), PositionSeconds: 300,
		Stop: &userstore.PlaybackSample{SessionID: "native", AcceptedAt: earlier},
	}); err != nil {
		t.Fatal(err)
	}
	want(t, "late native stop", item, 400, false)
	report(t, item, "older app", 200, true, earlier)
	want(t, "late stop from another app", item, 400, false)
	report(t, item, "app", 420, true, earlier)
	want(t, "stop of the play that saved last", item, 420, false)
	report(t, item, "older app", 200, true, earlier)
	want(t, "late stop after that stop", item, 420, false)
	if !report(t, item, "older app", 990, true, earlier) {
		t.Error("a late stop that finished the item did not report it watched")
	}
	want(t, "late stop that finishes", item, 420, true)
	// A paused app repeats its position after the viewer marked the item watched.
	paused := uuid.NewString()
	started := time.Now().UTC().Add(-time.Minute)
	pause := func(item string) {
		t.Helper()
		if _, err := userstore.SavePlaybackReport(ctx, store, userstore.PlaybackReport{ProfileID: "p1", MediaItemID: item, Position: 300, Duration: 1000, Paused: true,
			Session: userstore.PlaybackSample{SessionID: "app", AcceptedAt: started}}); err != nil {
			t.Fatal(err)
		}
	}
	report(t, paused, "app", 290, false, started)
	pause(paused)
	want(t, "pausing", paused, 300, false)
	if err := store.MarkWatched(ctx, "p1", paused, 1000); err != nil {
		t.Fatal(err)
	}
	pause(paused)
	want(t, "repeating the pause after a mark", paused, 0, true)
	report(t, paused, "app", 310, false, started)
	want(t, "playing again", paused, 310, true)
	if err := store.ClearWatchedState(ctx, "p1", []string{paused}, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	pause(paused)
	if got, err := store.GetProgress(ctx, "p1", paused); err != nil || got != nil {
		t.Fatalf("repeating the pause after an unmark: saved %+v, %v, want nothing", got, err)
	}
	// Nor does repeating a pause near the end finish it.
	if completed, err := userstore.SavePlaybackReport(ctx, store, userstore.PlaybackReport{ProfileID: "p1", MediaItemID: paused, Position: 990, Duration: 1000, Paused: true,
		Session: userstore.PlaybackSample{SessionID: "app", AcceptedAt: started}}); err != nil || completed {
		t.Fatalf("a pause near the end after an unmark reported completed=%t, %v", completed, err)
	}
	report(t, paused, "app", 320, false, started)
	pause(paused)
	want(t, "pausing again after an unmark", paused, 300, false)
	// An older server or an import leaves a row without a play time. Its write
	// time says whether it came after the play started.
	undated := uuid.NewString()
	report(t, undated, "app", 290, false, started)
	undate(t, undated, started.Add(-time.Hour))
	pause(undated)
	want(t, "pausing over an older row", undated, 300, false)
	report(t, undated, "app", 290, false, started)
	undate(t, undated, started.Add(30*time.Second))
	pause(undated)
	want(t, "repeating the pause over a newer row", undated, 290, false)
	report(t, item, "older app", 250, true, time.Time{})
	want(t, "stop of a play without a start time", item, 250, true)
}
