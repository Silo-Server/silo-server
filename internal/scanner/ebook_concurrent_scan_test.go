package scanner

import (
	"archive/zip"
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
)

// ebookSkipStateSQL matches the ebook and manga skip check, a scan's first
// read after its walk (loadEbookSkipState).
const ebookSkipStateSQL = "mf.observed_root_path = ANY($2)"

// TestScanBookFolderKeepsBookIndexedByConcurrentScanDB covers a library scan
// of an ebook or manga library that walks it while a second book is absent. A
// single-file scan sees that book while the library scan runs: after the walk
// (a new book), or as the library scan marks it missing (a book restored, with
// a new modification time or with its old one, which the single-file scan
// skips as unchanged). The library scan must leave the book present.
func TestScanBookFolderKeepsBookIndexedByConcurrentScanDB(t *testing.T) {
	kinds := []struct {
		kind          string
		first, second string
		content       func(t *testing.T, n int) []byte
		scan          func(context.Context, *Scanner, *models.MediaFolder) error
	}{
		{
			kind: "ebooks", first: "First.epub", second: "Second.epub",
			content: func(t *testing.T, n int) []byte {
				data, err := os.ReadFile(writeTestEPUB(t, []string{fmt.Sprintf("urn:uuid:concurrent-%d", n)}))
				if err != nil {
					t.Fatal(err)
				}
				return data
			},
			scan: func(ctx context.Context, s *Scanner, f *models.MediaFolder) error {
				_, err := s.ScanEbookFolder(ctx, f)
				return err
			},
		},
		{
			kind: "manga", first: "Series/Series 001.cbz", second: "Series/Series 002.cbz",
			content: func(t *testing.T, _ int) []byte { return testCBZ(t) },
			scan: func(ctx context.Context, s *Scanner, f *models.MediaFolder) error {
				_, err := s.ScanMangaFolder(ctx, f)
				return err
			},
		},
	}
	timings := []struct {
		name     string
		restored bool   // the second book was indexed, then removed before the library scan
		oldMtime bool   // the restored book keeps the modification time it was indexed with
		match    string // the library scan query the other scan runs before
	}{
		{name: "new after walk", match: ebookSkipStateSQL},
		{name: "restored while marking", restored: true, match: "SET missing_since = $1"},
		{name: "restored unchanged while marking", restored: true, oldMtime: true, match: "SET missing_since = $1"},
	}
	for _, k := range kinds {
		for _, timing := range timings {
			t.Run(k.kind+"/"+timing.name, func(t *testing.T) {
				pool := newScannerTestPool(t)
				folderID := seedDeadRootTestFolder(t, pool, k.kind, fmt.Sprintf("concurrent-%s-%d", k.kind, time.Now().UnixNano()))
				t.Cleanup(func() {
					bg := context.Background()
					_, _ = pool.Exec(bg, `DELETE FROM media_items WHERE content_id IN (
						SELECT content_id FROM media_files WHERE media_folder_id = $1
						UNION SELECT content_id FROM media_item_libraries WHERE media_folder_id = $1)`, folderID)
				})
				root := t.TempDir()
				folder := &models.MediaFolder{ID: folderID, Type: k.kind, Paths: []string{root}}
				first, second := filepath.Join(root, k.first), filepath.Join(root, k.second)
				if err := writeBookFile(first, k.content(t, 1)); err != nil {
					t.Fatal(err)
				}
				secondData := k.content(t, 2)

				other := NewScanner(NewFileRepository(pool), "ffprobe", nil, 2, false, time.Hour)
				var indexedMtime time.Time
				if timing.restored {
					if err := writeBookFile(second, secondData); err != nil {
						t.Fatal(err)
					}
					if err := k.scan(t.Context(), other, folder); err != nil {
						t.Fatalf("initial scan: %v", err)
					}
					info, err := os.Stat(second)
					if err != nil {
						t.Fatal(err)
					}
					indexedMtime = info.ModTime()
					if err := os.Remove(second); err != nil {
						t.Fatal(err)
					}
				}
				var otherErr error
				ran := false
				s := newHookedScanner(t, "ffprobe", timing.match, func() {
					ran = true
					if otherErr = writeBookFile(second, secondData); otherErr == nil && timing.oldMtime {
						otherErr = os.Chtimes(second, indexedMtime, indexedMtime)
					}
					if otherErr == nil {
						otherErr = other.ScanFile(context.Background(), second, folder)
					}
				})

				if err := k.scan(t.Context(), s, folder); err != nil {
					t.Fatalf("library scan: %v", err)
				}
				if !ran {
					t.Fatalf("the other scan never ran; no query matched %q", timing.match)
				}
				if otherErr != nil {
					t.Fatalf("other scan: %v", otherErr)
				}
				requirePresentFilePaths(t, pool, folderID, first, second)
			})
		}
	}
}

// TestScanFileReconcilesVanishedBookDB covers a single-file scan of a book
// that is gone from disk, with another write to its row between that scan's
// disk check and its mark. When the write is another single-file scan that found
// the book back with its old size and modification time and skipped it as
// unchanged, the book stays present. When the file is still gone, the scan
// checks again and marks it missing.
func TestScanFileReconcilesVanishedBookDB(t *testing.T) {
	for _, tc := range []struct {
		name    string
		restore bool
	}{
		{name: "restored unchanged before the mark", restore: true},
		{name: "row written while still gone"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool := newScannerTestPool(t)
			folderID := seedDeadRootTestFolder(t, pool, "ebooks", fmt.Sprintf("vanishing-ebook-%d", time.Now().UnixNano()))
			t.Cleanup(func() {
				bg := context.Background()
				_, _ = pool.Exec(bg, `DELETE FROM media_items WHERE content_id IN (
					SELECT content_id FROM media_files WHERE media_folder_id = $1
					UNION SELECT content_id FROM media_item_libraries WHERE media_folder_id = $1)`, folderID)
			})
			root := t.TempDir()
			// Without another entry the root would read as a lost mount.
			if err := os.Mkdir(filepath.Join(root, "Other Author"), 0o755); err != nil {
				t.Fatal(err)
			}
			folder := &models.MediaFolder{ID: folderID, Type: "ebooks", Paths: []string{root}}
			book := filepath.Join(root, "Book.epub")
			data, err := os.ReadFile(writeTestEPUB(t, []string{"urn:uuid:vanishing"}))
			if err != nil {
				t.Fatal(err)
			}
			if err := writeBookFile(book, data); err != nil {
				t.Fatal(err)
			}
			other := NewScanner(NewFileRepository(pool), "ffprobe", nil, 2, false, time.Hour)
			if err := other.ScanFile(t.Context(), book, folder); err != nil {
				t.Fatalf("initial scan: %v", err)
			}
			info, err := os.Stat(book)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(book); err != nil {
				t.Fatal(err)
			}
			var otherErr error
			ran := false
			// The vanished-file check loads the row after it found the file gone.
			s := newHookedScanner(t, "ffprobe", "FROM media_files WHERE file_path = $1", func() {
				ran = true
				if !tc.restore {
					_, otherErr = pool.Exec(context.Background(), `UPDATE media_files SET updated_at = now() WHERE file_path = $1`, book)
					return
				}
				if otherErr = writeBookFile(book, data); otherErr == nil {
					otherErr = os.Chtimes(book, info.ModTime(), info.ModTime())
				}
				if otherErr == nil {
					otherErr = other.ScanFile(context.Background(), book, folder)
				}
			})

			if err := s.ScanFile(t.Context(), book, folder); err != nil {
				t.Fatalf("ScanFile: %v", err)
			}
			if !ran {
				t.Fatal("the other write never ran; the vanished file's row was not loaded")
			}
			if otherErr != nil {
				t.Fatalf("other write: %v", otherErr)
			}
			if tc.restore {
				requirePresentFilePaths(t, pool, folderID, book)
			} else {
				requirePresentFilePaths(t, pool, folderID)
			}
		})
	}
}

// requirePresentFilePaths compares the library's present files with want.
func requirePresentFilePaths(t *testing.T, pool *pgxpool.Pool, folderID int, want ...string) {
	t.Helper()
	rows, err := pool.Query(t.Context(), `
		SELECT file_path FROM media_files
		WHERE media_folder_id = $1 AND missing_since IS NULL ORDER BY file_path`, folderID)
	if err != nil {
		t.Fatalf("list present files: %v", err)
	}
	got, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatalf("list present files: %v", err)
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("present files:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func writeBookFile(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o644)
}

// testCBZ returns a two-page comic archive.
func testCBZ(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, name := range []string{"001.jpg", "002.jpg"} {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte("placeholder")); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// ebookMembershipInsertSQL matches insertEbookLibraryMembership, the last
// write that publishes a new book.
const ebookMembershipInsertSQL = "INSERT INTO media_item_libraries (content_id, media_folder_id, first_seen_at)"

// A scan elsewhere in an ebook library must not delete a book another scan is
// still publishing. The publishing scan writes the item and its file row
// before the library membership. A scan of a sibling folder reconciles
// memberships across the whole library, and took the item, which had a file
// row and no membership yet, for an orphan.
func TestScanFileEbookKeepsBookPublishedDuringSiblingScanDB(t *testing.T) {
	pool := newScannerTestPool(t)
	folderID := seedDeadRootTestFolder(t, pool, "ebooks", fmt.Sprintf("concurrent-ebook-%d", time.Now().UnixNano()))
	t.Cleanup(func() {
		bg := context.Background()
		_, _ = pool.Exec(bg, `DELETE FROM media_items WHERE content_id IN (
			SELECT content_id FROM media_files WHERE media_folder_id = $1
			UNION SELECT content_id FROM media_item_libraries WHERE media_folder_id = $1)`, folderID)
	})
	root := t.TempDir()
	folder := &models.MediaFolder{ID: folderID, Type: "ebooks", Paths: []string{root}}
	writeBook := func(dir, title string) string {
		t.Helper()
		data, err := os.ReadFile(writeTestEPUBWithOPFBytes(t, []byte(`<?xml version="1.0" encoding="UTF-8"?>
<package xmlns:dc="http://purl.org/dc/elements/1.1/" xmlns:opf="http://www.idpf.org/2007/opf">
  <metadata>
    <dc:title>`+title+`</dc:title>
    <dc:creator>Concurrent Author</dc:creator>
  </metadata>
</package>`)))
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(root, dir, "book.epub")
		if err := writeBookFile(path, data); err != nil {
			t.Fatal(err)
		}
		return path
	}
	book := writeBook("Published", "Published Title")
	sibling := filepath.Dir(writeBook("Sibling", "Sibling Title"))

	other := NewScanner(NewFileRepository(pool), "ffprobe", nil, 1, false, time.Hour)
	var otherErr error
	ran := false
	publisher := newHookedScanner(t, "ffprobe", ebookMembershipInsertSQL, func() {
		ran = true
		_, otherErr = other.ScanSubtree(context.Background(), folder, sibling)
	})

	if err := publisher.ScanFile(t.Context(), book, folder); err != nil {
		t.Fatalf("ScanFile: %v", err)
	}
	if !ran {
		t.Fatal("the sibling scan never ran; the membership insert was not traced")
	}
	if otherErr != nil {
		t.Fatalf("sibling scan: %v", otherErr)
	}

	var item, membership bool
	if err := pool.QueryRow(t.Context(), `
		SELECT EXISTS (SELECT 1 FROM media_items mi WHERE mi.content_id = mf.content_id),
		       EXISTS (SELECT 1 FROM media_item_libraries mil WHERE mil.content_id = mf.content_id AND mil.media_folder_id = $1)
		FROM media_files mf
		WHERE mf.media_folder_id = $1 AND mf.file_path = $2 AND mf.missing_since IS NULL`,
		folderID, book).Scan(&item, &membership); err != nil {
		t.Fatalf("load the book's present file: %v", err)
	}
	if !item || !membership {
		t.Fatalf("book after both scans: item exists %v, library membership %v; want both", item, membership)
	}
}

// TestEbookWithMissingFileIsHeldForRemovalGraceDB covers an ebook whose only
// file goes missing. The removal grace holds the item with the reader's
// progress, settings and annotations, and keeps it out of listings. The file
// returning at its path within the grace brings back the same item with that
// state, and a sweep after the grace deletes the item. A rename (the
// vanished-file scan of the old path, then scans of the new one) keeps the
// held item and its state for the grace.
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

	t.Run("renamed folder keeps the held book", func(t *testing.T) {
		c := newHeldEbookCase(t, pool, filepath.Join("Hal Writer", "Held Book", "book.epub"))
		contentID, fileID := c.seedReaderState(t)
		oldDir := filepath.Dir(c.book)
		newDir := oldDir + " (2019)"
		if err := os.Rename(oldDir, newDir); err != nil {
			t.Fatal(err)
		}
		renamed := filepath.Join(newDir, "book.epub")
		// The watcher reports the delete first, then the create.
		if err := c.scanner.ScanFile(t.Context(), c.book, c.folder); err != nil {
			t.Fatalf("old path scan: %v", err)
		}
		c.requireHeld(t, contentID, fileID)
		if err := c.scanner.ScanFile(t.Context(), renamed, c.folder); err != nil {
			t.Fatalf("new path scan: %v", err)
		}
		c.scan(t)
		if n := c.count(t, `SELECT count(*) FROM media_items WHERE content_id = $1`, contentID); n != 1 {
			t.Fatal("held book deleted by the new path's scans")
		}
		if n := c.readerStateRows(t, contentID, fileID); n != 3 {
			t.Fatalf("held book reader state rows = %d, want 3", n)
		}
		t.Logf("renamed path indexed as %q; held book %q", c.contentIDAt(t, renamed), contentID)
	})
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
		folder:  &models.MediaFolder{ID: folderID, Type: "ebooks", Paths: []string{root}},
		scanner: NewScanner(NewFileRepository(pool), "ffprobe", nil, 2, false, time.Hour),
		userID:  userID,
		book:    filepath.Join(root, bookRel),
		data:    testEbookBytes(t, "Held Book", "Hal Writer"),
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
	if err := c.scanner.ScanEbookFolder(t.Context(), c.folder); err != nil {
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
var heldEbookViewerSurfaces = []string{"search", "search index", "favorites"}

// requireSeenBy checks the places an unrestricted viewer meets the book, as
// the profile p1 of the case's user: PostgreSQL search, the Meilisearch
// document loader that sync and rebuild use, and the favorites page. The
// book must appear in exactly want.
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
	docs, err := catalog.NewCatalogSearchIndexer(c.pool, nil).LoadDocumentsByIDs(ctx, []string{contentID}, nil, catalog.DefaultMeilisearchEmbedder, false, false)
	if err != nil {
		t.Fatalf("load search document: %v", err)
	}
	if len(docs) > 0 {
		got = append(got, "search index")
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

// testEbookBytes returns an EPUB with the given title and author.
func testEbookBytes(t *testing.T, title, author string) []byte {
	t.Helper()
	data, err := os.ReadFile(writeTestEPUBWithOPFBytes(t, []byte(`<?xml version="1.0" encoding="UTF-8"?>
<package xmlns:dc="http://purl.org/dc/elements/1.1/" xmlns:opf="http://www.idpf.org/2007/opf">
  <metadata>
    <dc:title>`+title+`</dc:title>
    <dc:creator>`+author+`</dc:creator>
  </metadata>
</package>`)))
	if err != nil {
		t.Fatal(err)
	}
	return data
}
