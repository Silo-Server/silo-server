package scanner

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
)

func writeBookFile(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o644)
}

// TestEbookWithMissingFileIsHeldForRemovalGraceDB covers an ebook whose only
// file goes missing. The removal grace holds the item with the reader's
// progress, settings and annotations, and keeps it out of listings. The file
// returning at its path within the grace brings back the same item with that
// state, and a sweep after the grace deletes the item.
func TestEbookWithMissingFileIsHeldForRemovalGraceDB(t *testing.T) {
	pool := newScannerTestPool(t)

	t.Run("held, returns at its path, then deleted after the grace", func(t *testing.T) {
		c := newHeldEbookCase(t, pool, filepath.Join("Held Book", "book.epub"))
		contentID, fileID := c.seedReaderState(t)
		if _, err := pool.Exec(t.Context(), `INSERT INTO user_favorites (user_id, profile_id, media_item_id) VALUES ($1, 'p1', $2)`, c.userID, contentID); err != nil {
			t.Fatal(err)
		}
		c.requireSeenBy(t, contentID, heldEbookViewerSurfaces)

		if err := os.Remove(c.book); err != nil {
			t.Fatal(err)
		}
		c.scan(t)
		c.requireHeld(t, contentID, fileID)
		c.requireSeenBy(t, contentID, nil)

		if err := writeBookFile(c.book, c.data); err != nil {
			t.Fatal(err)
		}
		c.scan(t)
		if got := c.contentIDAt(t, c.book); got != contentID {
			t.Fatalf("returned book content id = %q, want %q", got, contentID)
		}
		if n := c.count(t, `SELECT count(*) FROM media_item_libraries WHERE content_id = $1`, contentID); n != 1 {
			t.Fatalf("returned book memberships = %d, want 1", n)
		}
		if n := c.readerStateRows(t, contentID, fileID); n != 3 {
			t.Fatalf("returned book reader state rows = %d, want 3", n)
		}
		if n := c.listed(t, contentID); n != 1 {
			t.Fatalf("returned book listed %d times, want 1", n)
		}
		c.requireSeenBy(t, contentID, heldEbookViewerSurfaces)

		if err := os.Remove(c.book); err != nil {
			t.Fatal(err)
		}
		c.scan(t)
		c.requireHeld(t, contentID, fileID)
		if _, err := pool.Exec(t.Context(), `UPDATE media_files SET missing_since = now() - interval '2 hours' WHERE file_path = $1`, c.book); err != nil {
			t.Fatal(err)
		}
		c.scan(t)
		if n := c.count(t, `SELECT count(*) FROM media_items WHERE content_id = $1`, contentID); n != 0 {
			t.Fatal("book still exists after the grace")
		}
		if n := c.readerStateRows(t, contentID, fileID); n != 0 {
			t.Fatalf("reader state rows after the grace = %d, want 0", n)
		}
	})
}

func TestEbookRenameKeepsReaderStateDB(t *testing.T) {
	pool := newScannerTestPool(t)
	for _, order := range []string{"full scan", "delete first", "create first"} {
		t.Run(order, func(t *testing.T) {
			c := newHeldEbookCase(t, pool, filepath.Join("Before", "book.epub"))
			contentID, fileID := c.seedReaderState(t)
			var addedAt time.Time
			if err := pool.QueryRow(t.Context(), `SELECT first_seen_at FROM media_item_libraries WHERE content_id = $1 AND media_folder_id = $2`, contentID, c.folder.ID).Scan(&addedAt); err != nil {
				t.Fatalf("read added date: %v", err)
			}
			oldPath, newPath := c.book, filepath.Join(c.folder.Paths[0], "Renamed.epub")
			renamed := newPath
			if order == "delete first" {
				oldPath, newPath = filepath.Dir(c.book), filepath.Join(c.folder.Paths[0], "Renamed Folder")
				renamed = filepath.Join(newPath, filepath.Base(c.book))
			}
			if err := os.Rename(oldPath, newPath); err != nil {
				t.Fatal(err)
			}
			switch order {
			case "full scan":
				c.scan(t)
			case "delete first":
				c.scanFile(t, c.book)
				c.requireHeld(t, contentID, fileID)
				c.scanFile(t, renamed)
			case "create first":
				c.scanFile(t, renamed)
				c.requireMoved(t, renamed, contentID, fileID, addedAt)
				c.scanFile(t, c.book)
			}
			c.requireMoved(t, renamed, contentID, fileID, addedAt)
		})
	}
}

func (c heldEbookCase) requireMoved(t *testing.T, renamed, contentID string, fileID int, addedAt time.Time) {
	t.Helper()
	if got := c.contentIDAt(t, renamed); got != contentID {
		t.Fatalf("renamed ebook content ID = %q, want %q", got, contentID)
	}
	if n := c.count(t, `SELECT count(*) FROM media_files
		WHERE id = $1 AND content_id = $2 AND file_path = $3 AND missing_since IS NULL
		AND canonical_root_path = $3 AND observed_root_path = $3 AND media_folder_id = $4`,
		fileID, contentID, renamed, c.folder.ID); n != 1 {
		t.Fatal("original file row is not present at the new path")
	}
	if n := c.count(t, `SELECT count(*) FROM media_files WHERE file_path = $1`, c.book); n != 0 {
		t.Fatal("a file row remains at the old path")
	}
	if n := c.count(t, `SELECT count(*) FROM media_item_libraries WHERE content_id = $1 AND media_folder_id = $2 AND first_seen_at = $3`, contentID, c.folder.ID, addedAt); n != 1 {
		t.Fatal("renamed ebook is missing its membership or added date")
	}
	if n := c.count(t, `SELECT count(DISTINCT content_id) FROM media_files WHERE media_folder_id = $1
		AND content_group_key = (SELECT content_group_key FROM media_files WHERE id = $2)`, c.folder.ID, fileID); n != 1 {
		t.Fatalf("ebook item count for the group = %d, want 1", n)
	}
	if n := c.count(t, `SELECT
		(SELECT count(*) FROM ebook_reader_progress WHERE user_id = $1 AND content_id = $2 AND file_id = $3
			AND location = 'epubcfi(/6/4)' AND progress = 0.4) +
		(SELECT count(*) FROM ebook_reader_config WHERE user_id = $1 AND content_id = $2 AND config = '{"font_size":18}') +
		(SELECT count(*) FROM ebook_reader_annotations WHERE user_id = $1 AND content_id = $2 AND kind = 'highlight'
			AND cfi_range = 'epubcfi(/6/4!/4/2,/1:0,/1:5)')`, c.userID, contentID, fileID); n != 3 {
		t.Fatalf("unchanged reader state rows = %d, want 3", n)
	}
}

func (c heldEbookCase) scanFile(t *testing.T, path string) {
	t.Helper()
	if err := c.scanner.ScanFile(t.Context(), path, c.folder); err != nil {
		t.Fatalf("scan file %s: %v", path, err)
	}
}

func (c heldEbookCase) requireSeparate(t *testing.T, newPath, contentID string, fileID int) {
	t.Helper()
	if got := c.contentIDAt(t, newPath); got == contentID {
		t.Fatalf("new file took the old item %q", got)
	}
	if n := c.count(t, `SELECT count(*) FROM media_files WHERE id = $1 AND content_id = $2 AND file_path = $3`, fileID, contentID, c.book); n != 1 {
		t.Fatal("new file took the original file row")
	}
	if n := c.readerStateRows(t, contentID, fileID); n != 3 {
		t.Fatalf("original reader state row count = %d, want 3", n)
	}
}

// heldEbookCase is an ebook library holding one other book and the book a
// removal-grace test removes.
type heldEbookCase struct {
	pool    *pgxpool.Pool
	folder  *models.MediaFolder
	scanner *Scanner
	userID  int
	book    string
	data    []byte
}

func newHeldEbookCase(t *testing.T, pool *pgxpool.Pool, bookRel string) heldEbookCase {
	t.Helper()
	return newHeldEbookCaseWithData(t, pool, bookRel, testEbookBytes(t, "Held Book", "Hal Writer"))
}

func newHeldEbookCaseWithData(t *testing.T, pool *pgxpool.Pool, bookRel string, data []byte) heldEbookCase {
	t.Helper()
	name := fmt.Sprintf("held-ebook-%d", time.Now().UnixNano())
	folderID := seedDeadRootTestFolder(t, pool, "ebooks", name)
	var userID int
	if err := pool.QueryRow(t.Context(), `INSERT INTO users (username, role) VALUES ($1, 'user') RETURNING id`, name).Scan(&userID); err != nil {
		t.Fatalf("seed user: %v", err)
	}
	t.Cleanup(func() {
		bg := context.Background()
		_, _ = pool.Exec(bg, `DELETE FROM media_items WHERE content_id IN (
			SELECT content_id FROM media_files WHERE media_folder_id = $1
			UNION SELECT content_id FROM media_item_libraries WHERE media_folder_id = $1)`, folderID)
		_, _ = pool.Exec(bg, `DELETE FROM users WHERE id = $1`, userID)
	})
	root := t.TempDir()
	c := heldEbookCase{
		pool:    pool,
		folder:  bookTestFolder(models.MediaFolder{ID: folderID, Type: "ebooks", Paths: []string{root}}),
		scanner: NewScanner(NewFileRepository(pool), "ffprobe", nil, 2, false, time.Hour),
		userID:  userID,
		book:    filepath.Join(root, bookRel),
		data:    data,
	}
	// Another book keeps the root from looking like a lost mount once the
	// held book is gone.
	if err := writeBookFile(filepath.Join(root, "Other Book.epub"), testEbookBytes(t, "Other Book", "Olga Other")); err != nil {
		t.Fatal(err)
	}
	if err := writeBookFile(c.book, c.data); err != nil {
		t.Fatal(err)
	}
	c.scan(t)
	return c
}

func (c heldEbookCase) scan(t *testing.T) {
	t.Helper()
	if _, err := c.scanner.ScanEbookFolder(t.Context(), c.folder); err != nil {
		t.Fatalf("library scan: %v", err)
	}
}

func (c heldEbookCase) count(t *testing.T, query string, args ...any) int {
	t.Helper()
	var n int
	if err := c.pool.QueryRow(t.Context(), query, args...).Scan(&n); err != nil {
		t.Fatalf("count: %v", err)
	}
	return n
}

func (c heldEbookCase) contentIDAt(t *testing.T, path string) string {
	t.Helper()
	var contentID string
	if err := c.pool.QueryRow(t.Context(), `SELECT COALESCE(content_id, '') FROM media_files WHERE file_path = $1`, path).Scan(&contentID); err != nil {
		t.Fatalf("read file row %s: %v", path, err)
	}
	return contentID
}

// seedReaderState gives the book reading progress, reader settings and a
// highlight, and returns its content and file IDs.
func (c heldEbookCase) seedReaderState(t *testing.T) (string, int) {
	t.Helper()
	var contentID string
	var fileID int
	if err := c.pool.QueryRow(t.Context(), `SELECT content_id, id FROM media_files WHERE file_path = $1`, c.book).Scan(&contentID, &fileID); err != nil {
		t.Fatalf("read indexed book: %v", err)
	}
	for _, stmt := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO ebook_reader_progress (user_id, profile_id, content_id, file_id, location, progress) VALUES ($1, 'p1', $2, $3, 'epubcfi(/6/4)', 0.4)`, []any{c.userID, contentID, fileID}},
		{`INSERT INTO ebook_reader_config (user_id, profile_id, content_id, config) VALUES ($1, 'p1', $2, '{"font_size":18}')`, []any{c.userID, contentID}},
		{`INSERT INTO ebook_reader_annotations (id, user_id, profile_id, content_id, kind, cfi_range) VALUES ($2 || '-note', $1, 'p1', $2, 'highlight', 'epubcfi(/6/4!/4/2,/1:0,/1:5)')`, []any{c.userID, contentID}},
	} {
		if _, err := c.pool.Exec(t.Context(), stmt.sql, stmt.args...); err != nil {
			t.Fatalf("seed reader state: %v", err)
		}
	}
	return contentID, fileID
}

// readerStateRows counts the book's progress (still on fileID), settings and
// annotation rows.
func (c heldEbookCase) readerStateRows(t *testing.T, contentID string, fileID int) int {
	t.Helper()
	return c.count(t, `SELECT
		(SELECT count(*) FROM ebook_reader_progress WHERE content_id = $1 AND file_id = $2) +
		(SELECT count(*) FROM ebook_reader_config WHERE content_id = $1) +
		(SELECT count(*) FROM ebook_reader_annotations WHERE content_id = $1)`, contentID, fileID)
}

// listed counts the book in a listing that names no library, for an
// unrestricted viewer.
func (c heldEbookCase) listed(t *testing.T, contentID string) int {
	t.Helper()
	items, err := catalog.NewItemRepository(c.pool).GetListedByIDsWithAccess(t.Context(), []string{contentID}, catalog.AccessFilter{})
	if err != nil {
		t.Fatalf("list book: %v", err)
	}
	return len(items)
}

// heldEbookViewerSurfaces are the places requireSeenBy looks for a book.
var heldEbookViewerSurfaces = []string{"search", "search hits", "favorites"}

// requireSeenBy checks the places an unrestricted viewer meets the book, as
// the profile p1 of the case's user: PostgreSQL search, the read that loads
// Meilisearch hits, and the favorites page. The book must appear in exactly
// want.
func (c heldEbookCase) requireSeenBy(t *testing.T, contentID string, want []string) {
	t.Helper()
	ctx := t.Context()
	viewer := catalog.AccessFilter{UserID: c.userID, ProfileID: "p1"}
	var got []string
	items, _, _, _, err := catalog.NewItemRepository(c.pool).SearchPage(ctx, "Held Book", []string{"ebook"}, 100, 0, viewer, false)
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	if slices.ContainsFunc(items, func(item *models.MediaItem) bool { return item.ContentID == contentID }) {
		got = append(got, "search")
	}
	hits, err := catalog.NewItemRepository(c.pool).GetSearchItemsByIDsWithAccess(ctx, []string{contentID}, viewer)
	if err != nil {
		t.Fatalf("load search hits: %v", err)
	}
	if len(hits) > 0 {
		got = append(got, "search hits")
	}
	rows, err := catalog.NewItemRepository(c.pool).ListVisiblePersonalPage(ctx, catalog.PersonalListFavorites, c.userID, "p1", viewer, nil, 10)
	if err != nil {
		t.Fatalf("favorites page: %v", err)
	}
	if slices.ContainsFunc(rows, func(row catalog.PersonalListRow) bool { return row.MediaItemID == contentID }) {
		got = append(got, "favorites")
	}
	if !slices.Equal(got, want) {
		t.Fatalf("book seen by %v, want %v", got, want)
	}
}

// requireHeld checks that the book exists in no library with its file row
// missing and its reader state intact, and that listings leave it out.
func (c heldEbookCase) requireHeld(t *testing.T, contentID string, fileID int) {
	t.Helper()
	if n := c.count(t, `SELECT count(*) FROM media_items WHERE content_id = $1`, contentID); n != 1 {
		t.Fatal("book deleted, want it held for the removal grace")
	}
	if n := c.count(t, `SELECT count(*) FROM media_item_libraries WHERE content_id = $1`, contentID); n != 0 {
		t.Fatalf("held book memberships = %d, want 0", n)
	}
	if n := c.count(t, `SELECT count(*) FROM media_files WHERE id = $1 AND missing_since IS NOT NULL`, fileID); n != 1 {
		t.Fatal("held book's file row is not marked missing")
	}
	if n := c.readerStateRows(t, contentID, fileID); n != 3 {
		t.Fatalf("held book reader state rows = %d, want 3", n)
	}
	if n := c.listed(t, contentID); n != 0 {
		t.Fatalf("held book listed %d times, want 0", n)
	}
}

const testEbookISBN = "9780441172719"

func isbnEbookBytes(t *testing.T, title string) []byte {
	t.Helper()
	return testEbookBytesWithMetadata(t, title, "Hal Writer", `<dc:identifier>`+testEbookISBN+`</dc:identifier>`)
}

func testEbookBytes(t *testing.T, title, author string) []byte {
	t.Helper()
	return testEbookBytesWithMetadata(t, title, author, "")
}

func testEbookBytesWithMetadata(t *testing.T, title, author, metadata string) []byte {
	t.Helper()
	data, err := os.ReadFile(writeTestEPUBWithOPFBytes(t, []byte(`<?xml version="1.0" encoding="UTF-8"?>
<package xmlns:dc="http://purl.org/dc/elements/1.1/" xmlns:opf="http://www.idpf.org/2007/opf">
  <metadata>
    <dc:title>`+title+`</dc:title>
    <dc:creator>`+author+`</dc:creator>
    `+metadata+`
  </metadata>
</package>`)))
	if err != nil {
		t.Fatal(err)
	}
	return data
}
