package storetest

import (
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Silo-Server/silo-server/internal/userstore"
)

// RunExpiryOrder covers two plays whose samples were accepted while the
// progress store was unavailable. The newest sample wins in either sweep order.
func RunExpiryOrder(t *testing.T, store userstore.UserStore) {
	t.Helper()
	ctx := t.Context()
	if err := store.CreateProfile(ctx, userstore.Profile{ID: "p1", Name: "Viewer"}); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	older := now.Add(-10 * time.Minute)
	newer := now.Add(-9 * time.Minute)
	for _, tc := range []struct {
		order         [2]time.Time
		cutoff        time.Time
		finishBetween bool
		unmarked      bool
	}{
		{order: [2]time.Time{older, newer}},
		{order: [2]time.Time{newer, older}},
		{order: [2]time.Time{{}, newer}},
		{order: [2]time.Time{newer, {}}}, // An unstamped sample from before the upgrade.
		{order: [2]time.Time{older, newer}, cutoff: now.Add(time.Hour)},
		{order: [2]time.Time{older, newer}, finishBetween: true},
		// The viewer marked the item unwatched after both plays.
		{order: [2]time.Time{older, newer}, cutoff: now.Add(-time.Minute), unmarked: true},
	} {
		item := uuid.NewString()
		// A restored history cutoff can move both visible timestamps past
		// the wall clock. It must not change the order of the samples.
		if !tc.cutoff.IsZero() {
			if err := store.ClearWatchedState(ctx, "p1", []string{item}, tc.cutoff); err != nil {
				t.Fatal(err)
			}
		}
		for i, acceptedAt := range tc.order {
			if i == 1 && tc.finishBetween {
				// A non-native writer replaces the first recovery. The second
				// expiry must compare against that finish, not the old sample.
				if err := store.SetProgressAt(ctx, "p1", item, 0, 3600, true, now); err != nil {
					t.Fatal(err)
				}
			}
			position := 900.0
			if acceptedAt.Equal(newer) {
				position = 300
			}
			_, _, err := userstore.CommitPlaybackStop(ctx, store, userstore.PlaybackStopWrite{
				Entry: userstore.WatchHistoryEntry{ID: uuid.NewString(), ProfileID: "p1", MediaItemID: item,
					WatchedAt: now.Format(time.RFC3339), DurationSeconds: 3600, Source: userstore.WatchHistorySourcePlayback},
				ReplayUntil:     now.Add(time.Hour),
				PositionSeconds: position,
				Expiry:          &userstore.PlaybackSample{SessionID: uuid.NewString(), Sequence: 1, AcceptedAt: acceptedAt},
			})
			if err != nil {
				t.Fatal(err)
			}
		}
		progress, err := store.GetProgress(ctx, "p1", item)
		if tc.unmarked {
			if err != nil || progress != nil {
				t.Errorf("expiry %+v: got %+v, %v, want no progress", tc, progress, err)
			}
			continue
		}
		want := 300.0
		if tc.finishBetween {
			want = 0
		}
		if err != nil || progress == nil || progress.PositionSeconds != want || progress.Completed != tc.finishBetween {
			t.Errorf("expiry %+v: got %+v, %v, want position %v completed=%t", tc, progress, err, want, tc.finishBetween)
		}
	}

	checkEpisodeSpanExpiry(t, store, now, older, newer)
	checkOfflineClockSkew(t, store)
	checkOfflineCompletionLatch(t, store)
	checkOfflinePartCompletion(t, store)
	checkLegacyExpiry(t, store)

	// Marking an item watched may lift its visible date past a restored
	// history cutoff. A later native rewatch still needs a resume point.
	for _, path := range []string{"batch", "jellyfin", "single"} {
		if err := store.ClearWatchedState(ctx, "p1", []string{path}, now.Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
		var err error
		switch path {
		case "batch":
			_, err = userstore.MarkWatchedBatch(ctx, store, "p1", []userstore.MarkWatchedTarget{{MediaItemID: path}}, nil)
		case "jellyfin":
			editor, ok := store.(userstore.JellycompatProgressEditor)
			if !ok {
				t.Fatal("missing Jellyfin progress editor")
			}
			err = editor.ApplyJellycompatProgress(ctx, "p1", userstore.JellycompatProgressEdit{
				MediaItemID: path, Completed: true, EventAt: older, DurationSeconds: 3600,
				History: &userstore.WatchHistoryEntry{WatchedAt: older.Format(time.RFC3339), Completed: true, Source: userstore.WatchHistorySourceJellycompat},
			})
		case "single":
			err = store.MarkWatched(ctx, "p1", path, 3600)
		}
		if err != nil {
			t.Fatal(err)
		}
		_, _, err = userstore.CommitPlaybackStop(ctx, store, userstore.PlaybackStopWrite{
			Entry: userstore.WatchHistoryEntry{ID: uuid.NewString(), ProfileID: "p1", MediaItemID: path,
				WatchedAt: now.Format(time.RFC3339), DurationSeconds: 3600, Source: userstore.WatchHistorySourcePlayback},
			ReplayUntil: now.Add(time.Hour), PositionSeconds: 300,
			Expiry: &userstore.PlaybackSample{SessionID: uuid.NewString(), Sequence: 1, AcceptedAt: now.Add(time.Minute)},
		})
		if err != nil {
			t.Fatal(err)
		}
		if got, err := store.GetProgress(ctx, "p1", path); err != nil || got == nil || got.PositionSeconds != 300 || !got.Completed {
			t.Errorf("%s: lost rewatch after mark: %+v, %v", path, got, err)
		}
	}
}

func checkEpisodeSpanExpiry(t *testing.T, store userstore.UserStore, now, older, newer time.Time) {
	t.Helper()
	ctx := t.Context()
	// A combined play completes episode two. Its newer standalone seek
	// may already be saved or may itself need recovery.
	for _, order := range [][2]time.Time{{older, newer}, {newer, older}, {{}, newer}, {newer, {}}} {
		episode := uuid.NewString()
		for _, acceptedAt := range order {
			stop := userstore.PlaybackStopWrite{
				Entry: userstore.WatchHistoryEntry{ID: uuid.NewString(), ProfileID: "p1", MediaItemID: episode,
					WatchedAt: now.Format(time.RFC3339), DurationSeconds: 3600, Source: userstore.WatchHistorySourcePlayback},
				ReplayUntil: now.Add(time.Hour), PositionSeconds: 300,
				Expiry: &userstore.PlaybackSample{SessionID: uuid.NewString(), Sequence: 1, AcceptedAt: acceptedAt},
			}
			if !acceptedAt.Equal(newer) {
				stop.Entry.MediaItemID = uuid.NewString()
				stop.PositionSeconds, stop.Entry.Completed = 3500, true
				stop.SpannedTargets = []userstore.MarkWatchedTarget{{MediaItemID: episode}}
			}
			if _, _, err := userstore.CommitPlaybackStop(ctx, store, stop); err != nil {
				t.Fatal(err)
			}
		}
		if got, err := store.GetProgress(ctx, "p1", episode); err != nil || got == nil || got.PositionSeconds != 300 || !got.Completed {
			t.Errorf("later episode recovery %v = %+v, %v", order, got, err)
		}
	}

	// The viewer marked episode two unwatched after the combined play finished.
	episode := uuid.NewString()
	if err := store.ClearWatchedState(ctx, "p1", []string{episode}, now.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := userstore.CommitPlaybackStop(ctx, store, userstore.PlaybackStopWrite{
		Entry: userstore.WatchHistoryEntry{ID: uuid.NewString(), ProfileID: "p1", MediaItemID: uuid.NewString(), Completed: true,
			WatchedAt: now.Format(time.RFC3339), DurationSeconds: 3600, Source: userstore.WatchHistorySourcePlayback},
		ReplayUntil: now.Add(time.Hour), PositionSeconds: 3500,
		Expiry:         &userstore.PlaybackSample{SessionID: uuid.NewString(), Sequence: 1, AcceptedAt: older},
		SpannedTargets: []userstore.MarkWatchedTarget{{MediaItemID: episode}},
	}); err != nil {
		t.Fatal(err)
	}
	if got, err := store.GetProgress(ctx, "p1", episode); err != nil || got != nil {
		t.Errorf("episode marked unwatched after the play = %+v, %v, want none", got, err)
	}
}

// A device can be a minute fast. Its event still orders offline writes,
// but the next native seek must be recoverable on expiry.
func checkOfflineClockSkew(t *testing.T, store userstore.UserStore) {
	t.Helper()
	ctx := t.Context()
	now := time.Now().UTC()
	applied, err := store.SetProgressIfNewer(ctx, "p1", "skew", 900, 3600, false, now.Add(time.Minute))
	if err != nil || !applied {
		t.Fatalf("offline update = %v, %v", applied, err)
	}
	applied, err = store.SetProgressIfNewer(ctx, "p1", "skew", 600, 3600, false, now.Add(30*time.Second))
	if err != nil || applied {
		t.Fatalf("older offline update = %v, %v", applied, err)
	}
	_, _, err = userstore.CommitPlaybackStop(ctx, store, userstore.PlaybackStopWrite{
		Entry:       userstore.WatchHistoryEntry{ID: uuid.NewString(), ProfileID: "p1", MediaItemID: "skew", WatchedAt: now.Format(time.RFC3339), DurationSeconds: 3600, Source: userstore.WatchHistorySourcePlayback},
		ReplayUntil: now.Add(time.Hour), PositionSeconds: 300,
		Expiry: &userstore.PlaybackSample{SessionID: uuid.NewString(), Sequence: 1, AcceptedAt: time.Now().Add(time.Second)}})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := store.GetProgress(ctx, "p1", "skew"); err != nil || got == nil || got.PositionSeconds != 300 {
		t.Errorf("seek after offline update = %+v, %v", got, err)
	}
}

// A film finished offline, then opened on another device before the first one
// reconnects, is watched and keeps the newer resume point. Marking it unwatched
// after it was finished wins over the late report, even once a new play has
// created another progress row.
func checkOfflineCompletionLatch(t *testing.T, store userstore.UserStore) {
	t.Helper()
	ctx := t.Context()
	finishedAt := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	openedAt := finishedAt.Add(30 * time.Minute)
	for _, unmarked := range []bool{false, true} {
		item := uuid.NewString()
		if unmarked {
			if err := store.ClearWatchedState(ctx, "p1", []string{item}, finishedAt.Add(time.Minute)); err != nil {
				t.Fatal(err)
			}
		}
		if applied, err := store.SetProgressIfNewer(ctx, "p1", item, 360, 3600, false, openedAt); err != nil || !applied {
			t.Fatalf("newer progress = %v, %v", applied, err)
		}
		_, cursor, err := store.ListProgressSince(ctx, "p1", "")
		if err != nil {
			t.Fatal(err)
		}
		if applied, err := store.SetProgressIfNewer(ctx, "p1", item, 0, 3600, true, finishedAt); err != nil || applied {
			t.Fatalf("older completion = %v, %v; want it to lose to the newer progress", applied, err)
		}
		latched, err := store.LatchCompletion(ctx, "p1", item, finishedAt)
		if err != nil || latched == unmarked {
			t.Fatalf("latch, unmarked=%t: %v, %v", unmarked, latched, err)
		}
		got, err := store.GetProgress(ctx, "p1", item)
		if err != nil || got == nil || got.Completed == unmarked || got.PositionSeconds != 360 || got.UpdatedAt != openedAt.Format(time.RFC3339) {
			t.Fatalf("after latch, unmarked=%t: %+v, %v", unmarked, got, err)
		}
		delta, _, err := store.ListProgressSince(ctx, "p1", cursor)
		if err != nil || (len(delta) == 1) == unmarked {
			t.Fatalf("delta after latch, unmarked=%t: %+v, %v", unmarked, delta, err)
		}
		// A retried report changes nothing.
		if latched, err := store.LatchCompletion(ctx, "p1", item, finishedAt); err != nil || latched {
			t.Fatalf("repeated latch, unmarked=%t: %v, %v", unmarked, latched, err)
		}
	}
}

// An offline event names the item and not the file. For a movie split into parts,
// a finish that arrives after newer progress in one part can be the end of
// another. It neither marks the movie watched nor moves the bookmark.
func checkOfflinePartCompletion(t *testing.T, store userstore.UserStore) {
	t.Helper()
	ctx := t.Context()
	item, inPart := uuid.NewString(), 35.0
	if _, err := userstore.SavePlaybackReport(ctx, store, userstore.PlaybackReport{ProfileID: "p1", MediaItemID: item, Position: 155, Duration: 240,
		Hints: &userstore.VersionHints{FileID: 2, FilePositionSeconds: &inPart}, Session: userstore.PlaybackSample{SessionID: "phone"}}); err != nil {
		t.Fatal(err)
	}
	finishedAt := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	if applied, err := store.SetProgressIfNewer(ctx, "p1", item, 0, 120, true, finishedAt); err != nil || applied {
		t.Fatalf("older completion = %v, %v; want it to lose to the newer progress", applied, err)
	}
	if latched, err := store.LatchCompletion(ctx, "p1", item, finishedAt); err != nil || latched {
		t.Errorf("late finish of a part: latched=%v, %v, want the movie unwatched", latched, err)
	}
	got, err := store.GetProgress(ctx, "p1", item)
	if err != nil || got == nil || got.PositionSeconds != 155 || got.DurationSeconds != 240 || got.Completed ||
		got.LastFileID == nil || *got.LastFileID != 2 || got.FilePositionSeconds == nil || *got.FilePositionSeconds != 35 {
		t.Errorf("after the late finish: %+v, %v, want 35 seconds into file 2", got, err)
	}
}

// Webhook dates can be ahead of the attempt clock. They must not prevent
// recovery of a subsequent seek, or let legacy reports undo a completion.
func checkLegacyExpiry(t *testing.T, store userstore.UserStore) {
	t.Helper()
	ctx := t.Context()
	now := time.Now().UTC()
	for _, finished := range []bool{false, true} {
		item := uuid.NewString()
		if err := store.SetProgressAt(ctx, "p1", item, 800, 1000, finished, now.Add(time.Minute)); err != nil {
			t.Fatal(err)
		}
		sample := userstore.PlaybackSample{SessionID: uuid.NewString(), Sequence: 1}
		want := 0.0
		if !finished {
			sample.AcceptedAt = now.Add(time.Second)
			want = 300
		}
		_, _, err := userstore.CommitPlaybackStop(ctx, store, userstore.PlaybackStopWrite{
			Entry:       userstore.WatchHistoryEntry{ID: uuid.NewString(), ProfileID: "p1", MediaItemID: item, WatchedAt: now.Format(time.RFC3339), DurationSeconds: 1000, Source: userstore.WatchHistorySourcePlayback},
			ReplayUntil: now.Add(time.Hour), PositionSeconds: 300, Expiry: &sample,
		})
		if err != nil {
			t.Fatal(err)
		}
		got, err := store.GetProgress(ctx, "p1", item)
		if err != nil || got == nil || got.PositionSeconds != want || got.Completed != finished {
			t.Errorf("expiry after webhook: got %+v, %v, want position %v completed=%t", got, err, want, finished)
		}
	}
}
