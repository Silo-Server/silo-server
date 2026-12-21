package pgstore

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/userstore"
)

func TestPostgresUpdateWatchlistBatchAtomicAndConcurrent(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	userID := seedTestUser(t, pool, "batch-watchlist")
	store := newStore(pool, userID)
	profileID := "profile-batch-wl"
	if err := store.CreateProfile(ctx, userstore.Profile{ID: profileID, Name: "WL"}); err != nil {
		t.Fatalf("CreateProfile: %v", err)
	}

	now := time.Now().UTC().Truncate(time.Second)
	added, removed, err := store.UpdateWatchlistBatch(ctx, profileID, []string{"m-1", "m-2"}, []string{"m-absent"}, now)
	if err != nil {
		t.Fatalf("initial UpdateWatchlistBatch: %v", err)
	}
	if len(added) != 2 || len(removed) != 0 {
		t.Fatalf("added=%v removed=%v", added, removed)
	}

	added, removed, err = store.UpdateWatchlistBatch(ctx, profileID, []string{"m-2", "m-3"}, []string{"m-1"}, now.Add(time.Second))
	if err != nil {
		t.Fatalf("second UpdateWatchlistBatch: %v", err)
	}
	if len(added) != 1 || added[0] != "m-3" || len(removed) != 1 || removed[0] != "m-1" {
		t.Fatalf("added=%v removed=%v", added, removed)
	}

	var wg sync.WaitGroup
	errs := make(chan error, 12)
	for i := range 6 {
		wg.Add(2)
		go func(iter int) {
			defer wg.Done()
			_, _, err := store.UpdateWatchlistBatch(ctx, profileID, []string{"a", "c"}, []string{"b", "d"}, now.Add(time.Duration(iter+2)*time.Second))
			if err != nil {
				errs <- err
			}
		}(i)
		go func(iter int) {
			defer wg.Done()
			_, _, err := store.UpdateWatchlistBatch(ctx, profileID, []string{"b", "d"}, []string{"a", "c"}, now.Add(time.Duration(iter+2)*time.Second))
			if err != nil {
				errs <- err
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent inverse UpdateWatchlistBatch failed: %v", err)
	}
}
