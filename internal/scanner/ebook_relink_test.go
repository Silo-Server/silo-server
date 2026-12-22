package scanner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/models"
)

func TestEbookISBNMoveDB(t *testing.T) {
	pool := newScannerTestPool(t)
	for _, scenario := range []string{"same size", "different size", "another copy still present"} {
		t.Run(scenario, func(t *testing.T) {
			c := newHeldEbookCaseWithData(t, pool, filepath.Join("Before", "book.epub"), isbnEbookBytes(t, "Held Book"))
			contentID, fileID := c.seedReaderState(t)
			root := c.folder.Paths[0]
			if n := c.count(t, `SELECT count(*) FROM media_files WHERE id = $1 AND content_group_key = $2`, fileID, "ebook:isbn:"+testEbookISBN); n != 1 {
				t.Fatal("source was not indexed on the ISBN route")
			}
			if scenario == "another copy still present" {
				copyPath := filepath.Join(root, "Copy.epub")
				if err := writeBookFile(copyPath, c.data); err != nil {
					t.Fatal(err)
				}
				c.scanFile(t, copyPath)
				copyID := c.contentIDAt(t, copyPath)
				if copyID == contentID {
					t.Fatal("copy should have its own item")
				}
				defer func() {
					if c.contentIDAt(t, copyPath) != copyID {
						t.Error("the other copy changed items")
					}
				}()
			}
			newPath := filepath.Join(root, "Moved.epub")
			if scenario == "different size" {
				replacement := isbnEbookBytes(t, "A Different Volume In The Boxed Set")
				if len(replacement) == len(c.data) {
					t.Fatal("replacement unexpectedly has the same size")
				}
				if err := os.Remove(c.book); err != nil {
					t.Fatal(err)
				}
				if err := writeBookFile(newPath, replacement); err != nil {
					t.Fatal(err)
				}
				c.scanFile(t, newPath)
				c.requireSeparate(t, newPath, contentID, fileID)
				return
			}
			if err := os.Rename(c.book, newPath); err != nil {
				t.Fatal(err)
			}
			c.scanFile(t, newPath)
			if n := c.count(t, `SELECT count(*) FROM media_files WHERE id = $1 AND content_id = $2
				AND file_path = $3 AND missing_since IS NULL`, fileID, contentID, newPath); n != 1 {
				t.Fatal("the original file row and item did not move")
			}
			if n := c.readerStateRows(t, contentID, fileID); n != 3 {
				t.Fatalf("reader state rows = %d, want 3", n)
			}
		})
	}
}

func TestEbookMoveLeavesFilesUnderEmptyNestedMountDB(t *testing.T) {
	pool := newScannerTestPool(t)
	for _, order := range []string{"rows present", "rows already missing"} {
		t.Run(order, func(t *testing.T) {
			c := newHeldEbookCase(t, pool, filepath.Join("nas", "Author", "book.epub"))
			contentID, fileID := c.seedReaderState(t)
			root := c.folder.Paths[0]
			mount := filepath.Join(root, "nas")
			otherOldPath := filepath.Join(mount, "Another", "Other.epub")
			if err := writeBookFile(otherOldPath, testEbookBytes(t, "Another Book", "Another Author")); err != nil {
				t.Fatal(err)
			}
			c.scanFile(t, otherOldPath)
			if err := os.Rename(mount, filepath.Join(t.TempDir(), "offline")); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(mount, 0o755); err != nil {
				t.Fatal(err)
			}
			mountTime := time.Now().Add(-time.Hour)
			if err := os.Chtimes(mount, mountTime, mountTime); err != nil {
				t.Fatal(err)
			}
			markedMissing := order == "rows already missing"
			if markedMissing {
				c.scan(t)
			}
			newPath := filepath.Join(root, "Incoming.epub")
			if err := writeBookFile(newPath, c.data); err != nil {
				t.Fatal(err)
			}
			c.scanFile(t, newPath)
			c.requireSeparate(t, newPath, contentID, fileID)
			if n := c.count(t, `SELECT count(*) FROM media_files
				WHERE file_path IN ($1, $2) AND (missing_since IS NOT NULL) = $3`,
				c.book, otherOldPath, markedMissing); n != 2 {
				t.Fatalf("cataloged files with expected missing state = %d, want 2", n)
			}
		})
	}
}

func TestEbookMoveKeepsBothFilesFromEmptiedDirectoryDB(t *testing.T) {
	pool := newScannerTestPool(t)
	for _, order := range []string{"create first", "delete first"} {
		t.Run(order, func(t *testing.T) {
			first := newHeldEbookCase(t, pool, filepath.Join("Before", "First.epub"))
			second := first
			second.book = filepath.Join(filepath.Dir(first.book), "Second.epub")
			second.data = testEbookBytes(t, "Second Book", "Another Author")
			if err := writeBookFile(second.book, second.data); err != nil {
				t.Fatal(err)
			}
			second.scanFile(t, second.book)

			moves := []struct {
				book               heldEbookCase
				destination        string
				contentID          string
				fileID             int
				createdAt, addedAt time.Time
			}{{book: first}, {book: second}}
			ctx := t.Context()
			for i := range moves {
				move := &moves[i]
				move.contentID, move.fileID = move.book.seedReaderState(t)
				// Put the fixture's creation time before the mtime below.
				// The missing markers in delete-first order are newer.
				if err := pool.QueryRow(ctx, `UPDATE media_files SET created_at = now() - interval '2 hours'
					WHERE id = $1 RETURNING created_at`, move.fileID).Scan(&move.createdAt); err != nil {
					t.Fatal(err)
				}
				if err := pool.QueryRow(ctx, `SELECT first_seen_at FROM media_item_libraries
					WHERE content_id = $1 AND media_folder_id = $2`, move.contentID, first.folder.ID).Scan(&move.addedAt); err != nil {
					t.Fatal(err)
				}
				move.destination = filepath.Join(first.folder.Paths[0], filepath.Base(move.book.book))
				if err := os.Rename(move.book.book, move.destination); err != nil {
					t.Fatal(err)
				}
			}
			dirTime := time.Now().Add(-time.Hour)
			if err := os.Chtimes(filepath.Dir(first.book), dirTime, dirTime); err != nil {
				t.Fatal(err)
			}
			if order == "delete first" {
				for _, move := range moves {
					move.book.scanFile(t, move.book.book)
					move.book.requireHeld(t, move.contentID, move.fileID)
				}
			}
			// Both destination files share one scan's directory cache.
			first.scan(t)
			for _, move := range moves {
				move.book.requireMoved(t, move.destination, move.contentID, move.fileID, move.addedAt)
				if n := first.count(t, `SELECT count(*) FROM media_files WHERE id = $1 AND created_at = $2`, move.fileID, move.createdAt); n != 1 {
					t.Fatal("moving the file changed its creation time")
				}
			}
		})
	}
}

func TestEbookMoveCandidateCapDB(t *testing.T) {
	pool := newScannerTestPool(t)
	for _, total := range []int{8, 9} {
		t.Run(strconv.Itoa(total), func(t *testing.T) {
			c := newHeldEbookCase(t, pool, "Before.epub")
			contentID, fileID := c.seedReaderState(t)
			root := c.folder.Paths[0]
			for i := 1; i < total; i++ {
				copyPath := filepath.Join(root, fmt.Sprintf("Copy %d.epub", i))
				if err := writeBookFile(copyPath, c.data); err != nil {
					t.Fatal(err)
				}
				c.scanFile(t, copyPath)
			}
			newPath := filepath.Join(root, "After.epub")
			if err := os.Rename(c.book, newPath); err != nil {
				t.Fatal(err)
			}
			c.scanFile(t, newPath)
			if total == 9 {
				c.requireSeparate(t, newPath, contentID, fileID)
			} else if n := c.count(t, `SELECT count(*) FROM media_files WHERE id = $1 AND file_path = $2`, fileID, newPath); n != 1 {
				t.Fatal("the single absent source did not move at the candidate limit")
			}
		})
	}
}

func TestEbookMoveExcludesMangaChapterDB(t *testing.T) {
	pool := newScannerTestPool(t)
	c := newHeldEbookCase(t, pool, "Chapter.epub")
	contentID, fileID := c.seedReaderState(t)
	seriesID := contentID + "-series"
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = $1`, seriesID)
	})
	if _, err := pool.Exec(t.Context(), `INSERT INTO media_items (content_id, type, title) VALUES ($1, 'manga', 'Series')`, seriesID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(t.Context(), `INSERT INTO manga_chapters (chapter_content_id, series_content_id) VALUES ($1, $2)`, contentID, seriesID); err != nil {
		t.Fatal(err)
	}
	newPath := filepath.Join(c.folder.Paths[0], "Incoming.epub")
	if err := os.Rename(c.book, newPath); err != nil {
		t.Fatal(err)
	}
	c.scanFile(t, newPath)
	c.requireSeparate(t, newPath, contentID, fileID)
}

func TestEbookMoveRechecksCandidatesAfterProbeDB(t *testing.T) {
	pool := newScannerTestPool(t)
	c := newHeldEbookCase(t, pool, "Before.epub")
	contentID, fileID := c.seedReaderState(t)
	rivalPath := filepath.Join(c.folder.Paths[0], "Rival.epub")
	if err := writeBookFile(rivalPath, c.data); err != nil {
		t.Fatal(err)
	}
	c.scanFile(t, rivalPath)
	ctx := t.Context()
	var key string
	if err := pool.QueryRow(ctx, `SELECT content_group_key FROM media_files WHERE id = $1`, fileID).Scan(&key); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE media_files SET content_group_key = 'other' WHERE file_path = $1`, rivalPath); err != nil {
		t.Fatal(err)
	}
	newPath := filepath.Join(c.folder.Paths[0], "After.epub")
	if err := os.Rename(c.book, newPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(rivalPath); err != nil {
		t.Fatal(err)
	}

	groups := newEbookGroupLocks()
	group := groups.mutex(key)
	var ran, held bool
	var updateErr error
	s := newHookedScanner(t, "ffprobe", " FROM media_folders WHERE id = $1", func() {
		ran = true
		if group.TryLock() {
			group.Unlock()
		} else {
			held = true
		}
		// A second source appears after the first candidate query but before
		// the probe. The original row's path and version stay the same.
		_, updateErr = pool.Exec(ctx, `UPDATE media_files SET content_group_key = $1 WHERE file_path = $2`, key, rivalPath)
	})
	if err := s.reconcileEbookFileWithSkipState(ctx, c.folder, newPath, new(int64), nil, groups, nil); err != nil {
		t.Fatal(err)
	}
	if !ran || held || updateErr != nil {
		t.Fatalf("probe hook ran = %t, held group lock = %t, update error = %v", ran, held, updateErr)
	}
	c.requireSeparate(t, newPath, contentID, fileID)
}

func TestEbookMoveIgnoresVersionChangesOnPresentCopyDB(t *testing.T) {
	pool := newScannerTestPool(t)
	c := newHeldEbookCase(t, pool, "Before.epub")
	_, fileID := c.seedReaderState(t)
	root := c.folder.Paths[0]
	copyPath := filepath.Join(root, "Copy.epub")
	if err := writeBookFile(copyPath, c.data); err != nil {
		t.Fatal(err)
	}
	c.scanFile(t, copyPath)
	newPath := filepath.Join(root, "After.epub")
	if err := os.Rename(c.book, newPath); err != nil {
		t.Fatal(err)
	}

	ctx := t.Context()
	cfg := pool.Config()
	var reads int
	var updateErr error
	cfg.ConnConfig.Tracer = ebookMoveQueryHook(func(sql string) {
		if !strings.Contains(sql, "SELECT mf.id, mf.content_id, mf.file_path") {
			return
		}
		reads++
		if reads%2 == 0 {
			// Simulate a scoped scan refreshing a copy after each probe.
			_, updateErr = pool.Exec(ctx, `UPDATE media_files SET updated_at = updated_at + interval '1 second'
				WHERE file_path = $1`, copyPath)
		}
	})
	hookedPool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(hookedPool.Close)
	s := NewScanner(NewFileRepository(hookedPool), "ffprobe", nil, 2, false, time.Hour)
	if err := s.reconcileEbookFileWithSkipState(ctx, c.folder, newPath, new(int64), nil, newEbookGroupLocks(), nil); err != nil {
		t.Fatal(err)
	}
	if updateErr != nil || reads != 2 {
		t.Fatalf("candidate reads = %d, want 2, copy update error = %v", reads, updateErr)
	}
	if n := c.count(t, `SELECT count(*) FROM media_files WHERE id = $1 AND file_path = $2`, fileID, newPath); n != 1 {
		t.Fatal("refreshing the copy prevented the original file from moving")
	}
}

type ebookMoveQueryHook func(string)

func (h ebookMoveQueryHook) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	h(data.SQL)
	return ctx
}

func (ebookMoveQueryHook) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func TestEbookMoveWithNilGroupLocksDB(t *testing.T) {
	c := newHeldEbookCase(t, newScannerTestPool(t), "Before.epub")
	_, fileID := c.seedReaderState(t)
	newPath := filepath.Join(c.folder.Paths[0], "After.epub")
	if err := os.Rename(c.book, newPath); err != nil {
		t.Fatal(err)
	}
	if err := c.scanner.reconcileEbookFileWithSkipState(t.Context(), c.folder, newPath, new(int64), nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	if n := c.count(t, `SELECT count(*) FROM media_files WHERE id = $1 AND file_path = $2`, fileID, newPath); n != 1 {
		t.Fatal("the original file did not move")
	}
}

func TestEbookMoveRetakesGroupLockAfterProbePanicDB(t *testing.T) {
	c := newHeldEbookCase(t, newScannerTestPool(t), "Before.epub")
	ctx := t.Context()
	file := models.MediaFile{
		MediaFolderID: c.folder.ID,
		FilePath:      filepath.Join(c.folder.Paths[0], "After.epub"),
		Container:     "epub",
		FileSize:      int64(len(c.data)),
	}
	if err := c.pool.QueryRow(ctx, `SELECT content_group_key, group_key_version FROM media_files WHERE file_path = $1`, c.book).
		Scan(&file.ContentGroupKey, &file.GroupKeyVersion); err != nil {
		t.Fatal(err)
	}
	group := newEbookGroupLocks().mutex(file.ContentGroupKey)
	group.Lock()
	var caught any
	func() {
		defer func() { caught = recover() }()
		_, _, _ = c.scanner.relinkMovedEbook(ctx, c.folder, file, group, nil) // Panic during the probe.
	}()
	wasUnlocked := group.TryLock()
	group.Unlock()
	if caught == nil || wasUnlocked {
		t.Fatalf("probe panic = %v, lock left unlocked = %t, want a panic with lock held", caught, wasUnlocked)
	}
}

func TestEbookMoveRejectsChangedRowsDB(t *testing.T) {
	pool := newScannerTestPool(t)
	for _, change := range []string{"source updated", "source moved", "destination inserted"} {
		t.Run(change, func(t *testing.T) {
			c := newHeldEbookCase(t, pool, "Before.epub")
			ctx := t.Context()
			repo := c.scanner.fileRepo
			newPath := filepath.Join(c.folder.Paths[0], "After.epub")
			file := models.MediaFile{MediaFolderID: c.folder.ID, FilePath: newPath, Container: "epub", FileSize: int64(len(c.data))}
			if err := pool.QueryRow(ctx, `SELECT content_group_key, group_key_version FROM media_files WHERE file_path = $1`, c.book).
				Scan(&file.ContentGroupKey, &file.GroupKeyVersion); err != nil {
				t.Fatal(err)
			}
			candidates, err := repo.ebookMoveCandidates(ctx, file)
			if err != nil {
				t.Fatal(err)
			}
			if len(candidates) != 1 {
				t.Fatalf("found %d source rows, want 1", len(candidates))
			}
			old := candidates[0]
			wantPath, wantUpdatedAt := c.book, old.updatedAt
			switch change {
			case "source updated":
				if err := repo.MarkMissing(ctx, old.id, old.path, time.Now()); err != nil {
					t.Fatal(err)
				}
				if err := pool.QueryRow(ctx, `SELECT updated_at FROM media_files WHERE id = $1`, old.id).Scan(&wantUpdatedAt); err != nil {
					t.Fatal(err)
				}
				if wantUpdatedAt.Equal(old.updatedAt) {
					t.Fatal("marking the file missing did not change its version")
				}
			case "source moved":
				wantPath = filepath.Join(c.folder.Paths[0], "Elsewhere.epub")
				if _, err := pool.Exec(ctx, `UPDATE media_files SET file_path = $1 WHERE id = $2`, wantPath, old.id); err != nil {
					t.Fatal(err)
				}
			case "destination inserted":
				if err := writeBookFile(newPath, c.data); err != nil {
					t.Fatal(err)
				}
				c.scanFile(t, newPath)
			}
			if err := repo.moveEbookFile(ctx, old, file); !errors.Is(err, errEbookMoveChanged) {
				t.Fatalf("move error = %v, want %v", err, errEbookMoveChanged)
			}
			if n := c.count(t, `SELECT count(*) FROM media_files WHERE id = $1 AND file_path = $2 AND updated_at = $3
				AND (missing_since IS NOT NULL) = $4`, old.id, wantPath, wantUpdatedAt, change == "source updated"); n != 1 {
				t.Fatal("failed move changed the source row")
			}
		})
	}
}
