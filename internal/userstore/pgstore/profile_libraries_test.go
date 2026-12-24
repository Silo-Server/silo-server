package pgstore

import (
	"context"
	"slices"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/userstore"
)

// A library delete holds its media_folders row until it commits. Saving a
// profile that keeps that library must not wait for the row, or the save and
// the delete's cascade deadlock. The save's lock timeout turns such a wait into
// an error.
func TestSaveAllowedLibrariesDuringLibraryDeleteDB(t *testing.T) {
	pool := testPool(t)
	ctx := t.Context()
	userID := seedTestUser(t, pool, "allowed-libraries")

	cfg := pool.Config()
	cfg.ConnConfig.RuntimeParams["lock_timeout"] = "2s"
	saves, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(saves.Close)
	store := newStore(saves, userID)

	var libs [3]int
	for i := range libs {
		if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name) VALUES ('movies', 'allowed') RETURNING id`).Scan(&libs[i]); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id = $1`, libs[i]) })
	}
	deleting, removed, added := libs[0], libs[1], libs[2]
	if err := store.CreateProfile(ctx, userstore.Profile{
		ID: "kid", Name: "Kid", LibraryRestrictionsEnabled: true, AllowedLibraryIDs: []int{deleting, removed},
	}); err != nil {
		t.Fatal(err)
	}

	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err := tx.Exec(ctx, `SELECT 1 FROM media_folders WHERE id = $1 FOR UPDATE`, deleting); err != nil {
		t.Fatal(err)
	}
	save := func(ids []int) {
		t.Helper()
		if err := store.UpdateProfile(ctx, "kid", userstore.UpdateProfileInput{AllowedLibraryIDs: &ids}); err != nil {
			t.Fatalf("save %v: %v", ids, err)
		}
	}
	requireStored := func(want ...int) {
		t.Helper()
		p, err := store.GetProfile(ctx, "kid")
		if err != nil {
			t.Fatal(err)
		}
		if !p.LibraryRestrictionsEnabled || !slices.Equal(p.AllowedLibraryIDs, want) {
			t.Fatalf("restricted = %t, libraries = %v, want restricted to %v", p.LibraryRestrictionsEnabled, p.AllowedLibraryIDs, want)
		}
	}
	save([]int{added, deleting})
	if _, err := tx.Exec(ctx, `DELETE FROM media_folders WHERE id = $1`, deleting); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	requireStored(added)

	// A nil list binds as NULL, which must still remove every library.
	save(nil)
	requireStored()
}
