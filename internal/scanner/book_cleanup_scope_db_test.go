package scanner

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
)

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
	// The library holds both formats: each case scans one, and cleanup must
	// judge the other's orphans by the same rules or leave them alone.
	folder, root := newBookCleanupFolder(t, pool, "books")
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

func newBookCleanupFolder(t *testing.T, pool *pgxpool.Pool, kind string) (*models.MediaFolder, string) {
	t.Helper()
	root := t.TempDir()
	id := seedDeadRootTestFolder(t, pool, kind, fmt.Sprintf("book-cleanup-%d", time.Now().UnixNano()))
	folder := bookTestFolder(models.MediaFolder{ID: id, Type: kind, Enabled: true})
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
