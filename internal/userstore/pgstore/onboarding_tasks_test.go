package pgstore

import (
	"context"
	"errors"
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

// An account deletion takes the account's locks, then deletes the users row,
// whose cascade reaches the profile. A task write that held the profile and
// then needed the users row (the foreign key) would deadlock against it. The
// write takes the account lock first, so it waits for the deletion instead
// and then finds the profile gone.
func TestPostgresAccountDeleteWaitsForATaskWrite(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	userID := seedTestUser(t, pool, "onboarding-account-delete-race")
	store := newStore(pool, userID)
	if err := store.CreateProfile(ctx, userstore.Profile{ID: "kid", Name: "Kid"}); err != nil {
		t.Fatal(err)
	}

	// The deletion, by hand, as far as the users row (MutateAdminAccountIn).
	deleter, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer deleter.Rollback(ctx) //nolint:errcheck // a no-op after Commit
	if err := LockAccountForImport(ctx, deleter, userID); err != nil {
		t.Fatal(err)
	}
	if _, err := deleter.Exec(ctx, `SELECT 1 FROM users WHERE id=$1 FOR UPDATE`, userID); err != nil {
		t.Fatal(err)
	}
	var deleterPID int
	if err := deleter.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&deleterPID); err != nil {
		t.Fatal(err)
	}

	written := make(chan error, 1)
	go func() {
		_, err := store.SaveOnboardingTask(ctx, userstore.OnboardingTask{ProfileID: "kid", TaskID: "favorites", State: "answered", UpdatedAt: "t1"}, 0)
		written <- err
	}()
	// Let the write get as far as it can: until it waits on the deletion.
	deadline := time.Now().Add(10 * time.Second)
	for {
		var blocked bool
		if err := pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE $1 = ANY(pg_blocking_pids(pid)))`, deleterPID).Scan(&blocked); err != nil {
			t.Fatal(err)
		}
		if blocked {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the task write never waited on the account deletion")
		}
		runtime.Gosched()
	}

	if _, err := deleter.Exec(ctx, `DELETE FROM users WHERE id=$1`, userID); err != nil {
		t.Fatalf("deleting the account while a task write waits: %v", err)
	}
	if err := deleter.Commit(ctx); err != nil {
		t.Fatalf("committing the account deletion: %v", err)
	}
	select {
	case err := <-written:
		if !errors.Is(err, userstore.ErrOnboardingProfileGone) {
			t.Fatalf("task write after the account was deleted: %v, want ErrOnboardingProfileGone", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the task write never finished")
	}
}
