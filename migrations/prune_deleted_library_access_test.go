package migrations

import (
	"context"
	"os"
	"slices"
	"testing"

	"github.com/jackc/pgx/v5"
)

// requireLibraryIDs checks one library_ids column, keeping NULL (every
// library) distinct from an empty array (no libraries).
func requireLibraryIDs(t *testing.T, tx pgx.Tx, table string, id int64, want []int32) {
	t.Helper()
	var got []int32
	if err := tx.QueryRow(t.Context(), `SELECT library_ids FROM `+table+` WHERE id = $1`, id).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if (got == nil) != (want == nil) || !slices.Equal(got, want) {
		t.Fatalf("%s %d library_ids = %#v, want %#v", table, id, got, want)
	}
}

// TestDeletingLibraryPrunesAccessPolicyReferencesPostgres deletes libraries
// that access groups, account overrides and invitations name, against the
// migrated schema in a transaction that is rolled back. The deleted IDs leave
// every list, the surviving ones keep their order, a list left with nothing
// stays an empty restriction rather than widening to every library, and NULL
// stays NULL.
func TestDeletingLibraryPrunesAccessPolicyReferencesPostgres(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	conn, err := pgx.Connect(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close(context.Background()) })
	tx, err := conn.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })

	folder := func(name string) int32 {
		t.Helper()
		var id int32
		if err := tx.QueryRow(t.Context(), `INSERT INTO media_folders (type, name) VALUES ('movies', $1) RETURNING id`, name).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	gone, alsoGone, kept := folder("access prune gone"), folder("access prune also gone"), folder("access prune kept")
	insert := func(query string, args ...any) int64 {
		t.Helper()
		var id int64
		if err := tx.QueryRow(t.Context(), query, args...).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	group := func(name string, ids []int32) int64 {
		return insert(`INSERT INTO access_groups (name, library_ids) VALUES ($1, $2) RETURNING id`, name, ids)
	}
	user := func(name string, ids []int32) int64 {
		return insert(`INSERT INTO users (username, role, library_ids) VALUES ($1, 'user', $2) RETURNING id`, name, ids)
	}
	mixedGroup := group("access prune mixed", []int32{gone, kept, alsoGone})
	onlyGoneGroup := group("access prune only gone", []int32{gone})
	allGroup := group("access prune all", nil)
	untouchedGroup := group("access prune untouched", []int32{kept})
	mixedUser := user("access-prune-mixed", []int32{alsoGone, kept})
	onlyGoneUser := user("access-prune-only-gone", []int32{gone, alsoGone})
	inheritUser := user("access-prune-inherit", nil)
	invitation := insert(`INSERT INTO invitations (email, token_hash, library_ids, invited_by, expires_at)
		VALUES ('access-prune@example.test', 'access-prune-token', $1, $2, now() + interval '1 day') RETURNING id`,
		[]int32{kept, gone}, mixedUser)

	revision := func(id int64) int64 {
		t.Helper()
		var rev int64
		if err := tx.QueryRow(t.Context(), `SELECT configuration_revision FROM access_groups WHERE id = $1`, id).Scan(&rev); err != nil {
			t.Fatal(err)
		}
		return rev
	}
	mixedRevision, untouchedRevision := revision(mixedGroup), revision(untouchedGroup)

	if _, err := tx.Exec(t.Context(), `DELETE FROM media_folders WHERE id = ANY($1)`, []int32{gone, alsoGone}); err != nil {
		t.Fatal(err)
	}

	requireLibraryIDs(t, tx, "access_groups", mixedGroup, []int32{kept})
	requireLibraryIDs(t, tx, "access_groups", onlyGoneGroup, []int32{})
	requireLibraryIDs(t, tx, "access_groups", allGroup, nil)
	requireLibraryIDs(t, tx, "access_groups", untouchedGroup, []int32{kept})
	requireLibraryIDs(t, tx, "users", mixedUser, []int32{kept})
	requireLibraryIDs(t, tx, "users", onlyGoneUser, []int32{})
	requireLibraryIDs(t, tx, "users", inheritUser, nil)
	requireLibraryIDs(t, tx, "invitations", invitation, []int32{kept})

	// An edited group gets a new revision, so an admin form opened before the
	// delete reports a conflict instead of saving the deleted library back.
	if revision(mixedGroup) == mixedRevision {
		t.Fatal("pruned group kept its configuration revision")
	}
	if revision(untouchedGroup) != untouchedRevision {
		t.Fatal("group without a deleted library got a new configuration revision")
	}

	// A write naming a library that does not exist, from any API, keeps only
	// the libraries that do.
	missing := gone
	written := group("access prune written", []int32{kept, missing})
	requireLibraryIDs(t, tx, "access_groups", written, []int32{kept})
	if _, err := tx.Exec(t.Context(), `UPDATE users SET library_ids = $1 WHERE id = $2`, []int32{missing}, inheritUser); err != nil {
		t.Fatal(err)
	}
	requireLibraryIDs(t, tx, "users", inheritUser, []int32{})
}
