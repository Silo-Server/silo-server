package notifications

import (
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/userdb"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

func TestInterestTrackingStoreApplyWatchedBatchQueuesBothSides(t *testing.T) {
	db := openUserDB(t)
	store := userdb.NewSQLiteUserStore(db)
	ctx := t.Context()
	if err := store.CreateProfile(ctx, userstore.Profile{ID: "profile-1", Name: "Test"}); err != nil {
		t.Fatal(err)
	}

	updater := &InterestUpdater{pending: map[interestMutation]int{}}
	wrapped := &interestTrackingStore{UserStore: store, userID: 1, updater: updater}

	now := time.Now().UTC().Truncate(time.Second)
	applied, err := wrapped.ApplyWatchedBatch(ctx, "profile-1",
		[]userstore.MarkWatchedTarget{{MediaItemID: "ep-1", DurationSeconds: 1800}},
		[]userstore.WatchHistoryEntry{{ID: "h-1", ProfileID: "profile-1", MediaItemID: "ep-1", WatchedAt: now.Format(time.RFC3339), DurationSeconds: 1800, Completed: true, Source: userstore.WatchHistorySourceManual}},
		userstore.UnwatchIDs("ep-2"),
		now,
	)
	if err != nil {
		t.Fatalf("ApplyWatchedBatch: %v", err)
	}
	if len(applied.Entries) != 1 {
		t.Fatalf("written = %d, want 1", len(applied.Entries))
	}
	if len(updater.pending) != 2 {
		t.Fatalf("pending interest mutations = %d, want 2 (watched + unwatched)", len(updater.pending))
	}
}
