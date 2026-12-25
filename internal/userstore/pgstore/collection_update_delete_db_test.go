package pgstore

import (
	"errors"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/userstore"
	"github.com/Silo-Server/silo-server/internal/userstore/storetest"
)

func TestPostgresCollectionUpdateRefusalsDB(t *testing.T) {
	storetest.RunCollectionUpdateRefusals(t, func(t *testing.T) userstore.UserStore {
		pool, userID := newConstraintTestUser(t)
		return newStore(pool, userID)
	})
}

// An update that waits behind a delete of the same collection reports the
// collection gone. A poster upload relies on it to remove the objects it wrote:
// an update that changed no row must not read as a saved poster.
func TestUpdateCollectionBehindDeleteReportsNotFoundDB(t *testing.T) {
	f := newReplaceItemsFixture(t)
	ctx := t.Context()
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `DELETE FROM user_personal_collections WHERE user_id = $1 AND id = $2`, f.userID, f.collectionID); err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)
	go func() {
		poster := "user-collection-images/" + f.collectionID + "/poster/original.a.webp"
		done <- f.store.UpdateCollection(ctx, userstore.UpdateCollectionInput{
			ID: f.collectionID, RequestProfileID: "replace-profile", PosterURL: &poster,
		})
	}()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	deadline := time.After(10 * time.Second)
	for waiting := false; !waiting; {
		select {
		case err := <-done:
			t.Fatalf("the update finished (%v) while the delete held the row", err)
		case <-deadline:
			t.Fatal("the update never waited for the delete")
		case <-ticker.C:
			if err := f.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE $1 = ANY(pg_blocking_pids(pid)))`,
				tx.Conn().PgConn().PID()).Scan(&waiting); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; !errors.Is(err, userstore.ErrCollectionNotFound) {
		t.Fatalf("update behind a committed delete = %v, want ErrCollectionNotFound", err)
	}
}
