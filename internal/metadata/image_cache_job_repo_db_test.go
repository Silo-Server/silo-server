package metadata

import (
	"context"
	"fmt"
	"maps"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
)

func imageCacheQueueTestPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	pool, err := pgxpool.New(context.Background(), dsn)
	if err != nil {
		t.Fatalf("connect test database: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func readImageCacheJobState(t *testing.T, pool *pgxpool.Pool, contentID string) (string, int) {
	t.Helper()
	var status string
	var attempts int
	if err := pool.QueryRow(context.Background(), `
		SELECT status, attempt_count
		FROM metadata_image_cache_jobs
		WHERE target_type = 'item'
		  AND target_content_id = $1
		  AND image_type = 'poster'
		  AND target_language = ''
	`, contentID).Scan(&status, &attempts); err != nil {
		t.Fatalf("read job state: %v", err)
	}
	return status, attempts
}

func TestImageCacheRefreshAfterCleanupDB(t *testing.T) {
	pool := imageCacheQueueTestPool(t)
	ctx := context.Background()
	// HasDrainWork checks the whole queue, including jobs left by other tests.
	if _, err := pool.Exec(ctx, `DELETE FROM metadata_image_cache_jobs`); err != nil {
		t.Fatal(err)
	}
	// A previous sweep may already have passed the backdated jobs below.
	var completed, started pgtype.Timestamptz
	var afterID int64
	if err := pool.QueryRow(ctx, `SELECT after_completed_at, after_id, cycle_started_at
		FROM metadata_image_cache_retention_cursor`).Scan(&completed, &afterID, &started); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := pool.Exec(ctx, `UPDATE metadata_image_cache_retention_cursor
			SET after_completed_at = $1, after_id = $2, cycle_started_at = $3`, completed, afterID, started); err != nil {
			t.Errorf("restore retention cursor: %v", err)
		}
	})
	if _, err := pool.Exec(ctx, `UPDATE metadata_image_cache_retention_cursor
		SET after_completed_at = DEFAULT, after_id = DEFAULT, cycle_started_at = DEFAULT`); err != nil {
		t.Fatal(err)
	}
	id := fmt.Sprintf("artwork-retention-%d", time.Now().UnixNano())
	t.Cleanup(func() {
		_, _ = pool.Exec(ctx, `DELETE FROM metadata_image_cache_jobs WHERE series_id = $1`, id)
		_, _ = pool.Exec(ctx, `DELETE FROM media_items WHERE content_id = $1`, id)
		_, _ = pool.Exec(ctx, `DELETE FROM people WHERE name = $1`, id)
	})
	exec := func(query string) {
		t.Helper()
		if _, err := pool.Exec(ctx, query, id); err != nil {
			t.Fatal(err)
		}
	}
	items := catalog.NewItemRepository(pool)
	jobs := NewImageCacheJobRepository(pool)
	service := &MetadataService{}
	service.SetAutoCacheImages(true)
	service.SetImageCacheJobEnqueuer(jobs)

	// Observe what a worker would actually fetch for this title.
	refresh := func(ctx context.Context) map[string]string {
		t.Helper()
		item, err := items.GetByID(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if err := service.enqueueItemImages(ctx, item, nil, nil); err != nil {
			t.Fatal(err)
		}
		claimed, err := jobs.claimDueForTarget(ctx, "worker", id, 10)
		if err != nil {
			t.Fatal(err)
		}
		sources := make(map[string]string)
		for _, job := range claimed {
			sources[job.ImageType] = job.SourcePath
			if err := jobs.MarkSucceeded(ctx, job.ID, "worker"); err != nil {
				t.Fatal(err)
			}
		}
		return sources
	}

	exec(`INSERT INTO media_items (content_id, type, title, tmdb_id,
			poster_source_path, backdrop_source_path, logo_source_path, banner_source_path, thumb_source_path)
		VALUES ($1, 'movie', $1, '603', 'tmdb://poster/old.jpg', 'tmdb://backdrop/a.jpg',
			'file:///media/Movie/logo.png?v=10-20', 'file:///media/Movie/banner.jpg?v=30-40',
			'nfo+https://img.example.org/thumb.jpg')`)
	if got := refresh(ctx); len(got) != 5 {
		t.Fatalf("initial refresh queued %v, want all five images", got)
	}

	// The movie still shows four stored images. Its banner was removed.
	exec(`UPDATE media_items SET poster_path = 'cached/poster.webp', backdrop_path = 'cached/backdrop.webp',
		logo_path = 'cached/logo.webp', thumb_path = 'cached/thumb.webp', banner_source_path = '' WHERE content_id = $1`)
	exec(`UPDATE metadata_image_cache_jobs SET completed_at = NOW() -
		CASE WHEN image_type = 'banner' THEN interval '32 days' ELSE interval '33 days' END
		WHERE target_content_id = $1`)
	before := time.Now().Add(-imageCacheSucceededRetention)
	// A full page of retained jobs must not hide the obsolete banner or
	// keep the drain running after it has checked the last page.
	for _, wantWork := range []bool{true, false} {
		if _, err := jobs.DeleteSucceededBefore(ctx, before, 3); err != nil {
			t.Fatal(err)
		}
		if work, err := jobs.HasDrainWork(ctx, before); err != nil || work != wantWork {
			t.Fatalf("drain work after page = %v, %v, want %v", work, err, wantWork)
		}
	}
	var obsolete bool
	if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM metadata_image_cache_jobs
		WHERE target_content_id = $1 AND image_type = 'banner')`, id).Scan(&obsolete); err != nil {
		t.Fatal(err)
	}
	if obsolete {
		t.Error("cleanup kept the removed banner's job")
	}
	if got := refresh(ctx); len(got) != 0 {
		t.Fatalf("refresh after cleanup queued unchanged artwork: %v", got)
	}
	// The next pass must revisit the old poster, even though the first
	// pass kept its job. The backdrop below goes missing between passes.
	exec(`UPDATE media_items SET poster_source_path = 'tmdb://poster/new.jpg' WHERE content_id = $1`)
	if deleted, err := jobs.DeleteSucceededBefore(ctx, before.Add(imageCacheSucceededRetention+time.Minute), 10); err != nil || deleted != 1 {
		t.Fatalf("next cleanup removed %d jobs, %v, want the old poster", deleted, err)
	}
	exec(`UPDATE media_items SET backdrop_path = backdrop_source_path WHERE content_id = $1`)
	changed := map[string]string{
		ImageCacheImagePoster:   "tmdb://poster/new.jpg",
		ImageCacheImageBackdrop: "tmdb://backdrop/a.jpg",
	}
	if got := refresh(ctx); !maps.Equal(got, changed) {
		t.Fatalf("refresh queued %v, want the new poster and missing backdrop", got)
	}
	exec(`UPDATE media_items SET backdrop_path = 'cached/backdrop.webp' WHERE content_id = $1`)
	reread := map[string]string{
		ImageCacheImageLogo:  "file:///media/Movie/logo.png?v=10-20",
		ImageCacheImageThumb: "nfo+https://img.example.org/thumb.jpg",
	}
	if got := refresh(WithExplicitReread(ctx)); !maps.Equal(got, reread) {
		t.Errorf("explicit reread queued %v, want only the local logo and the NFO's thumb", got)
	}

	// With its job kept, only the repair of a missing image copies lost
	// local artwork again.
	exec(`INSERT INTO media_item_backdrops (content_id, ordinal, source_path, path)
		VALUES ($1, 1, 'file:///media/Movie/fanart2.jpg?v=50-60', 'cached/fanart2.webp')`)
	exec(`WITH actor AS (
			INSERT INTO people (id, name, photo_source_path, photo_path)
			SELECT COALESCE(MAX(id), 0) + 1, $1, 'file:///media/Movie/.actors/actor.jpg?v=70-80', 'cached/actor.webp'
			FROM people RETURNING id
		)
		INSERT INTO metadata_image_cache_jobs (target_type, target_content_id, series_id, source_path,
			provider_id, provider_content_id, image_type, status, completed_at)
		SELECT 'person', id::text, $1, 'file:///media/Movie/.actors/actor.jpg?v=70-80',
			'local', id::text, 'profile', 'succeeded', NOW() FROM actor`)
	for _, path := range []string{"cached/logo.webp", "cached/thumb.webp", "cached/fanart2.webp", "cached/actor.webp"} {
		if queued, err := jobs.EnqueueArtworkRepair(ctx, []string{path}, 1); err != nil || queued != 1 {
			t.Errorf("repair of lost %s queued %d jobs, %v, want 1", path, queued, err)
		}
	}
	// A repair keeps the title whose library roots allow the read, and the
	// folder a refresh stores the copy in.
	var sameAsRefresh int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM metadata_image_cache_jobs
		WHERE series_id = $1 AND status = 'queued'
		  AND provider_content_id = CASE target_type WHEN 'person' THEN target_content_id ELSE $1 END`, id).Scan(&sameAsRefresh); err != nil {
		t.Fatal(err)
	}
	if sameAsRefresh != 4 {
		t.Errorf("%d of 4 repairs match the job a refresh queues", sameAsRefresh)
	}
}

// Artwork that waits for storage is due again after minutes. A manual refresh
// that took it each time would last as long as the outage, and hold every other
// admin job of its server.
func TestManualRefreshTriesWaitingArtworkOnceDB(t *testing.T) {
	pool := imageCacheQueueTestPool(t)
	ctx := t.Context()
	jobs := NewImageCacheJobRepository(pool)
	id := fmt.Sprintf("series:storage-down-%d", time.Now().UnixNano())
	cleanupLocalArtworkJobs(t, pool, id)
	if err := jobs.Enqueue(ctx, EnqueueImageCacheJobInput{
		TargetType: ImageCacheTargetItem, TargetContentID: id, SeriesID: id, ProviderID: "tmdb", ProviderContentID: "1",
		ContentType: "series", ImageType: ImageCacheImagePoster, SourcePath: "tmdb://poster/a.jpg",
	}); err != nil {
		t.Fatal(err)
	}
	claim := func() int {
		t.Helper()
		claimed, err := jobs.claimDueForTarget(ctx, "refresh", id, 10)
		if err != nil {
			t.Fatal(err)
		}
		for _, job := range claimed {
			// No delay: the job is due again at once.
			if err := jobs.DeferClaimed(ctx, job.ID, "refresh", errArtworkStorageDown.Error(), 0, 0); err != nil {
				t.Fatal(err)
			}
		}
		return len(claimed)
	}
	for refresh := range 2 {
		if err := jobs.retryTargetNow(ctx, id); err != nil {
			t.Fatal(err)
		}
		if first, again := claim(), claim(); first != 1 || again != 0 {
			t.Fatalf("refresh %d claimed the waiting job %d times, then %d; want one try", refresh, first, again)
		}
	}
}

func TestImageCacheGetBacklogSplitsDueAndDeferredDB(t *testing.T) {
	pool := imageCacheQueueTestPool(t)
	ctx := t.Context()
	// GetBacklog counts the whole queue, including jobs left by other tests.
	if _, err := pool.Exec(ctx, `DELETE FROM metadata_image_cache_jobs`); err != nil {
		t.Fatal(err)
	}
	prefix := fmt.Sprintf("backlog-split-%d-", time.Now().UnixNano())
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM metadata_image_cache_jobs WHERE target_content_id LIKE $1`, prefix+"%")
	})

	insert := func(suffix, status string, nextAttemptExpr, lockedAtExpr, lockedBy string) {
		t.Helper()
		id := prefix + suffix
		query := fmt.Sprintf(`
			INSERT INTO metadata_image_cache_jobs (
				target_type, target_content_id, target_language, series_id, source_path,
				provider_id, provider_content_id, content_type, image_type,
				status, next_attempt_at, locked_at, locked_by
			) VALUES (
				'item', $1, '', $1, 'tmdb://poster/' || $1 || '.jpg',
				'tmdb', $1, 'movie', 'poster',
				$2, %s, %s, $3
			)`, nextAttemptExpr, lockedAtExpr)
		if _, err := pool.Exec(ctx, query, id, status, lockedBy); err != nil {
			t.Fatalf("insert %s: %v", suffix, err)
		}
	}

	insert("due-past", ImageCacheStatusQueued, "NOW() - interval '10 minutes'", "NULL", "")
	insert("due-now", ImageCacheStatusQueued, "NOW()", "NULL", "")
	insert("deferred-short", ImageCacheStatusQueued, "NOW() + interval '5 minutes'", "NULL", "")
	insert("deferred-week", ImageCacheStatusQueued, "NOW() + interval '7 days'", "NULL", "")
	insert("running", ImageCacheStatusRunning, "NOW() - interval '1 minute'", "NOW()", "worker-1")
	insert("succeeded", ImageCacheStatusSucceeded, "NOW() - interval '1 hour'", "NULL", "")
	insert("failed-parked", ImageCacheStatusFailed, "NOW() + interval '100 years'", "NULL", "")
	insert("failed-due", ImageCacheStatusFailed, "NOW() - interval '1 hour'", "NULL", "")

	jobs := NewImageCacheJobRepository(pool)
	got, err := jobs.GetBacklog(ctx)
	if err != nil {
		t.Fatalf("GetBacklog() error = %v", err)
	}
	want := ImageCacheBacklog{Known: true, Queued: 2, Deferred: 2, Running: 1}
	if got != want {
		t.Fatalf("GetBacklog() = %+v, want %+v", got, want)
	}
	if got.Outstanding() != 3 {
		t.Fatalf("Outstanding() = %d, want 3 (due queued + running, excluding deferred)", got.Outstanding())
	}

	// Claiming one due job moves it from Queued to Running, and deferring it
	// moves it from Running to Deferred without inflating Outstanding().
	claimed, err := jobs.ClaimDue(ctx, "worker-2", 1)
	if err != nil {
		t.Fatalf("ClaimDue() error = %v", err)
	}
	if len(claimed) != 1 {
		t.Fatalf("ClaimDue() returned %d jobs, want 1", len(claimed))
	}
	afterClaim, err := jobs.GetBacklog(ctx)
	if err != nil {
		t.Fatalf("GetBacklog() after claim error = %v", err)
	}
	wantAfterClaim := ImageCacheBacklog{Known: true, Queued: 1, Deferred: 2, Running: 2}
	if afterClaim != wantAfterClaim {
		t.Fatalf("GetBacklog() after claim = %+v, want %+v", afterClaim, wantAfterClaim)
	}

	if err := jobs.DeferClaimed(ctx, claimed[0].ID, "worker-2", localImageStorageUnavailable, 10*time.Minute, time.Hour); err != nil {
		t.Fatalf("DeferClaimed() error = %v", err)
	}
	afterDefer, err := jobs.GetBacklog(ctx)
	if err != nil {
		t.Fatalf("GetBacklog() after defer error = %v", err)
	}
	wantAfterDefer := ImageCacheBacklog{Known: true, Queued: 1, Deferred: 3, Running: 1}
	if afterDefer != wantAfterDefer {
		t.Fatalf("GetBacklog() after defer = %+v, want %+v", afterDefer, wantAfterDefer)
	}
	if afterDefer.Outstanding() != 2 {
		t.Fatalf("Outstanding() after defer = %d, want 2", afterDefer.Outstanding())
	}
}
