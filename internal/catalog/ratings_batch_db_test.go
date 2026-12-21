package catalog

import (
	"context"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

func TestRatingsRepoPatchBatchDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	prefix := fmt.Sprintf("ratings-batch-%d", time.Now().UnixNano())
	var userID int
	if err := pool.QueryRow(ctx, `INSERT INTO users (username, role) VALUES ($1, 'user') RETURNING id`, prefix).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		bg := context.Background()
		_, _ = pool.Exec(bg, `DELETE FROM user_ratings WHERE user_id = $1`, userID)
		_, _ = pool.Exec(bg, `DELETE FROM users WHERE id = $1`, userID)
	})

	repo := NewRatingsRepo(pool)
	const profileID = "p-ratings"

	if err := repo.Set(ctx, userID, profileID, "m-old", 5); err != nil {
		t.Fatalf("seed m-old: %v", err)
	}

	if err := repo.PatchBatch(ctx, userID, profileID,
		[]RatingBatchEntry{{MediaItemID: "m-1", Score: 9}, {MediaItemID: "m-2", Score: 7}},
		[]string{"m-old", "m-absent"},
	); err != nil {
		t.Fatalf("PatchBatch: %v", err)
	}
	r1, err := repo.Get(ctx, userID, profileID, "m-1")
	if err != nil || r1 == nil || r1.Score != 9 {
		t.Fatalf("m-1 = %+v, err=%v", r1, err)
	}
	rOld, err := repo.Get(ctx, userID, profileID, "m-old")
	if err != nil || rOld != nil {
		t.Fatalf("m-old = %+v, err=%v; want nil", rOld, err)
	}

	// Concurrent inverse rating batches must serialize cleanly without deadlocking.
	var wg sync.WaitGroup
	errs := make(chan error, 12)
	for range 6 {
		wg.Add(2)
		go func() {
			defer wg.Done()
			if err := repo.PatchBatch(ctx, userID, profileID, []RatingBatchEntry{{MediaItemID: "a", Score: 8}}, []string{"b"}); err != nil {
				errs <- err
			}
		}()
		go func() {
			defer wg.Done()
			if err := repo.PatchBatch(ctx, userID, profileID, []RatingBatchEntry{{MediaItemID: "b", Score: 6}}, []string{"a"}); err != nil {
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent PatchBatch failed: %v", err)
	}
}
