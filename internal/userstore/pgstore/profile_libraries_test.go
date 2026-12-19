package pgstore

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/userstore"
)

func waitForBlockedBackend(t *testing.T, ctx context.Context, pool *pgxpool.Pool, holderPID int32) {
	t.Helper()
	deadline := time.After(5 * time.Second)
	poll := time.NewTicker(10 * time.Millisecond)
	defer poll.Stop()
	for {
		var blocked bool
		if err := pool.QueryRow(ctx,
			`SELECT EXISTS(
				SELECT 1 FROM pg_stat_activity
				WHERE pid <> $1 AND $1 = ANY(pg_blocking_pids(pid))
			)`,
			holderPID,
		).Scan(&blocked); err != nil {
			t.Fatalf("checking pg_blocking_pids: %v", err)
		}
		if blocked {
			return
		}
		select {
		case <-deadline:
			t.Fatalf("timed out waiting for a backend to block on pid %d", holderPID)
		case <-poll.C:
		}
	}
}

func isPGCode(err error, code string) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == code
}

// TestReplaceProfileAllowedLibrariesNoDeadlockWithLibraryDelete verifies that
// replacing a profile's allowed libraries does not deadlock with a concurrent
// library deletion (issue #5884).
func TestReplaceProfileAllowedLibrariesNoDeadlockWithLibraryDelete(t *testing.T) {
	pool, userID := newConstraintTestUser(t)
	ctx := t.Context()
	store := newStore(pool, userID)

	prefix := fmt.Sprintf("lib-deadlock-%d", time.Now().UnixNano())
	var libID int
	if err := pool.QueryRow(ctx,
		`INSERT INTO media_folders(type, name, enabled) VALUES('movies', $1, true) RETURNING id`,
		prefix,
	).Scan(&libID); err != nil {
		t.Fatalf("insert media_folder: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id = $1`, libID)
	})

	if err := store.CreateProfile(ctx, userstore.Profile{
		ID:                "kid",
		Name:              "Kid",
		AllowedLibraryIDs: []int{libID},
	}); err != nil {
		t.Fatalf("CreateProfile: %v", err)
	}

	// Hold FOR UPDATE on the library row, as the start of a library delete does.
	delTx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin delete tx: %v", err)
	}
	defer func() { _ = delTx.Rollback(context.Background()) }()

	var holderPID int32
	if err := delTx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&holderPID); err != nil {
		t.Fatalf("pg_backend_pid: %v", err)
	}
	var lockedID int
	if err := delTx.QueryRow(ctx, `SELECT id FROM media_folders WHERE id = $1 FOR UPDATE`, libID).Scan(&lockedID); err != nil {
		t.Fatalf("lock media_folder: %v", err)
	}

	// Start the profile allowed-libraries replacement in a second transaction.
	replaceErrCh := make(chan error, 1)
	go func() {
		tx, err := pool.Begin(ctx)
		if err != nil {
			replaceErrCh <- err
			return
		}
		defer func() { _ = tx.Rollback(context.Background()) }()
		if err := replaceProfileAllowedLibraries(ctx, tx, userID, "kid", []int{libID}); err != nil {
			replaceErrCh <- err
			return
		}
		replaceErrCh <- tx.Commit(ctx)
	}()

	// Wait until the replace transaction blocks on the library lock.
	waitForBlockedBackend(t, ctx, pool, holderPID)

	// Now delete the library, which cascades to user_profile_allowed_libraries.
	// Without locking media_folders FOR KEY SHARE before DELETE, this deadlocks (40P01).
	_, delErr := delTx.Exec(ctx, `DELETE FROM media_folders WHERE id = $1`, libID)
	if delErr == nil {
		delErr = delTx.Commit(ctx)
	}
	replaceErr := <-replaceErrCh

	if isPGCode(delErr, "40P01") || isPGCode(replaceErr, "40P01") {
		t.Fatalf("deadlock detected (40P01): delete=%v, replace=%v", delErr, replaceErr)
	}
	if delErr != nil {
		t.Fatalf("library delete failed: %v", delErr)
	}
	if !isPGCode(replaceErr, "23503") {
		t.Fatalf("expected foreign_key_violation (23503) after library delete, got: %v", replaceErr)
	}
}
