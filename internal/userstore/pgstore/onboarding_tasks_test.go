package pgstore

import (
	"context"
	"runtime"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/userstore"
)

// A task write holds the profile row while it upserts the task. A profile
// delete that cleared the profile's tasks before locking the profile would
// hold the task row the write waits for while waiting for the profile row
// the write holds: a deadlock. Every delete takes the profile row first.
func TestPostgresDeleteProfileWaitsForATaskWrite(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	store := newStore(pool, seedTestUser(t, pool, "onboarding-delete-race"))
	if err := store.CreateProfile(ctx, userstore.Profile{ID: "kid", Name: "Kid"}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SaveOnboardingTask(ctx, userstore.OnboardingTask{ProfileID: "kid", TaskID: "favorites", State: "deferred", UpdatedAt: "t1"}, 0); err != nil {
		t.Fatal(err)
	}

	// The writer, by hand: lock the profile as SaveOnboardingTask does.
	writer, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Rollback(ctx) //nolint:errcheck // a no-op after Commit
	if _, err := writer.Exec(ctx, `SELECT 1 FROM user_profiles WHERE user_id=$1 AND id=$2 FOR NO KEY UPDATE`, store.userID, "kid"); err != nil {
		t.Fatal(err)
	}
	var writerPID int
	if err := writer.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&writerPID); err != nil {
		t.Fatal(err)
	}

	deleted := make(chan error, 1)
	go func() {
		_, err := store.DeleteProfile(ctx, "kid")
		deleted <- err
	}()
	// Let the delete get as far as it can: until it waits on the writer.
	deadline := time.Now().Add(10 * time.Second)
	for {
		var blocked bool
		if err := pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE $1 = ANY(pg_blocking_pids(pid)))`, writerPID).Scan(&blocked); err != nil {
			t.Fatal(err)
		}
		if blocked {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the profile delete never waited on the task write")
		}
		runtime.Gosched()
	}

	if _, err := writer.Exec(ctx, saveOnboardingTaskSQL, store.userID, "kid", "favorites", "", "answered", "web", "t2"); err != nil {
		t.Fatalf("task write while a delete runs: %v", err)
	}
	if err := writer.Commit(ctx); err != nil {
		t.Fatalf("committing the task write: %v", err)
	}
	select {
	case err := <-deleted:
		if err != nil {
			t.Fatalf("profile delete: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("profile delete never finished")
	}
	var left int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM user_profile_onboarding_tasks WHERE user_id=$1`, store.userID).Scan(&left); err != nil || left != 0 {
		t.Fatalf("task rows left after the delete: %d, %v", left, err)
	}
}
