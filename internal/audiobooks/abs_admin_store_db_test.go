package audiobooks

import (
	"context"
	"fmt"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// TestABSAdminStoreDB covers the reads behind the Audiobookshelf admin
// routes and the issues clean-up: genres list once each in the order books
// were added, leaving out books in no audiobook library; genre and narrator
// lookups return each book's genres, narrators in credit order and locks;
// removing issues takes out only books without a present file, deleting
// the one with no file rows; and running scans are listed.
func TestABSAdminStoreDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("connect test database: %v", err)
	}
	t.Cleanup(pool.Close)

	suffix := time.Now().UnixNano()
	name := fmt.Sprintf("abs-admin-%d", suffix)
	id := func(s string) string { return name + "-" + s }
	genre := func(s string) string { return fmt.Sprintf("%s %d", s, suffix) }
	// first and second are in the library; fileless has no file and missing
	// only a missing one; stray is in no library.
	first, second, fileless, missing, stray := id("first"), id("second"), id("fileless"), id("missing"), id("stray")
	books := []string{first, second, fileless, missing, stray}
	personID := suffix % 1_000_000_000_000

	var folderID int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('audiobooks', $1, true) RETURNING id`, name).Scan(&folderID); err != nil {
		t.Fatalf("seed folder: %v", err)
	}
	t.Cleanup(func() {
		ctx := context.Background()
		_, _ = pool.Exec(ctx, `DELETE FROM scan_runs WHERE media_folder_id = $1`, folderID)
		_, _ = pool.Exec(ctx, `DELETE FROM media_items WHERE content_id = ANY($1)`, books)
		_, _ = pool.Exec(ctx, `DELETE FROM people WHERE id IN ($1::bigint, $1::bigint + 1)`, personID)
		_, _ = pool.Exec(ctx, `DELETE FROM media_folders WHERE id = $1`, folderID)
	})
	now := time.Now()
	for _, stmt := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO media_items (content_id, type, title, status, genres, locked_fields, created_at) VALUES
			($1, 'audiobook', 'First', 'local', ARRAY[$6, $7], '{0}', $11::timestamptz - interval '3 hours'),
			($2, 'audiobook', 'Second', 'local', ARRAY[$8, $6], '{}', $11::timestamptz - interval '2 hours'),
			($3, 'audiobook', 'Fileless', 'local', ARRAY[$9], '{}', $11::timestamptz - interval '1 hour'),
			($4, 'audiobook', 'Missing', 'local', '{}', '{}', $11),
			($5, 'audiobook', 'Stray', 'local', ARRAY[$10], '{}', $11)`,
			[]any{first, second, fileless, missing, stray, genre("Speech"), genre("Drama"), genre("Science"), genre("Poetry"), genre("Stray"), now}},
		{`INSERT INTO media_item_libraries (content_id, media_folder_id) SELECT unnest($1::text[]), $2`, []any{[]string{first, second, fileless, missing}, folderID}},
		{`INSERT INTO media_files (content_id, media_folder_id, file_path, file_size, duration, missing_since) VALUES
			($1, $4, $5 || '/first.m4b', 100, 60, NULL),
			($2, $4, $5 || '/second.m4b', 100, 60, NULL),
			($3, $4, $5 || '/missing.mp3', 100, 60, now())`, []any{first, second, missing, folderID, name}},
		{`INSERT INTO people (id, name) VALUES ($1::bigint, $2), ($1::bigint + 1, $3)`, []any{personID, "Ann " + name, "Bo " + name}},
		// First credits Bo then Ann, second only Ann; Ann also authors first.
		{`INSERT INTO item_people (id, content_id, person_id, kind, sort_order) VALUES
			($3::bigint + 2, $1, $3::bigint + 1, 8, 0), ($3::bigint + 3, $1, $3::bigint, 8, 1),
			($3::bigint + 4, $1, $3::bigint, 7, 0), ($3::bigint + 5, $2, $3::bigint, 8, 0)`, []any{first, second, personID}},
		{`INSERT INTO scan_runs (id, media_folder_id, mode, status, started_at) VALUES
			($1 || '-run', $2, 'library', 'running', now()), ($1 || '-done', $2, 'library', 'completed', now())`, []any{name, folderID}},
	} {
		if _, err := pool.Exec(ctx, stmt.sql, stmt.args...); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	store := &ABSAdminStore{Pool: pool}
	f := absAdminFixture{
		store: store, pool: pool, folderID: folderID, name: name,
		first: first, second: second, fileless: fileless, missing: missing, genre: genre,
	}
	t.Run("reads", func(t *testing.T) { checkABSAdminReads(t, f) })
	t.Run("issues", func(t *testing.T) { checkABSAdminIssues(t, f) })
}

type absAdminFixture struct {
	store                            *ABSAdminStore
	pool                             *pgxpool.Pool
	folderID                         int
	name                             string
	first, second, fileless, missing string
	genre                            func(string) string
}

func checkABSAdminReads(t *testing.T, f absAdminFixture) {
	ctx := t.Context()
	store, folderID, name, first, second, genre := f.store, f.folderID, f.name, f.first, f.second, f.genre
	genres, err := store.ListBookGenres(ctx)
	if err != nil {
		t.Fatalf("ListBookGenres: %v", err)
	}
	var ours []string
	for _, g := range genres {
		if slices.Contains([]string{genre("Speech"), genre("Drama"), genre("Science"), genre("Poetry"), genre("Stray")}, g) {
			ours = append(ours, g)
		}
	}
	if want := []string{genre("Speech"), genre("Drama"), genre("Science"), genre("Poetry")}; !slices.Equal(ours, want) {
		t.Errorf("genres = %v, want %v", ours, want)
	}

	withGenre, err := store.BooksWithGenres(ctx, []string{genre("Speech"), genre("Stray")})
	if err != nil || len(withGenre) != 2 || withGenre[0].ContentID != first || withGenre[1].ContentID != second {
		t.Fatalf("books with genres = %+v (err %v), want first and second", withGenre, err)
	}
	if b := withGenre[0]; !slices.Equal(b.Genres, []string{genre("Speech"), genre("Drama")}) || !slices.Equal(b.Locked, []int{0}) ||
		!slices.Equal(b.Narrators, []string{"Bo " + name, "Ann " + name}) {
		t.Errorf("first = %+v, want its genres, lock and narrators in credit order", b)
	}

	withNarrator, err := store.BooksWithNarrator(ctx, int64(folderID), "Ann "+name)
	if err != nil || len(withNarrator) != 2 {
		t.Errorf("books narrated by Ann = %+v (err %v), want first and second", withNarrator, err)
	}
	if none, err := store.BooksWithNarrator(ctx, int64(folderID), "Nobody "+name); err != nil || len(none) != 0 {
		t.Errorf("books narrated by nobody = %+v (err %v)", none, err)
	}

	scans, err := store.ListActiveScans(ctx)
	if err != nil {
		t.Fatalf("ListActiveScans: %v", err)
	}
	var running []string
	for _, s := range scans {
		if s.LibraryID == int64(folderID) {
			running = append(running, s.ID)
		}
	}
	if !slices.Equal(running, []string{name + "-run"}) {
		t.Errorf("running scans = %v, want only the running one", running)
	}

}

func checkABSAdminIssues(t *testing.T, f absAdminFixture) {
	ctx := t.Context()
	store, pool, folderID, first, second, fileless, missing := f.store, f.pool, f.folderID, f.first, f.second, f.fileless, f.missing
	removed, err := store.RemoveIssueBooks(ctx, int64(folderID))
	if err != nil || removed != 2 {
		t.Fatalf("RemoveIssueBooks = %d (err %v), want the two books without a present file", removed, err)
	}
	var members []string
	if err := pool.QueryRow(ctx, `SELECT COALESCE(array_agg(content_id ORDER BY content_id), '{}') FROM media_item_libraries WHERE media_folder_id = $1`, folderID).Scan(&members); err != nil {
		t.Fatal(err)
	}
	if want := []string{first, second}; !slices.Equal(members, want) {
		t.Errorf("library members = %v, want %v", members, want)
	}
	var items []string
	if err := pool.QueryRow(ctx, `SELECT COALESCE(array_agg(content_id ORDER BY content_id), '{}') FROM media_items WHERE content_id = ANY($1)`, []string{fileless, missing}).Scan(&items); err != nil {
		t.Fatal(err)
	}
	// The book with only a missing file keeps its item and file rows, as
	// Silo's reconciliation leaves it for the file removal grace; the one
	// without files is deleted.
	if !slices.Equal(items, []string{missing}) {
		t.Errorf("remaining issue items = %v, want only the one with a missing file", items)
	}
}
