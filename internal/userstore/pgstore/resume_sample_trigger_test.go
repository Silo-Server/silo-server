package pgstore

import (
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Silo-Server/silo-server/internal/userstore"
)

// A provider-ID merge from an older source assigns updated_at its own value
// and keeps the destination's position. That must keep the play's sample, so
// its expiry can still clear its own position when the watched threshold
// drops before it is recovered.
func TestPostgresMergeKeepsANewerSample(t *testing.T) {
	pool := testPool(t)
	userID := seedTestUser(t, pool, "merge-sample")
	store := newStore(pool, userID)
	ctx := t.Context()
	if err := store.CreateProfile(ctx, userstore.Profile{ID: "p1", Name: "Viewer"}); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	sample := userstore.PlaybackSample{SessionID: uuid.NewString(), Sequence: 1, AcceptedAt: now.Add(-time.Minute)}
	expire := func(watchedPct int) {
		t.Helper()
		_, _, err := userstore.CommitPlaybackStop(ctx, store, userstore.PlaybackStopWrite{
			Entry: userstore.WatchHistoryEntry{ID: uuid.NewString(), ProfileID: "p1", MediaItemID: "movie",
				WatchedAt: now.Format(time.RFC3339), DurationSeconds: 1000, Source: userstore.WatchHistorySourcePlayback},
			ReplayUntil:     now.Add(time.Hour),
			PositionSeconds: 860,
			Thresholds:      userstore.ProgressThresholds{WatchedPct: watchedPct},
			Expiry:          &sample,
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	expire(90)
	// The merge's conflict update, with the destination newer than the source.
	if _, err := pool.Exec(ctx, `
		UPDATE user_watch_progress SET updated_at = GREATEST(updated_at, $2::timestamptz)
		WHERE user_id = $1 AND profile_id = 'p1' AND media_item_id = 'movie'`, userID, now.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	expire(85)
	if got, err := store.GetProgress(ctx, "p1", "movie"); err != nil || got == nil || !got.Completed || got.PositionSeconds != 0 {
		t.Fatalf("expiry completed under a lower threshold after a merge = %+v, %v; want watched at 0", got, err)
	}
}
