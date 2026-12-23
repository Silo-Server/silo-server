package handlers

import (
	"context"
	"fmt"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/metadata"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/scanner"
)

// TestIgnoredUnmatchedItemStaysIgnoredAcrossRescanDB covers issue #2392: an
// item an admin marks as intentionally unmatched stays marked, off the scan's
// retry list and out of the movie match queue after a rescan writes its file
// and item again and syncs the queue. A match clears the mark.
func TestIgnoredUnmatchedItemStaysIgnoredAcrossRescanDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("connect test database: %v", err)
	}
	t.Cleanup(pool.Close)

	suffix := time.Now().UnixNano()
	title := fmt.Sprintf("ignore2392-%d", suffix)
	contentID := fmt.Sprintf("local-ignore-%d", suffix)
	root := fmt.Sprintf("/ignore-%d/Bonus Disc (2003)", suffix)
	var folderID int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('movies', $1, true) RETURNING id`, title).Scan(&folderID); err != nil {
		t.Fatalf("seed folder: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(ctx, `DELETE FROM media_files WHERE media_folder_id = $1`, folderID)
		_, _ = pool.Exec(ctx, `DELETE FROM media_items WHERE content_id = $1`, contentID)
		_, _ = pool.Exec(ctx, `DELETE FROM media_folders WHERE id = $1`, folderID)
	})

	items := catalog.NewItemRepository(pool)
	files := scanner.NewFileRepository(pool)
	movieQueue := metadata.NewMovieMatchQueueRepository(pool, files)
	writeItem := func(step, status string) {
		t.Helper()
		if err := items.Upsert(ctx, &models.MediaItem{ContentID: contentID, Type: "movie", Title: title, Year: 2003, Status: status}); err != nil {
			t.Fatalf("%s: upsert item: %v", step, err)
		}
	}
	// scan writes the item and its file the way a scan of the unchanged file does.
	scan := func(step string) {
		t.Helper()
		writeItem(step, "unmatched")
		modifiedAt := time.Unix(1_700_000_000, 0).UTC()
		if _, err := files.Upsert(ctx, models.MediaFile{ContentID: contentID, MediaFolderID: folderID, FilePath: root + "/Bonus Disc (2003).mkv", ObservedRootPath: root, FileSize: 1024, FileModifiedAt: &modifiedAt}); err != nil {
			t.Fatalf("%s: upsert file: %v", step, err)
		}
		if err := movieQueue.SyncForFolder(ctx, folderID); err != nil {
			t.Fatalf("%s: sync movie queue: %v", step, err)
		}
	}
	check := func(step string, wantIgnored, wantMatching bool) {
		t.Helper()
		var ignored bool
		var queued int
		if err := pool.QueryRow(ctx, `
			SELECT match_ignored_at IS NOT NULL, (SELECT count(*) FROM movie_match_queue WHERE media_folder_id = $2)
			FROM media_items WHERE content_id = $1`, contentID, folderID).Scan(&ignored, &queued); err != nil {
			t.Fatalf("%s: read item: %v", step, err)
		}
		retry, err := items.ListUnmatchedByFolderAndPathPrefix(ctx, folderID, root, 0)
		if err != nil {
			t.Fatalf("%s: retry list: %v", step, err)
		}
		if ignored != wantIgnored || (queued > 0) != wantMatching || slices.Contains(retry, contentID) != wantMatching {
			t.Fatalf("%s: ignored %v, %d queue rows, retry list %v; want ignored %v and matching %v", step, ignored, queued, retry, wantIgnored, wantMatching)
		}
	}

	scan("first scan")
	if _, err := pool.Exec(ctx, `INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, contentID, folderID); err != nil {
		t.Fatalf("seed library membership: %v", err)
	}
	check("before ignoring", false, true)
	h := NewLibraryHandler(nil, nil, nil, pool, nil)
	h.MovieMatchQueueRepo = movieQueue
	h.SeriesMatchQueueRepo = metadata.NewSeriesRootMatchQueueRepository(pool)
	if err := h.SetUnmatchedItemIgnored(ctx, contentID, true); err != nil {
		t.Fatalf("ignore: %v", err)
	}
	check("after ignoring", true, false)
	scan("rescan")
	check("after a rescan", true, false)
	writeItem("match", "matched")
	check("after a match", false, false)
}
