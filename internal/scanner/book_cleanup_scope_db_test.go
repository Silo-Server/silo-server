package scanner

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
)

func TestAudiobookRejectedFilesCleanupDB(t *testing.T) {
	for _, scan := range []string{"full", "subtree", "sole candidate"} {
		t.Run(scan, func(t *testing.T) {
			pool := newScannerTestPool(t)
			folder, root := newBookCleanupFolder(t, pool, "audiobooks")
			shelf := filepath.Join(root, "Shelf")
			rejected := seedMissingBookForScope(t, pool, folder.ID, "audiobook", filepath.Join(shelf, "Rejected", "Broken.mp3"))
			if _, err := pool.Exec(t.Context(), `UPDATE media_files SET missing_since = NULL WHERE id = $1`, rejected.fileID); err != nil {
				t.Fatal(err)
			}
			if err := writeBookFile(rejected.path, []byte("audio")); err != nil {
				t.Fatal(err)
			}
			if scan != "sole candidate" {
				if err := writeBookFile(filepath.Join(shelf, "Healthy", "Readable.mp3"), []byte("audio")); err != nil {
					t.Fatal(err)
				}
			}
			s := NewScanner(NewFileRepository(pool), bookCleanupProbe(t, 1), nil, 1, true, time.Hour)
			run := func() {
				t.Helper()
				var err error
				if scan == "full" {
					_, err = s.ScanFolder(t.Context(), folder)
				} else {
					_, err = s.ScanSubtree(t.Context(), folder, shelf)
				}
				if scan == "sole candidate" {
					if _, rejected := errors.AsType[*noReadableAudiobookPartError](err); !rejected {
						t.Fatalf("expected the scan to report the rejection, got %v", err)
					}
				} else if err != nil {
					t.Fatal(err)
				}
			}
			// When every book the scan tried was rejected, the probe itself
			// may be what is broken, so the scan cleans nothing up: the book
			// keeps its membership however long its file has been retired.
			allFailed := scan == "sole candidate"
			run()
			assertBookCleanupRows(t, pool, rejected, true, allFailed)
			if _, err := pool.Exec(t.Context(), `
				UPDATE media_files SET missing_since = now() - interval '2 hours' WHERE id = $1
			`, rejected.fileID); err != nil {
				t.Fatal(err)
			}
			run()
			assertBookCleanupRows(t, pool, rejected, allFailed, allFailed)
		})
	}
}

func TestAudiobookCleanupRetiresPublishedAlternatesDB(t *testing.T) {
	pool := newScannerTestPool(t)
	folder, root := newBookCleanupFolder(t, pool, "audiobooks")
	book := filepath.Join(root, "Book")
	alias := filepath.Join(root, "Alias")
	broken := filepath.Join(book, "Broken.mp3")
	good := filepath.Join(book, "Good.mp3")
	for _, path := range []string{broken, good} {
		if err := writeBookFile(path, []byte("audio")); err != nil {
			t.Fatal(err)
		}
	}
	s := NewScanner(NewFileRepository(pool), fakeAudiobookFFprobe(t), nil, 1, true, time.Hour)
	if _, err := s.ScanFolder(t.Context(), folder); err != nil {
		t.Fatal(err)
	}
	physical := canonicalTestPath(t, book)
	if err := os.Symlink(book, alias); err != nil {
		t.Fatal(err)
	}
	aliasPart := filepath.Join(alias, "Good.mp3")
	if _, err := pool.Exec(t.Context(), `
		INSERT INTO media_files (content_id, media_folder_id, file_path, file_size, canonical_root_path, observed_root_path)
		SELECT content_id, media_folder_id, $1, file_size, $2, $3 FROM media_files WHERE file_path = $4
	`, aliasPart, physical, alias, good); err != nil {
		t.Fatal(err)
	}
	if err := writeBookFile(broken, []byte("changed audio")); err != nil {
		t.Fatal(err)
	}
	s.ffprobePath = bookCleanupProbe(t, 1)
	// Start with trash disabled so we can age the committed retirements and
	// exercise their removal on an unchanged-book scan.
	s.emptyTrashAfterScan = false
	if _, err := s.ScanFolder(t.Context(), folder); err != nil {
		t.Fatal(err)
	}
	var retired, present int
	err := pool.QueryRow(t.Context(), `
		SELECT count(*) FILTER (WHERE missing_since IS NOT NULL),
		       count(*) FILTER (WHERE missing_since IS NULL)
		FROM media_files WHERE media_folder_id = $1
	`, folder.ID).Scan(&retired, &present)
	if err != nil || retired != 2 || present != 1 {
		t.Fatalf("after publish, retired/present = %d/%d, want 2/1, error %v", retired, present, err)
	}
	if _, err := pool.Exec(t.Context(), `
		UPDATE media_files SET missing_since = now() - interval '2 hours'
		WHERE media_folder_id = $1 AND missing_since IS NOT NULL
	`, folder.ID); err != nil {
		t.Fatal(err)
	}
	s.emptyTrashAfterScan = true
	if _, err := s.ScanFolder(t.Context(), folder); err != nil {
		t.Fatal(err)
	}
	err = pool.QueryRow(t.Context(), `SELECT count(*) FROM media_files WHERE media_folder_id = $1`, folder.ID).Scan(&present)
	if err != nil || present != 1 {
		t.Fatalf("after grace, file rows = %d, want 1, error %v", present, err)
	}
}

func TestAudiobookCleanupKeepsSeenPathDB(t *testing.T) {
	for _, scan := range []string{"full", "subtree"} {
		t.Run(scan, func(t *testing.T) {
			pool := newScannerTestPool(t)
			folder, root := newBookCleanupFolder(t, pool, "audiobooks")
			shelf := filepath.Join(root, "Shelf")
			seen := seedMissingBookForScope(t, pool, folder.ID, "audiobook", filepath.Join(shelf, "Book", "Seen.mp3"))
			gone := seedMissingBookForScope(t, pool, folder.ID, "audiobook", filepath.Join(shelf, "Gone", "Gone.mp3"))
			if err := writeBookFile(seen.path, []byte("audio")); err != nil {
				t.Fatal(err)
			}
			if _, err := pool.Exec(t.Context(), `
				INSERT INTO media_files (content_id, media_folder_id, file_path, file_size, missing_since)
				VALUES ($1, $2, $3, 4, now() - interval '2 hours')
			`, seen.contentID, folder.ID, filepath.Join(filepath.Dir(seen.path), "Old part.mp3")); err != nil {
				t.Fatal(err)
			}
			ageMissingBookCleanupRows(t, pool, folder.ID)
			var markErr error
			s := newHookedScanner(t, fakeAudiobookFFprobe(t), "AND updated_at < $2 AND (", func() {
				// A different scan can mark the published path missing after
				// this walk saw it. This scan still has to keep the book.
				_, markErr = pool.Exec(t.Context(), `
					UPDATE media_files SET missing_since = now() - interval '2 hours' WHERE id = $1
				`, seen.fileID)
			})
			s.emptyTrashAfterScan = true
			var err error
			if scan == "full" {
				_, err = s.ScanFolder(t.Context(), folder)
			} else {
				_, err = s.ScanSubtree(t.Context(), folder, shelf)
			}
			if err != nil || markErr != nil {
				t.Fatalf("scan error %v, concurrent mark error %v", err, markErr)
			}
			assertBookCleanupRows(t, pool, seen, true, true)
			assertBookCleanupRows(t, pool, gone, false, false)
		})
	}
}

// The generated aliases exceed the bind limit if cleanup adds two parameters
// per alias twice to a statement. The failed parent must also leave nested
// books eligible for cleanup.
func TestAudiobookCleanupBoundsFailedBookProtectionDB(t *testing.T) {
	pool := newScannerTestPool(t)
	folder, root := newBookCleanupFolder(t, pool, "audiobooks")
	shelf := filepath.Join(root, "Shelf")
	book := seedMissingBookForScope(t, pool, folder.ID, "audiobook", filepath.Join(shelf, "Parent", "Broken.mp3"))
	nested := seedMissingBookForScope(t, pool, folder.ID, "audiobook", filepath.Join(shelf, "Parent", "Nested", "Gone.mp3"))
	for _, path := range []string{book.path, filepath.Join(shelf, "Healthy", "Readable.mp3")} {
		if err := writeBookFile(path, []byte("audio")); err != nil {
			t.Fatal(err)
		}
	}
	const aliases = 16400
	physical := canonicalTestPath(t, filepath.Dir(book.path))
	ageMissingBookCleanupRows(t, pool, folder.ID)
	if _, err := pool.Exec(t.Context(), `
		INSERT INTO media_files (content_id, media_folder_id, file_path, file_size, missing_since, canonical_root_path, observed_root_path)
		SELECT $1, $2, alias || '/Old part.mp3', 4, now() - interval '2 hours', $3, alias
		FROM (SELECT $4 || '/Alias ' || n AS alias FROM generate_series(1, $5) n) generated
	`, book.contentID, folder.ID, physical, root, aliases); err != nil {
		t.Fatal(err)
	}
	s := NewScanner(NewFileRepository(pool), bookCleanupProbe(t, 126), nil, 1, true, time.Hour)
	if _, err := s.ScanSubtree(t.Context(), folder, shelf); err != nil {
		t.Fatal(err)
	}
	assertBookCleanupRows(t, pool, book, true, true)
	assertBookCleanupRows(t, pool, nested, false, false)
	var remaining int
	if err := pool.QueryRow(t.Context(), `SELECT count(*) FROM media_files WHERE media_folder_id = $1 AND canonical_root_path = $2`, folder.ID, physical).Scan(&remaining); err != nil || remaining != aliases {
		t.Fatalf("failed book aliases = %d, want %d, error %v", remaining, aliases, err)
	}
}

func TestAudiobookVanishedPathAfterWalkDB(t *testing.T) {
	t.Run("empty parent", func(t *testing.T) {
		pool := newScannerTestPool(t)
		folder, root := newBookCleanupFolder(t, pool, "audiobooks")
		book := filepath.Join(root, "Book")
		if err := os.Mkdir(book, 0o755); err != nil {
			t.Fatal(err)
		}
		gone := seedMissingBookForScope(t, pool, folder.ID, "audiobook", filepath.Join(book, "Gone.mp3"))
		sibling := seedMissingBookForScope(t, pool, folder.ID, "audiobook", filepath.Join(book, "Sibling.mp3"))
		ageMissingBookCleanupRows(t, pool, folder.ID)
		s := NewScanner(NewFileRepository(pool), fakeAudiobookFFprobe(t), nil, 1, true, time.Hour)
		if err := s.ScanFile(t.Context(), gone.path, folder); err != nil {
			t.Fatal(err)
		}
		assertBookCleanupRows(t, pool, gone, false, false)
		assertBookCleanupRows(t, pool, sibling, true, true)
	})
	t.Run("protected path", func(t *testing.T) {
		pool := newScannerTestPool(t)
		folder, root := newBookCleanupFolder(t, pool, "audiobooks")
		dangling := seedMissingBookForScope(t, pool, folder.ID, "audiobook", filepath.Join(root, "Dangling.mp3"))
		if err := os.Symlink(filepath.Join(root, "missing target"), dangling.path); err != nil {
			t.Fatal(err)
		}
		if err := writeBookFile(filepath.Join(root, "Healthy.mp3"), []byte("audio")); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(t.Context(), `UPDATE media_files SET missing_since = NULL WHERE id = $1`, dangling.fileID); err != nil {
			t.Fatal(err)
		}
		s := NewScanner(NewFileRepository(pool), fakeAudiobookFFprobe(t), nil, 1, true, time.Hour)
		if err := s.ScanFile(t.Context(), dangling.path, folder); err != nil {
			t.Fatal(err)
		}
		var present bool
		if err := pool.QueryRow(t.Context(), `SELECT missing_since IS NULL FROM media_files WHERE id = $1`, dangling.fileID).Scan(&present); err != nil || !present {
			t.Fatalf("protected file present = %v, want true, error %v", present, err)
		}
	})
	// A file directly under a library root that a lost mount left empty is not
	// known to be gone, so the scan fails instead of reporting success.
	t.Run("empty library root", func(t *testing.T) {
		pool := newScannerTestPool(t)
		folder, root := newBookCleanupFolder(t, pool, "audiobooks")
		book := seedMissingBookForScope(t, pool, folder.ID, "audiobook", filepath.Join(root, "Offline.mp3"))
		if _, err := pool.Exec(t.Context(), `UPDATE media_files SET missing_since = NULL WHERE id = $1`, book.fileID); err != nil {
			t.Fatal(err)
		}
		s := NewScanner(NewFileRepository(pool), fakeAudiobookFFprobe(t), nil, 1, true, time.Hour)
		if err := s.ScanFile(t.Context(), book.path, folder); err == nil {
			t.Error("scan of a file under an empty library root succeeded, want an error")
		}
		var present bool
		if err := pool.QueryRow(t.Context(), `SELECT missing_since IS NULL FROM media_files WHERE id = $1`, book.fileID).Scan(&present); err != nil || !present {
			t.Fatalf("file under an empty root present = %v, want true, error %v", present, err)
		}
	})
}

// A path one book retired as its former alias can belong to another book that
// failed in the same scan. The failed book's protection wins.
func TestAudiobookCleanupKeepsRetiredPathOfFailedBookDB(t *testing.T) {
	pool := newScannerTestPool(t)
	folder, root := newBookCleanupFolder(t, pool, "audiobooks")
	failed := seedMissingBookForScope(t, pool, folder.ID, "audiobook", filepath.Join(root, "Shared", "Part.mp3"))
	if err := writeBookFile(failed.path, []byte("audio")); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(failed.path)
	if _, err := pool.Exec(t.Context(), `UPDATE media_files SET observed_root_path = $2 WHERE id = $1`, failed.fileID, dir); err != nil {
		t.Fatal(err)
	}
	ageMissingBookCleanupRows(t, pool, folder.ID)
	s := NewScanner(NewFileRepository(pool), fakeAudiobookFFprobe(t), nil, 1, true, time.Hour)
	scope := catalog.BookCleanupScope{Full: true, Roots: []string{root}, SeenPaths: map[string]bool{failed.path: true}}
	if err := s.reconcileAudiobookMissingFiles(t.Context(), folder, time.Now(), &scope, audiobookScanCleanup{
		failedBooks:  []audiobookCandidate{{physical: canonicalTestPath(t, dir), aliases: []string{dir}}},
		retiredPaths: []string{failed.path},
	}, &ScanResult{}); err != nil {
		t.Fatal(err)
	}
	assertBookCleanupRows(t, pool, failed, true, true)
}

func bookCleanupProbe(t *testing.T, exitCode int) string {
	t.Helper()
	probe := filepath.Join(t.TempDir(), "ffprobe")
	writeFakeTool(t, probe, fmt.Sprintf(`#!/bin/sh
for arg do
	case "$arg" in */Broken.mp3) exit %d ;; esac
done
exec %q "$@"
`, exitCode, fakeAudiobookFFprobe(t)))
	return probe
}

func TestBookScanCleanupScopeDB(t *testing.T) {
	for _, tc := range []struct {
		kind, scan string
	}{
		{"audiobooks", "subtree"},
		{"audiobooks", "file"},
		{"audiobooks", "disc file"},
		{"ebooks", "subtree"},
		{"ebooks", "file"},
		{"audiobooks", "vanished"},
		{"audiobooks", "vanished with parent"},
		{"audiobooks", "vanished directory"},
		{"ebooks", "vanished"},
		{"audiobooks", "full"},
		{"ebooks", "full"},
	} {
		t.Run(tc.kind+"/"+tc.scan, func(t *testing.T) {
			checkBookScanCleanupScope(t, tc.kind, tc.scan)
		})
	}
}

func checkBookScanCleanupScope(t *testing.T, libraryKind, scan string) {
	pool := newScannerTestPool(t)
	folder, root := newBookCleanupFolder(t, pool, libraryKind)
	probe := fakeAudiobookFFprobe(t)
	scope := filepath.Join(root, "Scanned")
	outside := filepath.Join(root, "Scanned-sibling")
	audio := seedMissingBookForScope(t, pool, folder.ID, "audiobook", filepath.Join(outside, "Held.m4b"))
	protected := filepath.Join(outside, "Protected")
	ebook := seedMissingBookForScope(t, pool, folder.ID, "ebook", filepath.Join(protected, "Book.epub"))
	addBookCleanupRoot(t, pool, folder, protected)
	if scan == "full" {
		// The previously protected root is reachable again.
		if err := writeBookFile(filepath.Join(protected, "other.txt"), []byte("mounted")); err != nil {
			t.Fatal(err)
		}
	}

	// Build the same orphan states as a prior scan: one held by
	// the removal grace, the other under a protected prefix.
	grace := time.Hour
	library := catalog.NewLibraryItemRepository(pool).WithRemovalGrace(grace)
	removed, deleted, _, err := library.ReconcileFolderMembership(t.Context(), folder.ID, []string{protected})
	if err != nil || removed != 2 || deleted != 0 {
		t.Fatalf("initial cleanup: removed %d memberships and %d items, error %v", removed, deleted, err)
	}
	itemType, ext := "audiobook", ".m4b"
	data := []byte("audio")
	if libraryKind == "ebooks" {
		itemType, ext = "ebook", ".epub"
		data = readBookCleanupEPUB(t)
	}
	present := filepath.Join(scope, "Present"+ext)
	if scan == "disc file" {
		present = filepath.Join(scope, "CD1", "Present"+ext)
	}
	if err := writeBookFile(present, data); err != nil {
		t.Fatal(err)
	}
	untouched := seedMissingBookForScope(t, pool, folder.ID, itemType, filepath.Join(outside, "Still linked"+ext))
	goneDir := scope
	// In the audio vanished-file case the parent gets scanned too
	// when it exists; use a deleted parent to exercise the exact sweep.
	if scan == "vanished" || scan == "vanished directory" {
		goneDir = filepath.Join(root, "Gone directory")
	}
	gone := seedMissingBookForScope(t, pool, folder.ID, itemType, filepath.Join(goneDir, "Gone"+ext))
	var sibling bookCleanupRow
	if scan == "vanished with parent" {
		sibling = seedMissingBookForScope(t, pool, folder.ID, itemType, filepath.Join(goneDir, "Also gone"+ext))
	}
	if scan != "vanished" {
		// A missing file in scope selects the orphan. The sibling
		// under the unreachable root must still protect the item.
		if _, err := pool.Exec(t.Context(), `
			INSERT INTO media_files (content_id, media_folder_id, file_path, file_size, missing_since)
			VALUES ($1, $2, $3, 4, now())
		`, ebook.contentID, folder.ID, filepath.Join(scope, "Other copy.epub")); err != nil {
			t.Fatal(err)
		}
	}
	ageMissingBookCleanupRows(t, pool, folder.ID)
	if libraryKind == "audiobooks" && scan == "subtree" {
		// An old path in scope selects the orphan. The recently missing
		// copy outside the scope still grants the item its removal grace.
		if _, err := pool.Exec(t.Context(), `
			UPDATE media_files SET missing_since = now() WHERE id = $1;
		`, audio.fileID); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(t.Context(), `
			INSERT INTO media_files (content_id, media_folder_id, file_path, file_size, missing_since)
			VALUES ($1, $2, $3, 4, now() - interval '2 hours')
		`, audio.contentID, folder.ID, filepath.Join(scope, "Old copy.m4b")); err != nil {
			t.Fatal(err)
		}
	}
	seedBookCleanupProgress(t, pool, audio, ebook)

	s := NewScanner(NewFileRepository(pool), probe, nil, 1, true, grace)
	switch scan {
	case "subtree":
		_, err = s.ScanSubtree(t.Context(), folder, scope)
	case "file", "disc file":
		err = s.ScanFile(t.Context(), present, folder)
	case "vanished", "vanished with parent":
		err = s.ScanFile(t.Context(), gone.path, folder)
	case "vanished directory":
		_, err = s.ScanSubtree(t.Context(), folder, goneDir)
	case "full":
		_, err = s.ScanFolder(t.Context(), folder)
	}
	if err != nil {
		t.Fatal(err)
	}
	partial := scan != "full"
	fileOnly := libraryKind == "ebooks" && scan == "file"
	assertBookCleanupRows(t, pool, gone, fileOnly, fileOnly)
	if sibling.fileID != 0 {
		assertBookCleanupRows(t, pool, sibling, false, false)
	}
	assertBookCleanupRows(t, pool, audio, partial, false)
	assertBookCleanupRows(t, pool, ebook, partial, false)
	assertBookCleanupRows(t, pool, untouched, partial, partial)
	assertBookCleanupProgress(t, pool, audio, ebook, partial)
}

func TestVanishedEbookFilesRemoveSharedItemDB(t *testing.T) {
	pool := newScannerTestPool(t)
	folder, root := newBookCleanupFolder(t, pool, "ebooks")
	first := filepath.Join(root, "Gone book", "Book.epub")
	second := filepath.Join(root, "Gone book", "Book.pdf")
	if err := writeBookFile(filepath.Join(root, "Mounted.txt"), []byte("mounted")); err != nil {
		t.Fatal(err)
	}
	book := seedMissingBookForScope(t, pool, folder.ID, "ebook", first)
	if _, err := pool.Exec(t.Context(), `
		UPDATE media_files SET missing_since = NULL WHERE id = $1
	`, book.fileID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(t.Context(), `
		INSERT INTO media_files (content_id, media_folder_id, file_path, file_size)
		VALUES ($1, $2, $3, 4)
	`, book.contentID, folder.ID, second); err != nil {
		t.Fatal(err)
	}
	s := NewScanner(NewFileRepository(pool), "", nil, 1, true, time.Hour)
	if err := s.ScanFile(t.Context(), first, folder); err != nil {
		t.Fatal(err)
	}
	assertBookCleanupRows(t, pool, book, true, true)
	if err := s.ScanFile(t.Context(), second, folder); err != nil {
		t.Fatal(err)
	}
	var item, membership bool
	if err := pool.QueryRow(t.Context(), `
		SELECT EXISTS (SELECT 1 FROM media_items WHERE content_id = $1),
		       EXISTS (SELECT 1 FROM media_item_libraries WHERE content_id = $1)
	`, book.contentID).Scan(&item, &membership); err != nil {
		t.Fatal(err)
	}
	if membership {
		t.Fatal("item still in the library after its last file vanished")
	}
	// Past any removal grace, a scan that covers the files deletes the item.
	if _, err := pool.Exec(t.Context(), `
		UPDATE media_files SET missing_since = now() - interval '2 hours' WHERE content_id = $1
	`, book.contentID); err != nil {
		t.Fatal(err)
	}
	if err := s.ScanFile(t.Context(), second, folder); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(t.Context(), `SELECT EXISTS (SELECT 1 FROM media_items WHERE content_id = $1)`, book.contentID).Scan(&item); err != nil {
		t.Fatal(err)
	}
	if item {
		t.Error("item kept although both of its files are gone")
	}
}

func TestAudiobookDiscFileScanRemovesRelinkedItemDB(t *testing.T) {
	for _, state := range []string{"fileless", "delete fails", "other file", "other library"} {
		t.Run(state, func(t *testing.T) {
			checkAudiobookDiscFileRelink(t, state)
		})
	}
}

func checkAudiobookDiscFileRelink(t *testing.T, state string) {
	pool := newScannerTestPool(t)
	folder, root := newBookCleanupFolder(t, pool, "audiobooks")
	book := filepath.Join(root, "Book")
	first := seedMissingBookForScope(t, pool, folder.ID, "audiobook", filepath.Join(book, "CD1", "01.mp3"))
	second := seedMissingBookForScope(t, pool, folder.ID, "audiobook", filepath.Join(book, "CD2", "02.mp3"))
	for _, part := range []bookCleanupRow{first, second} {
		if err := writeBookFile(part.path, []byte("audio")); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(t.Context(), `
			UPDATE media_files SET missing_since = NULL, canonical_root_path = $2, observed_root_path = $2
			WHERE id = $1
		`, part.fileID, filepath.Dir(part.path)); err != nil {
			t.Fatal(err)
		}
	}
	if state == "delete fails" {
		blockBookRelinkDeletes(t, pool, folder.ID, first.contentID, second.contentID)
	}
	if state == "other file" || state == "other library" {
		// Whichever original item is selected, the other still has an
		// out-of-scope row and must keep its membership.
		other, otherRoot := folder, root
		if state == "other library" {
			other, otherRoot = newBookCleanupFolder(t, pool, "audiobooks")
		}
		for i, row := range []bookCleanupRow{first, second} {
			if _, err := pool.Exec(t.Context(), `
				INSERT INTO media_files (content_id, media_folder_id, file_path, file_size, missing_since)
				VALUES ($1, $2, $3, 4, now() - interval '2 hours')
			`, row.contentID, other.ID, filepath.Join(otherRoot, fmt.Sprintf("Other part %d.mp3", i))); err != nil {
				t.Fatal(err)
			}
		}
	}
	s := NewScanner(NewFileRepository(pool), fakeAudiobookFFprobe(t), nil, 1, true, time.Hour)
	if err := s.ScanFile(t.Context(), second.path, folder); err != nil {
		t.Fatal(err)
	}
	var firstID, secondID string
	var remaining, memberships int
	if err := pool.QueryRow(t.Context(), `
		SELECT (SELECT content_id FROM media_files WHERE id = $1 AND missing_since IS NULL),
		       (SELECT content_id FROM media_files WHERE id = $2 AND missing_since IS NULL),
		       (SELECT count(*) FROM media_items WHERE content_id IN ($3, $4)),
		       (SELECT count(*) FROM media_item_libraries WHERE media_folder_id = $5 AND content_id IN ($3, $4))
	`, first.fileID, second.fileID, first.contentID, second.contentID, folder.ID).Scan(&firstID, &secondID, &remaining, &memberships); err != nil {
		t.Fatal(err)
	}
	want := 1
	if state != "fileless" {
		want = 2
	}
	if firstID != secondID || remaining != want || memberships != want {
		t.Errorf("part IDs = %q/%q, original items and memberships left = %d/%d, want a shared item and %d/%d", firstID, secondID, remaining, memberships, want, want)
	}
}

func blockBookRelinkDeletes(t *testing.T, pool *pgxpool.Pool, folderID int, first, second string) {
	t.Helper()
	name := pgx.Identifier{fmt.Sprintf("test_block_book_relink_%d", folderID)}.Sanitize()
	if _, err := pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE FUNCTION %[1]s() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN RAISE EXCEPTION 'test relink cleanup failure'; END;
		$$;
		CREATE TRIGGER %[1]s BEFORE DELETE ON media_items FOR EACH ROW
		WHEN (OLD.content_id IN ('%[2]s', '%[3]s')) EXECUTE FUNCTION %[1]s();
	`, name, first, second)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := pool.Exec(context.Background(), fmt.Sprintf(`
			DROP TRIGGER %[1]s ON media_items;
			DROP FUNCTION %[1]s();
		`, name)); err != nil {
			t.Error(err)
		}
	})
}

func TestBookScanCleanupUsesRootScopeDB(t *testing.T) {
	pool := newScannerTestPool(t)
	folder, root := newBookCleanupFolder(t, pool, "ebooks")
	gone := seedMissingBookForScope(t, pool, folder.ID, "ebook", filepath.Join(root, "Missing.epub"))
	// Past any removal grace.
	if _, err := pool.Exec(t.Context(), `
		UPDATE media_files SET missing_since = now() - interval '2 hours' WHERE id = $1
	`, gone.fileID); err != nil {
		t.Fatal(err)
	}
	if err := writeBookFile(filepath.Join(root, "Present.epub"), readBookCleanupEPUB(t)); err != nil {
		t.Fatal(err)
	}

	usedMissingPathArray := false
	s := newHookedScanner(t, "", "mf.file_path = ANY(", func() { usedMissingPathArray = true })
	if _, err := s.ScanSubtree(t.Context(), folder, root); err != nil {
		t.Fatal(err)
	}
	var item bool
	if err := pool.QueryRow(t.Context(), `SELECT EXISTS (SELECT 1 FROM media_items WHERE content_id = $1)`, gone.contentID).Scan(&item); err != nil {
		t.Fatal(err)
	}
	if item || usedMissingPathArray {
		t.Errorf("item kept = %v, missing-path array used = %v; want false/false", item, usedMissingPathArray)
	}
}

func TestBookScanKeepsRestoredFileWhenPublishFailsDB(t *testing.T) {
	for _, tc := range []struct {
		kind, scan string
	}{
		{"audiobooks", "subtree"},
		{"audiobooks", "full"},
		{"audiobooks", "vanished with parent"},
		{"ebooks", "subtree"},
		{"ebooks", "full"},
	} {
		t.Run(tc.kind+"/"+tc.scan, func(t *testing.T) {
			checkRestoredBookAfterPublishFailure(t, tc.kind, tc.scan)
		})
	}
}

func checkRestoredBookAfterPublishFailure(t *testing.T, libraryKind, scan string) {
	pool := newScannerTestPool(t)
	folder, root := newBookCleanupFolder(t, pool, libraryKind)
	scope := filepath.Join(root, "Shelf")
	restored := filepath.Join(scope, "Restored", "Broken.mp3")
	healthy := filepath.Join(scope, "Healthy", "Readable.mp3")
	absent := filepath.Join(filepath.Dir(restored), "Absent.mp3")
	kind := "audiobook"
	data := []byte("audio")
	probe := fakeAudiobookFFprobe(t)
	if libraryKind == "ebooks" {
		kind = "ebook"
		restored = filepath.Join(scope, "Broken.epub")
		healthy = filepath.Join(scope, "Readable.epub")
		absent = filepath.Join(scope, "Absent.pdf")
		data = readBookCleanupEPUB(t)
	} else {
		goodProbe := probe
		probe = filepath.Join(t.TempDir(), "ffprobe")
		writeFakeTool(t, probe, fmt.Sprintf(`#!/bin/sh
for arg do
	case "$arg" in */Broken.mp3) exit 126 ;; esac
done
exec %q "$@"
`, goodProbe))
	}
	if err := writeBookFile(healthy, data); err != nil {
		t.Fatal(err)
	}
	if err := writeBookFile(restored, []byte("invalid book")); err != nil {
		t.Fatal(err)
	}

	book := seedMissingBookForScope(t, pool, folder.ID, kind, restored)
	if _, err := pool.Exec(t.Context(), `
		INSERT INTO media_files (content_id, media_folder_id, file_path, file_size, missing_since)
		VALUES ($1, $2, $3, 4, now() - interval '2 hours')
	`, book.contentID, folder.ID, absent); err != nil {
		t.Fatal(err)
	}
	if libraryKind == "audiobooks" {
		seedFailedBookAlias(t, pool, folder.ID, scope, book)
	}
	// A separate item with no on-disk file still needs cleanup.
	gone := seedMissingBookForScope(t, pool, folder.ID, kind, filepath.Join(scope, "Gone", filepath.Base(healthy)))
	ageMissingBookCleanupRows(t, pool, folder.ID)
	var audio, ebook bookCleanupRow
	if libraryKind == "audiobooks" {
		audio = book
	} else {
		ebook = book
	}
	seedBookCleanupProgress(t, pool, audio, ebook)
	wantMembership := scan != "full"
	if !wantMembership {
		// Exercise the orphan check when an earlier scan already hid the book.
		if _, err := pool.Exec(t.Context(), `
			DELETE FROM media_item_libraries WHERE media_folder_id = $1 AND content_id = $2
		`, folder.ID, book.contentID); err != nil {
			t.Fatal(err)
		}
	}

	s := NewScanner(NewFileRepository(pool), probe, nil, 1, true, time.Hour)
	var err error
	switch scan {
	case "full":
		_, err = s.ScanFolder(t.Context(), folder)
	case "subtree":
		_, err = s.ScanSubtree(t.Context(), folder, scope)
	case "vanished with parent":
		err = s.ScanFile(t.Context(), absent, folder)
	}
	if scan == "vanished with parent" {
		if err == nil {
			t.Fatal("expected the restored part's probe to fail")
		}
	} else {
		if err != nil {
			t.Fatal(err)
		}
		assertBookCleanupRows(t, pool, gone, false, false)
	}
	assertBookCleanupRows(t, pool, book, true, wantMembership)
	assertBookCleanupProgress(t, pool, audio, ebook, ebook.contentID != "")
	if libraryKind == "audiobooks" {
		var parts int
		if err := pool.QueryRow(t.Context(), `
			SELECT count(*) FROM media_files WHERE media_folder_id = $1 AND content_id = $2
		`, folder.ID, book.contentID).Scan(&parts); err != nil {
			t.Fatal(err)
		}
		if parts != 3 {
			t.Errorf("failed audiobook has %d file rows, want 3", parts)
		}
	}
}

func seedFailedBookAlias(t *testing.T, pool *pgxpool.Pool, folderID int, scope string, book bookCleanupRow) {
	t.Helper()
	alias := filepath.Join(scope, "Former alias")
	physical, err := canonicalWalkPath(filepath.Dir(book.path))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(t.Context(), `
		INSERT INTO media_files (content_id, media_folder_id, file_path, file_size, missing_since,
		                         canonical_root_path, observed_root_path)
		VALUES ($1, $2, $3, 4, now() - interval '2 hours', $4, $5)
	`, book.contentID, folderID, filepath.Join(alias, "Alias.mp3"), physical, alias); err != nil {
		t.Fatal(err)
	}
}

func newBookCleanupFolder(t *testing.T, pool *pgxpool.Pool, kind string) (*models.MediaFolder, string) {
	t.Helper()
	root := t.TempDir()
	id := seedDeadRootTestFolder(t, pool, kind, fmt.Sprintf("book-cleanup-%d", time.Now().UnixNano()))
	folder := &models.MediaFolder{ID: id, Type: kind, Enabled: true}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `
			DELETE FROM media_items WHERE content_id IN (
				SELECT content_id FROM media_item_libraries WHERE media_folder_id = $1
			)
		`, id)
	})
	addBookCleanupRoot(t, pool, folder, root)
	return folder, root
}

func addBookCleanupRoot(t *testing.T, pool *pgxpool.Pool, folder *models.MediaFolder, path string) {
	t.Helper()
	folder.Paths = append(folder.Paths, path)
	if _, err := pool.Exec(t.Context(), `
		INSERT INTO media_folder_paths (media_folder_id, path) VALUES ($1, $2)
	`, folder.ID, path); err != nil {
		t.Fatal(err)
	}
}

func ageMissingBookCleanupRows(t *testing.T, pool *pgxpool.Pool, folderID int) {
	t.Helper()
	if _, err := pool.Exec(t.Context(), `
		UPDATE media_files SET missing_since = now() - interval '2 hours'
		WHERE media_folder_id = $1
	`, folderID); err != nil {
		t.Fatal(err)
	}
}

func readBookCleanupEPUB(t *testing.T) []byte {
	t.Helper()
	data, err := os.ReadFile(writeTestEPUB(t, nil))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

type bookCleanupRow struct {
	contentID string
	path      string
	fileID    int
}

func seedMissingBookForScope(t *testing.T, pool *pgxpool.Pool, folderID int, itemType, path string) bookCleanupRow {
	t.Helper()
	row := bookCleanupRow{contentID: fmt.Sprintf("book-cleanup-%d-%s", folderID, filepath.Join(filepath.Base(filepath.Dir(path)), filepath.Base(path))), path: path}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = $1`, row.contentID)
	})
	if _, err := pool.Exec(t.Context(), `
		WITH item AS (
			INSERT INTO media_items (content_id, type, title, status) VALUES ($1, $2, $1, 'local')
			RETURNING content_id
		)
		INSERT INTO media_item_libraries (content_id, media_folder_id) SELECT content_id, $3 FROM item
	`, row.contentID, itemType, folderID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(t.Context(), `
		INSERT INTO media_files (content_id, media_folder_id, file_path, file_size, missing_since)
		VALUES ($1, $2, $3, 4, now()) RETURNING id
	`, row.contentID, folderID, path).Scan(&row.fileID); err != nil {
		t.Fatal(err)
	}
	return row
}

func seedBookCleanupProgress(t *testing.T, pool *pgxpool.Pool, audio, ebook bookCleanupRow) {
	t.Helper()
	var userID int
	if err := pool.QueryRow(t.Context(), `
		INSERT INTO users (username, role) VALUES ($1, 'user') RETURNING id
	`, cmp.Or(audio.contentID, ebook.contentID)).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, userID)
	})
	if _, err := pool.Exec(t.Context(), `
		WITH watched AS (
			INSERT INTO user_watch_progress (user_id, profile_id, media_item_id, position_seconds)
			SELECT $1, 'reader', $2, 60 WHERE $2 <> ''
		), reading AS (
			INSERT INTO ebook_reader_progress (user_id, profile_id, content_id, file_id, location, progress)
			SELECT $1, 'reader', $3, $4, 'page 2', 0.5 WHERE $3 <> ''
		)
		INSERT INTO ebook_reader_annotations (id, user_id, profile_id, content_id, kind, location)
		SELECT $3, $1, 'reader', $3, 'bookmark', 'page 2' WHERE $3 <> ''
	`, userID, audio.contentID, ebook.contentID, ebook.fileID); err != nil {
		t.Fatal(err)
	}
}

func assertBookCleanupRows(t *testing.T, pool *pgxpool.Pool, row bookCleanupRow, wantKept, wantMembership bool) {
	t.Helper()
	var item, file, membership bool
	if err := pool.QueryRow(t.Context(), `
		SELECT EXISTS (SELECT 1 FROM media_items WHERE content_id = $1),
		       EXISTS (SELECT 1 FROM media_files WHERE id = $2 AND content_id = $1 AND missing_since IS NOT NULL),
		       EXISTS (SELECT 1 FROM media_item_libraries WHERE content_id = $1)
	`, row.contentID, row.fileID).Scan(&item, &file, &membership); err != nil {
		t.Fatal(err)
	}
	if item != wantKept || file != wantKept || membership != wantMembership {
		t.Errorf("%s item/file/membership = %v/%v/%v, want %v/%v/%v", row.contentID, item, file, membership, wantKept, wantKept, wantMembership)
	}
}

func assertBookCleanupProgress(t *testing.T, pool *pgxpool.Pool, audio, ebook bookCleanupRow, wantReading bool) {
	t.Helper()
	var watched, read, annotated bool
	if err := pool.QueryRow(t.Context(), `
		SELECT EXISTS (SELECT 1 FROM user_watch_progress WHERE media_item_id = $1),
		       EXISTS (SELECT 1 FROM ebook_reader_progress WHERE content_id = $2),
		       EXISTS (SELECT 1 FROM ebook_reader_annotations WHERE content_id = $2)
	`, audio.contentID, ebook.contentID).Scan(&watched, &read, &annotated); err != nil {
		t.Fatal(err)
	}
	wantWatch := audio.contentID != ""
	if watched != wantWatch || read != wantReading || annotated != wantReading {
		t.Errorf("watch progress = %v, reader progress = %v, annotation = %v; want %v, %v, %v",
			watched, read, annotated, wantWatch, wantReading, wantReading)
	}
}
