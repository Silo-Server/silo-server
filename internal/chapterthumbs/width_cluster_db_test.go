package chapterthumbs

import (
	"context"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/mediasample"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/scanner"
)

func chapterReplicaTestPool(t *testing.T, maxConns int32) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	// Both one- and two-connection pools admit one chapter session. Keep the
	// test independent of the CPU-derived pgxpool default used on CI runners.
	cfg.MaxConns = maxConns
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// The sample for chapter Two falls past the last frame at 9.958 s. Chapter
// Three starts past it, and already has a daily retry from an older server.
func TestChapterPastVideoStopsBackfillDB(t *testing.T) {
	ctx := t.Context()
	pool := chapterURLTestPool(t, nil)
	id, _ := chapterURLTestFile(t, pool)
	_, err := pool.Exec(ctx, `UPDATE media_files SET chapters='[
		{"index":1,"start_seconds":9.5,"end_seconds":15},
		{"index":2,"start_seconds":15,"end_seconds":20,"thumbnail_failed_at":"2020-01-01T00:00:00Z",
		 "thumbnail_retry_after":"2020-01-02T00:00:00Z","thumbnail_last_error":"chapter_extract_failed"}
	]' WHERE id=$1`, id)
	if err != nil {
		t.Fatal(err)
	}
	repo := scanner.NewFileRepository(pool)
	checkBackfill := func(pending bool) {
		t.Helper()
		missing, err := repo.ListMissingChapterThumbnails(ctx, 10, "/w320.webp")
		if err != nil || (len(missing) != 0) != pending {
			t.Fatalf("missing thumbnails: want pending=%v, got %d files, err=%v", pending, len(missing), err)
		}
		stale, retry, err := repo.ListChapterThumbnailsAtOtherWidths(ctx, 10, "/w320.webp", 0, false)
		if err != nil || (len(stale) != 0) != pending || retry.IsZero() == pending {
			t.Fatalf("width backfill: want pending=%v, got %d files, retry=%v err=%v", pending, len(stale), retry, err)
		}
	}
	checkBackfill(true)
	service, _, _, uploaded := widthTestService(t, nil)
	service.fileRepo = repo
	service.extractFrameFunc = func(_ context.Context, _ *models.MediaFile, seek float64, _ string) ([]byte, string, error) {
		if seek <= 9.958 {
			return []byte("frame"), "", nil
		}
		return nil, reasonChapterExtractFailed, &mediasample.Error{Reason: mediasample.ReasonEmpty}
	}
	if again, err := service.processRequest(ctx, ChapterThumbnailRequest{FileID: id}, false); err != nil || again {
		t.Fatalf("processRequest: requeue=%v err=%v", again, err)
	}
	file, err := repo.GetByID(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if len(file.Chapters) != 2 || file.Chapters[0].ThumbnailPath == "" || !slices.Equal(*uploaded, []int{1}) {
		t.Fatalf("chapters=%+v uploads=%v", file.Chapters, *uploaded)
	}
	last := file.Chapters[1]
	if last.ThumbnailRetryAfter != nil || last.ThumbnailFailedAt != nil || last.ThumbnailLastError != "" || isChapterEligible(last, service.now().Add(48*time.Hour), 300) {
		t.Fatalf("chapter after video still failed or eligible: %+v", last)
	}
	checkBackfill(false)
}
