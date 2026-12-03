package scanner

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/models"
)

// TestReprobeOfChangedBytesStartsTheChapterThumbnailHoldOverDB: a file's
// chapter thumbnail hold describes the bytes it failed on. A rescan of the
// unchanged file keeps it; one whose size or mtime changed clears it, as it
// clears a probe rejection (#5559).
func TestReprobeOfChangedBytesStartsTheChapterThumbnailHoldOverDB(t *testing.T) {
	pool := newScannerTestPool(t)
	ctx := t.Context()
	suffix := time.Now().UnixNano()
	var folderID int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('movies', $1, true) RETURNING id`,
		fmt.Sprintf("chapter-hold-%d", suffix)).Scan(&folderID); err != nil {
		t.Fatalf("seed folder: %v", err)
	}
	t.Cleanup(func() { deleteChapterHoldTestFolder(t, pool, folderID) })
	modifiedAt := time.Now().UTC().Truncate(time.Microsecond)
	file := models.MediaFile{MediaFolderID: folderID, FilePath: fmt.Sprintf("/tmp/chapter-hold-%d.mkv", suffix), FileSize: 1_000, FileModifiedAt: &modifiedAt}
	repo := NewFileRepository(pool)
	stored, err := repo.Upsert(ctx, file)
	if err != nil {
		t.Fatal(err)
	}
	hold := func() {
		t.Helper()
		if _, err := pool.Exec(ctx, `UPDATE media_files SET chapter_thumbnail_retry_after = NOW() + interval '1 day',
			chapter_thumbnail_failure_count = 4, chapter_thumbnail_last_error = 'decode_invalid_data' WHERE id = $1`, stored.ID); err != nil {
			t.Fatal(err)
		}
	}
	read := func() (retry *time.Time, count int, lastErr *string) {
		t.Helper()
		if err := pool.QueryRow(ctx, `SELECT chapter_thumbnail_retry_after, chapter_thumbnail_failure_count, chapter_thumbnail_last_error
			FROM media_files WHERE id = $1`, stored.ID).Scan(&retry, &count, &lastErr); err != nil {
			t.Fatal(err)
		}
		return retry, count, lastErr
	}

	hold()
	if _, err := repo.Upsert(ctx, file); err != nil {
		t.Fatal(err)
	}
	if retry, count, lastErr := read(); retry == nil || count != 4 || lastErr == nil {
		t.Fatalf("hold after a rescan of the same bytes = %v, %d, %v; want it kept", retry, count, lastErr)
	}

	// Each case starts from the original bytes and changes one of size or mtime.
	changed := modifiedAt.Add(time.Minute)
	for _, tc := range []struct {
		name    string
		rewrite models.MediaFile
	}{
		{"size", models.MediaFile{MediaFolderID: folderID, FilePath: file.FilePath, FileSize: 2_000, FileModifiedAt: &modifiedAt}},
		{"mtime", models.MediaFile{MediaFolderID: folderID, FilePath: file.FilePath, FileSize: 1_000, FileModifiedAt: &changed}},
	} {
		if _, err := repo.Upsert(ctx, file); err != nil {
			t.Fatal(err)
		}
		hold()
		if _, err := repo.Upsert(ctx, tc.rewrite); err != nil {
			t.Fatal(err)
		}
		if retry, count, lastErr := read(); retry != nil || count != 0 || lastErr != nil {
			t.Fatalf("hold after the %s changed = %v, %d, %v; want it cleared", tc.name, retry, count, lastErr)
		}
	}
}

// TestChapterStateFromAnOlderRevisionIsNotWrittenDB: an extraction that read
// the file before a rescan changed it doesn't write its chapters or failure
// back over the rescan's, which would restore the hold the rescan cleared
// (#5629 review). A write for the revision the row holds still lands.
func TestChapterStateFromAnOlderRevisionIsNotWrittenDB(t *testing.T) {
	pool := newScannerTestPool(t)
	ctx := t.Context()
	suffix := time.Now().UnixNano()
	var folderID int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('movies', $1, true) RETURNING id`,
		fmt.Sprintf("chapter-revision-%d", suffix)).Scan(&folderID); err != nil {
		t.Fatalf("seed folder: %v", err)
	}
	t.Cleanup(func() { deleteChapterHoldTestFolder(t, pool, folderID) })
	modifiedAt := time.Now().UTC().Truncate(time.Microsecond)
	repo := NewFileRepository(pool)
	read, err := repo.Upsert(ctx, models.MediaFile{MediaFolderID: folderID, FilePath: fmt.Sprintf("/tmp/chapter-revision-%d.mkv", suffix), FileSize: 1_000, FileModifiedAt: &modifiedAt})
	if err != nil {
		t.Fatal(err)
	}
	old := FileRevisionOf(read)
	rescanned, err := repo.Upsert(ctx, models.MediaFile{MediaFolderID: folderID, FilePath: read.FilePath, FileSize: 2_000, FileModifiedAt: &modifiedAt})
	if err != nil {
		t.Fatal(err)
	}

	retry := time.Now().Add(24 * time.Hour)
	failure := &ChapterThumbnailFailureState{Apply: true, RetryAfter: &retry, FailureCount: 4, LastError: "decode_invalid_data"}
	if _, err := repo.UpdateChapterThumbnailState(ctx, read.ID, old, []models.MediaChapter{{Index: 0, Title: "Old"}}, failure); !errors.Is(err, ErrFileChanged) {
		t.Fatalf("state write for the old revision = %v, want ErrFileChanged", err)
	}
	if err := repo.SetChapterThumbnailFailure(ctx, read.ID, old, retry, 4, "decode_invalid_data"); err != nil {
		t.Fatalf("failure write for the old revision = %v, want nothing recorded and no error", err)
	}
	var held *time.Time
	if err := pool.QueryRow(ctx, `SELECT chapter_thumbnail_retry_after FROM media_files WHERE id = $1`, read.ID).Scan(&held); err != nil {
		t.Fatal(err)
	}
	if held != nil {
		t.Fatalf("hold after stale writes = %v, want none", held)
	}

	if err := repo.SetChapterThumbnailFailure(ctx, read.ID, FileRevisionOf(rescanned), retry, 1, "decode_invalid_data"); err != nil {
		t.Fatalf("failure write for the current revision: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT chapter_thumbnail_retry_after FROM media_files WHERE id = $1`, read.ID).Scan(&held); err != nil {
		t.Fatal(err)
	}
	if held == nil {
		t.Fatal("failure write for the current revision recorded no hold")
	}
	if err := repo.SetChapterThumbnailFailure(ctx, -1, old, retry, 1, ""); !errors.Is(err, ErrFileNotFound) {
		t.Fatalf("failure write for a missing file = %v, want ErrFileNotFound", err)
	}
}

// deleteChapterHoldTestFolder removes a test folder and its files. A cleanup
// runs after the test's context is canceled, so it uses its own (#5629 review).
func deleteChapterHoldTestFolder(t *testing.T, pool *pgxpool.Pool, folderID int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for _, sql := range []string{`DELETE FROM media_files WHERE media_folder_id = $1`, `DELETE FROM media_folders WHERE id = $1`} {
		if _, err := pool.Exec(ctx, sql, folderID); err != nil {
			t.Errorf("cleanup: %v", err)
		}
	}
}
