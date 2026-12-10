package pgstore

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Silo-Server/silo-server/internal/userstore"
)

// TestPostgresExpiredStopKeepsNewerProgress pins issue #6122 on PostgreSQL: a
// stop that keeps progress written since a time (an expiry of a play idle
// since then) records its history but leaves a newer resume point alone, and
// still writes over an older one. Skips unless SILO_TEST_DATABASE_URL names a
// migrated database.
func TestPostgresExpiredStopKeepsNewerProgress(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()

	userID := seedTestUser(t, pool, "conf-expired-stop")
	t.Cleanup(func() {
		_, _ = pool.Exec(ctx, `DELETE FROM playback_stop_commits WHERE user_id = $1`, userID)
		_, _ = pool.Exec(ctx, `DELETE FROM user_watch_history WHERE user_id = $1`, userID)
		_, _ = pool.Exec(ctx, `DELETE FROM user_watch_progress WHERE user_id = $1`, userID)
		_, _ = pool.Exec(ctx, `DELETE FROM user_profiles WHERE user_id = $1`, userID)
		_, _ = pool.Exec(ctx, `DELETE FROM users WHERE id = $1`, userID)
	})
	store := newStore(pool, userID)
	const profileID = "expired-stop"
	if err := store.CreateProfile(ctx, userstore.Profile{ID: profileID, Name: "Expired Stop"}); err != nil {
		t.Fatalf("CreateProfile: %v", err)
	}

	idleSince := time.Now().UTC().Add(-5 * time.Minute)
	cases := []struct {
		item          string
		storedAt      time.Time
		storedDone    bool
		wantPosition  float64
		wantCompleted bool
	}{
		// A newer play finished the item after the expired play went idle.
		{item: "episode-newer", storedAt: idleSince.Add(time.Minute), storedDone: true, wantPosition: 0, wantCompleted: true},
		// Nothing wrote since: the expiry records the play's last position.
		{item: "episode-older", storedAt: idleSince.Add(-time.Minute), wantPosition: 1095, wantCompleted: false},
		{item: "episode-none", wantPosition: 1095, wantCompleted: false},
	}
	for _, tc := range cases {
		if !tc.storedAt.IsZero() {
			if err := store.SetProgressAt(ctx, profileID, tc.item, 600, 1384, tc.storedDone, tc.storedAt); err != nil {
				t.Fatalf("seed %s: %v", tc.item, err)
			}
		}
		_, replay, err := store.CommitPlaybackStop(ctx, userstore.PlaybackStopWrite{
			Entry: userstore.WatchHistoryEntry{
				ID: uuid.NewString(), ProfileID: profileID, MediaItemID: tc.item,
				WatchedAt: time.Now().UTC().Format(time.RFC3339), DurationSeconds: 1384,
				Source: userstore.WatchHistorySourcePlayback,
			},
			ReplayUntil:              time.Now().Add(time.Hour),
			PositionSeconds:          1095,
			KeepProgressWrittenSince: idleSince,
		})
		if err != nil || replay {
			t.Fatalf("CommitPlaybackStop(%s): replay=%t, err=%v", tc.item, replay, err)
		}
		progress, err := store.GetProgress(ctx, profileID, tc.item)
		if err != nil || progress == nil {
			t.Fatalf("GetProgress(%s): %+v, %v", tc.item, progress, err)
		}
		if progress.PositionSeconds != tc.wantPosition || progress.Completed != tc.wantCompleted {
			t.Errorf("%s: progress = %v s completed=%t, want %v s completed=%t", tc.item,
				progress.PositionSeconds, progress.Completed, tc.wantPosition, tc.wantCompleted)
		}
	}
	history, err := store.ListHistory(ctx, profileID, 10, 0)
	if err != nil || len(history) != len(cases) {
		t.Fatalf("every expired play keeps its history row: %d rows, %v", len(history), err)
	}
}
