package pgstore

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/userstore"
)

func TestPostgresApplyWatchedBatchAtomicAndConcurrent(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	userID := seedTestUser(t, pool, "batch-watched")
	store := newStore(pool, userID)
	profileID := "profile-batch-watched"
	if err := store.CreateProfile(ctx, userstore.Profile{ID: profileID, Name: "Batch"}); err != nil {
		t.Fatalf("CreateProfile: %v", err)
	}

	// Pre-seed movie-2 as watched so the mixed batch watches movie-1 and unwatches movie-2.
	t0 := time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Second)
	if _, err := store.MarkWatchedBatch(ctx, profileID,
		[]userstore.MarkWatchedTarget{{MediaItemID: "movie-2", DurationSeconds: 5400}},
		[]userstore.WatchHistoryEntry{{ID: generateUUID(), ProfileID: profileID, MediaItemID: "movie-2", WatchedAt: t0.Format(time.RFC3339), DurationSeconds: 5400, Completed: true, Source: userstore.WatchHistorySourceManual}},
	); err != nil {
		t.Fatalf("seed movie-2: %v", err)
	}

	now := time.Now().UTC().Truncate(time.Second)
	applied, err := store.ApplyWatchedBatch(ctx, profileID,
		[]userstore.MarkWatchedTarget{{MediaItemID: "movie-1", DurationSeconds: 7200, RecordRewatch: true}},
		[]userstore.WatchHistoryEntry{{ID: generateUUID(), ProfileID: profileID, MediaItemID: "movie-1", WatchedAt: now.Format(time.RFC3339), DurationSeconds: 7200, Completed: true, Source: userstore.WatchHistorySourceManual}},
		userstore.UnwatchIDs("movie-2"),
		now,
	)
	if err != nil {
		t.Fatalf("ApplyWatchedBatch: %v", err)
	}
	if len(applied.Entries) != 1 || applied.Entries[0].MediaItemID != "movie-1" {
		t.Fatalf("written = %+v, want [movie-1]", applied.Entries)
	}

	p1, err := store.GetProgress(ctx, profileID, "movie-1")
	if err != nil || p1 == nil || !p1.Completed || p1.DurationSeconds != 7200 {
		t.Fatalf("movie-1 progress = %+v, err=%v", p1, err)
	}
	p2, err := store.GetProgress(ctx, profileID, "movie-2")
	if err != nil || p2 != nil {
		t.Fatalf("movie-2 progress after unwatch = %+v, err=%v; want nil", p2, err)
	}
	// Watch history for movie-2 must remain preserved while no longer counting as watched.
	history, err := store.ListHistory(ctx, profileID, 20, 0)
	if err != nil {
		t.Fatalf("ListHistory: %v", err)
	}
	if len(history) != 2 {
		t.Fatalf("history count = %d, want 2 (movie-1 + preserved movie-2)", len(history))
	}

	// Canceled context must roll back the entire mixed batch cleanly.
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := store.ApplyWatchedBatch(canceledCtx, profileID,
		[]userstore.MarkWatchedTarget{{MediaItemID: "movie-3", DurationSeconds: 3600}},
		[]userstore.WatchHistoryEntry{{ID: generateUUID(), ProfileID: profileID, MediaItemID: "movie-3", WatchedAt: now.Format(time.RFC3339), DurationSeconds: 3600, Completed: true, Source: userstore.WatchHistorySourceManual}},
		userstore.UnwatchIDs("movie-1"),
		now.Add(time.Second),
	); err == nil {
		t.Fatal("expected error on canceled context")
	}
	p1After, _ := store.GetProgress(ctx, profileID, "movie-1")
	if p1After == nil || !p1After.Completed {
		t.Fatalf("canceled batch should not have unwatched movie-1: %+v", p1After)
	}
	p3After, _ := store.GetProgress(ctx, profileID, "movie-3")
	if p3After != nil {
		t.Fatalf("canceled batch should not have watched movie-3: %+v", p3After)
	}

	// Concurrent reversed overlapping batches must serialize without deadlocking.
	assertConcurrentReversedWatchedBatches(t, ctx, store, profileID, now)
}

func assertConcurrentReversedWatchedBatches(t *testing.T, ctx context.Context, store *PostgresUserStore, profileID string, now time.Time) {
	t.Helper()
	var wg sync.WaitGroup
	errs := make(chan error, 12)
	for i := range 6 {
		wg.Add(2)
		go func(iter int) {
			defer wg.Done()
			ts := now.Add(time.Duration(iter+2) * time.Second)
			_, err := store.ApplyWatchedBatch(ctx, profileID,
				[]userstore.MarkWatchedTarget{{MediaItemID: "movie-a", DurationSeconds: 600}},
				[]userstore.WatchHistoryEntry{{ID: generateUUID(), ProfileID: profileID, MediaItemID: "movie-a", WatchedAt: ts.Format(time.RFC3339), DurationSeconds: 600, Completed: true, Source: userstore.WatchHistorySourceManual}},
				userstore.UnwatchIDs("movie-b"),
				ts,
			)
			if err != nil {
				errs <- err
			}
		}(i)
		go func(iter int) {
			defer wg.Done()
			ts := now.Add(time.Duration(iter+2) * time.Second)
			_, err := store.ApplyWatchedBatch(ctx, profileID,
				[]userstore.MarkWatchedTarget{{MediaItemID: "movie-b", DurationSeconds: 600}},
				[]userstore.WatchHistoryEntry{{ID: generateUUID(), ProfileID: profileID, MediaItemID: "movie-b", WatchedAt: ts.Format(time.RFC3339), DurationSeconds: 600, Completed: true, Source: userstore.WatchHistorySourceManual}},
				userstore.UnwatchIDs("movie-a"),
				ts,
			)
			if err != nil {
				errs <- err
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent reversed ApplyWatchedBatch failed: %v", err)
	}
}
