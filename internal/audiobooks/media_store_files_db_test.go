package audiobooks

import (
	"context"
	"fmt"
	"math"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/scanner"
)

// TestABSFileSummaryUsesPreciseDurationsDB covers the per-file audio
// details: a part's fractional length and probe details survive the file
// repository, a book's duration sums the fractional lengths (falling back to
// whole seconds for a part probed before they were stored), and the listing
// summary counts the book's files, bytes, and chapters.
func TestABSFileSummaryUsesPreciseDurationsDB(t *testing.T) {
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
	name := fmt.Sprintf("abs-files-%d", suffix)
	book := name + "-book"
	root := "/library/" + name
	var folderID int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('audiobooks', $1, true) RETURNING id`, name).Scan(&folderID); err != nil {
		t.Fatalf("seed folder: %v", err)
	}
	t.Cleanup(func() {
		ctx := context.Background()
		_, _ = pool.Exec(ctx, `DELETE FROM media_files WHERE media_folder_id = $1`, folderID)
		_, _ = pool.Exec(ctx, `DELETE FROM media_items WHERE content_id = $1`, book)
		_, _ = pool.Exec(ctx, `DELETE FROM media_folders WHERE id = $1`, folderID)
	})
	if _, err := pool.Exec(ctx, `INSERT INTO media_items (content_id, type, title, status) VALUES ($1, 'audiobook', 'Precise', 'local')`, book); err != nil {
		t.Fatalf("seed item: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, book, folderID); err != nil {
		t.Fatalf("seed library link: %v", err)
	}

	files := scanner.NewFileRepository(pool)
	details := &models.AudioFileDetails{Format: "raw FLAC", TimeBase: "1/48000", ChannelLayout: "mono", Tags: map[string]string{"title": "One"}}
	mtime := time.Now().UTC().Truncate(time.Second)
	parts := []models.MediaFile{
		{ // Probed with the new columns.
			ContentID: book, MediaFolderID: folderID, ObservedRootPath: root, FilePath: root + "/01.flac",
			FileSize: 1000, FileModifiedAt: &mtime, Duration: 1670, PreciseDuration: 1670.635102,
			AudioDetails: details, PresentationPartIndex: 1, PresentationPartTotal: 2,
			Chapters: []models.MediaChapter{{Title: "01", EndSeconds: 1670.635102}},
		},
		{ // Probed before them: whole seconds only.
			ContentID: book, MediaFolderID: folderID, ObservedRootPath: root, FilePath: root + "/02.flac",
			FileSize: 500, FileModifiedAt: &mtime, Duration: 20, PresentationPartIndex: 2, PresentationPartTotal: 2,
			Chapters: []models.MediaChapter{{Title: "02", EndSeconds: 20}},
		},
	}
	for _, p := range parts {
		if _, err := files.Upsert(ctx, p); err != nil {
			t.Fatalf("upsert %s: %v", p.FilePath, err)
		}
	}

	store := &ABSMediaStore{Items: catalog.NewItemRepository(pool), Files: files, Pool: pool}
	got, err := store.GetMediaFiles(ctx, book, catalog.AccessFilter{})
	if err != nil || len(got) != 2 {
		t.Fatalf("GetMediaFiles = %d files, %v", len(got), err)
	}
	if got[0].PreciseDuration != 1670.635102 || got[0].AudioDetails == nil || got[0].AudioDetails.TimeBase != "1/48000" || got[0].AudioDetails.Tags["title"] != "One" {
		t.Errorf("first part = %v %+v, want its precise duration and details", got[0].PreciseDuration, got[0].AudioDetails)
	}
	if got[1].PreciseDuration != 0 || got[1].AudioDetails != nil {
		t.Errorf("second part = %v %+v, want neither stored", got[1].PreciseDuration, got[1].AudioDetails)
	}

	item, err := store.GetAudiobookByID(ctx, book, catalog.AccessFilter{})
	if err != nil || item == nil {
		t.Fatalf("GetAudiobookByID: %v %v", item, err)
	}
	if math.Abs(item.AudiobookDurationSeconds-1690.635102) > 1e-6 {
		t.Errorf("duration = %v, want 1690.635102", item.AudiobookDurationSeconds)
	}
	stats := item.AudiobookFiles
	if stats == nil {
		t.Fatal("no file summary")
	}
	// Neither part has embedded chapters, so the book has one per part.
	if stats.RootPath != root || stats.RootIsFile || stats.NumFiles != 2 || stats.Size != 1500 || stats.NumChapters != 2 || stats.MediaFolderID != folderID {
		t.Errorf("summary = %+v", *stats)
	}
}
