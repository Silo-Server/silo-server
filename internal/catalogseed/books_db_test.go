package catalogseed

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
)

func newBookSeedTest(t *testing.T) (*pgxpool.Pool, *catalog.FolderRepository) {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	pool, err := pgxpool.New(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool, catalog.NewFolderRepository(pool)
}

// A book hidden because its format is off is exported with its library and
// added date, and an import hides it again. Without its library, a viewer
// could open it by ID on the new server.
func TestHiddenBooksSurviveExportAndImportDB(t *testing.T) {
	pool, folders := newBookSeedTest(t)
	ctx := t.Context()
	root := t.TempDir()
	run := time.Now().UnixNano()
	audiobook, ebook := fmt.Sprintf("seed-books-%d-audio", run), fmt.Sprintf("seed-books-%d-ebook", run)
	removeAll := func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id IN (SELECT media_folder_id FROM media_folder_paths WHERE path = $1)`, root)
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id IN ($1, $2)`, audiobook, ebook)
	}
	t.Cleanup(removeAll)

	library, err := folders.Create(ctx, catalog.CreateFolderInput{Name: "Seed Books", Type: "books", Paths: []string{root}})
	if err != nil {
		t.Fatal(err)
	}
	added := time.Date(2025, time.March, 1, 12, 0, 0, 0, time.UTC)
	for _, stmt := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO media_items (content_id, type, title, status) VALUES ($1, 'audiobook', 'Heard', 'local'), ($2, 'ebook', 'Read', 'local')`, []any{audiobook, ebook}},
		{`INSERT INTO media_item_libraries (content_id, media_folder_id, first_seen_at) VALUES ($1, $3, $4), ($2, $3, $4)`, []any{audiobook, ebook, library.ID, added}},
		{`INSERT INTO media_files (media_folder_id, content_id, file_path, file_size) VALUES ($1, $2, $3, 1)`, []any{library.ID, ebook, filepath.Join(root, "Read.epub")}},
	} {
		if _, err := pool.Exec(ctx, stmt.sql, stmt.args...); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := folders.Update(ctx, library.ID, catalog.UpdateFolderInput{BookFormats: &[]string{"audiobook"}}); err != nil {
		t.Fatal(err)
	}

	service := NewService(pool, catalog.NewPersonRepository(pool), nil)
	var bundle bytes.Buffer
	var last ExportProgress
	summary, err := service.ExportToWriter(ctx, &bundle, ExportOptions{LibraryIDs: []int{library.ID}}, func(p ExportProgress) { last = p })
	if err != nil {
		t.Fatal(err)
	}
	if summary.LibraryLinksExported != 2 || last.Current != last.Total {
		t.Errorf("exported %d links, progress %d of %d; want both books' links and full progress", summary.LibraryLinksExported, last.Current, last.Total)
	}

	removeAll()
	result, err := service.Import(ctx, bundle.Bytes(), ImportOptions{ConflictMode: ConflictModeSkipExisting})
	if err != nil {
		t.Fatal(err)
	}
	if result.LinksCreated != 2 {
		t.Errorf("import reports %d links, want 2", result.LinksCreated)
	}
	var hiddenSince time.Time
	if err := pool.QueryRow(ctx, `SELECT first_seen_at FROM book_format_hidden_items WHERE content_id = $1`, ebook).Scan(&hiddenSince); err != nil || !hiddenSince.Equal(added) {
		t.Errorf("hidden ebook added %v, error %v; want %v", hiddenSince, err, added)
	}
	items := catalog.NewItemRepository(pool)
	if err := items.EnsureAccessible(ctx, ebook, catalog.AccessFilter{}); !errors.Is(err, catalog.ErrItemNotFound) {
		t.Errorf("opening the hidden ebook by ID: %v, want ErrItemNotFound", err)
	}
	if err := items.EnsureAccessible(ctx, audiobook, catalog.AccessFilter{}); err != nil {
		t.Errorf("opening the audiobook: %v", err)
	}
}

// An import that overwrites a library changes its type and formats under the
// same rules as an edit: a book a scan adds meanwhile is hidden too, and a
// library that holds files does not become a books library.
func TestOverwriteImportFollowsBookLibraryRulesDB(t *testing.T) {
	pool, folders := newBookSeedTest(t)
	ctx := t.Context()
	create := func(libraryType string) (int, []string) {
		paths := []string{t.TempDir()}
		library, err := folders.Create(ctx, catalog.CreateFolderInput{Name: "Seed target", Type: libraryType, Paths: paths})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id = $1`, library.ID) })
		return library.ID, paths
	}

	books, paths := create("books")
	ebook := fmt.Sprintf("seed-race-%d", time.Now().UnixNano())
	if _, err := pool.Exec(ctx, `INSERT INTO media_items (content_id, type, title) VALUES ($1, 'ebook', 'Race')`, ebook); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = $1`, ebook) })
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, _, _, err := importLibrary(ctx, tx, LibraryRecord{Type: "books", BookFormats: []string{"audiobook"}, Name: "Seed target", Paths: paths, Enabled: true}, true); err != nil {
		t.Fatal(err)
	}
	added := make(chan error, 1)
	go func() {
		_, err := pool.Exec(ctx, `INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, ebook, books)
		added <- err
	}()
	// The scan's insert either waits for the import or, wrongly, is done.
	for waiting := false; !waiting && len(added) == 0; {
		if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE $1::int = ANY (pg_blocking_pids(pid)))`,
			int(tx.Conn().PgConn().PID())).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-added; err != nil {
		t.Fatal(err)
	}
	var visible bool
	if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM media_item_libraries WHERE content_id = $1)`, ebook).Scan(&visible); err != nil || visible {
		t.Errorf("ebook added during the import is visible: %t, error %v", visible, err)
	}

	movies, paths := create("movies")
	if _, err := pool.Exec(ctx, `INSERT INTO media_files (media_folder_id, file_path, file_size) VALUES ($1, $2, 1)`, movies, filepath.Join(paths[0], "Film.mkv")); err != nil {
		t.Fatal(err)
	}
	tx, err = pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, _, _, err := importLibrary(ctx, tx, LibraryRecord{Type: "books", Name: "Seed target", Paths: paths, Enabled: true}, true); err == nil {
		t.Error("an import turned a movie library that holds files into a books library")
	}
}

// A bundle written by hand, or by a server that did export them, can hold
// books. They arrive without their editions, so the import leaves them out
// with everything that belongs to them.
func TestDropBooksLeavesNothingOfThem(t *testing.T) {
	bundle := &Bundle{
		Items:        []ItemRecord{{ContentID: "w", Type: "book"}, {ContentID: "e", Type: "ebook"}},
		People:       []PersonRecord{{ContentID: "w"}, {ContentID: "e"}},
		Embeddings:   []EmbeddingRecord{{MediaItemID: "w"}, {MediaItemID: "e"}},
		Files:        []FileRecord{{ContentID: "e"}},
		LibraryLinks: []LibraryLinkRecord{{ContentID: "w"}, {ContentID: "e"}},
	}
	dropBooks(bundle)
	if len(bundle.Items) != 1 || len(bundle.People) != 1 || len(bundle.Embeddings) != 1 || len(bundle.Files) != 1 || len(bundle.LibraryLinks) != 1 ||
		bundle.Items[0].ContentID != "e" || bundle.People[0].ContentID != "e" || bundle.Embeddings[0].MediaItemID != "e" || bundle.LibraryLinks[0].ContentID != "e" {
		t.Fatalf("bundle after dropping its books = %+v", bundle)
	}
}

// A bundle carries editions but not the links to their books. Exporting the
// books too would leave the receiving server with empty ones beside those it
// makes itself, so they stay out and the import links the editions.
func TestSeedLeavesBooksToTheReceiverDB(t *testing.T) {
	pool, _ := newBookSeedTest(t)
	ctx := t.Context()
	tag := fmt.Sprintf("seed-books-%d", time.Now().UnixNano())
	workID, editionID := tag+"-work", tag+"-edition"
	var folderID int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name) VALUES ('books', $1) RETURNING id`, tag).Scan(&folderID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id LIKE $1`, tag+"%")
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_folders WHERE name = $1`, tag)
	})
	if _, err := pool.Exec(ctx, `INSERT INTO media_items (content_id, type, title, status) VALUES ($1, 'book', 'Book', 'matched'), ($2, 'audiobook', 'Book', '')`, workID, editionID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO book_editions (edition_content_id, work_content_id, link_source) VALUES ($1, $2, 'single')`, editionID, workID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, editionID, folderID); err != nil {
		t.Fatal(err)
	}

	bundle, err := NewService(pool, nil, nil).Export(ctx, ExportOptions{LibraryIDs: []int{folderID}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `DELETE FROM media_items WHERE content_id = $1`, editionID); err != nil {
		t.Fatal(err)
	}
	var linked []string
	importer := NewService(pool, nil, nil).WithBooks(func(_ context.Context, id string) (string, error) {
		linked = append(linked, id)
		return "", nil
	})
	result, err := importer.Import(ctx, bundle, ImportOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if result.ItemsCreated != 1 || result.LinksCreated != 1 || len(linked) != 1 || linked[0] != editionID {
		t.Fatalf("import created %d items and %d library links and linked %q, want only the edition", result.ItemsCreated, result.LinksCreated, linked)
	}
}
