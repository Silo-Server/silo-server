package metadata

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/models"
)

// localArtworkTestStore is the real queue with the target-row read answered
// as if every job's target still names its source, so the tests need no
// catalog rows.
type localArtworkTestStore struct {
	*ImageCacheJobRepository
}

func (s localArtworkTestStore) CurrentTargetSourcePath(_ context.Context, job *models.MetadataImageCacheJob) (string, error) {
	return job.SourcePath, nil
}

// recordingArtworkTargets records every source-matched artwork update, from
// any of the processor's target types. Copies run on pool goroutines.
type recordingArtworkTargets struct {
	mu      sync.Mutex
	updates map[string]string // "<target type>:<id>:<image type>" -> cached path
}

func newRecordingArtworkTargets() *recordingArtworkTargets {
	return &recordingArtworkTargets{updates: make(map[string]string)}
}

func (r *recordingArtworkTargets) record(key, cachedPath string) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.updates[key] = cachedPath
	return true, nil
}

type recordingItemTargets struct{ *recordingArtworkTargets }

func (r recordingItemTargets) UpdateArtworkIfSourceMatches(_ context.Context, contentID, imageType, _, cachedPath, _ string) (bool, error) {
	return r.record(ImageCacheTargetItem+":"+contentID+":"+imageType, cachedPath)
}

type recordingSeasonTargets struct{ *recordingArtworkTargets }

func (r recordingSeasonTargets) UpdateArtworkIfSourceMatches(_ context.Context, contentID, imageType, _, cachedPath, _ string) (bool, error) {
	return r.record(ImageCacheTargetSeason+":"+contentID+":"+imageType, cachedPath)
}

type recordingEpisodeTargets struct{ *recordingArtworkTargets }

func (r recordingEpisodeTargets) UpdateStillIfSourceMatches(_ context.Context, contentID, _, cachedPath, _ string) (bool, error) {
	return r.record(ImageCacheTargetEpisode+":"+contentID+":"+ImageCacheImageStill, cachedPath)
}

type recordingItemBackdropTargets struct{ *recordingArtworkTargets }

func (r recordingItemBackdropTargets) UpdateArtworkIfSourceMatches(_ context.Context, id int64, _, cachedPath, _ string) (bool, error) {
	return r.record(ImageCacheTargetItemBackdrop+":"+strconv.FormatInt(id, 10)+":"+ImageCacheImageBackdrop, cachedPath)
}

type recordingPersonTargets struct{ *recordingArtworkTargets }

func (r recordingPersonTargets) UpdatePhotoIfSourceMatches(_ context.Context, personID int64, _, cachedPath, _ string) (bool, error) {
	return r.record(ImageCacheTargetPerson+":"+strconv.FormatInt(personID, 10)+":"+ImageCacheImageProfile, cachedPath)
}

// syncByteImageCacher is a goroutine-safe byte cacher that builds keys the way
// the real cacher does.
type syncByteImageCacher struct {
	fakeImageCacher
	mu    sync.Mutex
	calls int
}

func (c *syncByteImageCacher) CacheImageBytes(_ context.Context, _ []byte, req CacheImageRequest) (*CacheImageResult, error) {
	c.mu.Lock()
	c.calls++
	c.mu.Unlock()
	return &CacheImageResult{
		BasePath: fmt.Sprintf("%s/%s/%s/%s/%s", req.ProviderID, req.ContentType, req.ContentID, req.KeyDiscriminator, ImageTypeToString(req.ImageType)),
		Ext:      ".webp",
	}, nil
}

func newLocalArtworkDBProcessor(pool *pgxpool.Pool, roots []string) (*ImageCacheProcessor, *recordingArtworkTargets, *syncByteImageCacher) {
	targets := newRecordingArtworkTargets()
	cacher := &syncByteImageCacher{}
	p := NewImageCacheProcessorWithTargets(localArtworkTestStore{NewImageCacheJobRepository(pool)}, cacher, nil, ImageCacheProcessorTargets{
		Items:         recordingItemTargets{targets},
		ItemBackdrops: recordingItemBackdropTargets{targets},
		Seasons:       recordingSeasonTargets{targets},
		Episodes:      recordingEpisodeTargets{targets},
		People:        recordingPersonTargets{targets},
	})
	p.SetLibraryRootResolver(&fakeLibraryRootResolver{roots: roots})
	return p, targets, cacher
}

type localArtworkJobRow struct {
	status        string
	attempts      int
	lastError     string
	nextAttemptIn time.Duration
}

func readLocalArtworkJob(t *testing.T, pool *pgxpool.Pool, targetType, targetID, imageType string) localArtworkJobRow {
	t.Helper()
	var row localArtworkJobRow
	var seconds float64
	if err := pool.QueryRow(context.Background(), `
		SELECT status, attempt_count, last_error, EXTRACT(EPOCH FROM next_attempt_at - NOW())
		FROM metadata_image_cache_jobs
		WHERE target_type = $1 AND target_content_id = $2 AND image_type = $3 AND target_language = ''
	`, targetType, targetID, imageType).Scan(&row.status, &row.attempts, &row.lastError, &seconds); err != nil {
		t.Fatalf("read %s %s %s job: %v", targetType, targetID, imageType, err)
	}
	row.nextAttemptIn = time.Duration(seconds * float64(time.Second))
	return row
}

func cleanupLocalArtworkJobs(t *testing.T, pool *pgxpool.Pool, scope string) {
	t.Helper()
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `
			DELETE FROM metadata_image_cache_jobs WHERE target_content_id LIKE $1 || '%' OR series_id = $1
		`, scope)
	})
}

func writeSidecar(t *testing.T, path string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(path, []byte("sidecar "+path), 0o644); err != nil {
		t.Fatalf("write sidecar: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat sidecar: %v", err)
	}
	return LocalImageSourceURL(path, info.Size(), info.ModTime())
}

// TestLocalArtworkRetriesWithoutLibraryRootDB pins how a claimer that cannot
// serve a local job records it. A server without the file's storage mounted
// (the library root absent, an empty mount point, or a share nested in a
// present root) releases the job without counting an attempt and without the
// week-long stable-failure delay, and waits longer when that repeats. A file
// missing from a folder the server does see stays a stable failure, and
// confinement still rejects a symlink escaping the root.
func TestLocalArtworkRetriesWithoutLibraryRootDB(t *testing.T) {
	pool := imageCacheQueueTestPool(t)
	ctx := context.Background()

	repo := NewImageCacheJobRepository(pool)
	claimAndProcess := func(t *testing.T, contentID string, roots []string) localArtworkJobRow {
		t.Helper()
		if _, err := pool.Exec(ctx, `
			UPDATE metadata_image_cache_jobs SET next_attempt_at = NOW() WHERE target_content_id = $1
		`, contentID); err != nil {
			t.Fatalf("make job due: %v", err)
		}
		jobs, err := repo.claimDueForTarget(ctx, "mountless-server", contentID, 1)
		if err != nil || len(jobs) != 1 {
			t.Fatalf("claim = %d jobs, %v; want 1", len(jobs), err)
		}
		p, _, _ := newLocalArtworkDBProcessor(pool, roots)
		p.runClaimedJobs(ctx, "mountless-server", jobs, 1, time.Now(), false)
		return readLocalArtworkJob(t, pool, ImageCacheTargetItem, contentID, ImageCacheImagePoster)
	}
	enqueue := func(t *testing.T, source string) string {
		t.Helper()
		contentID := fmt.Sprintf("movie:local-root-%d", time.Now().UnixNano())
		cleanupLocalArtworkJobs(t, pool, contentID)
		if err := repo.Enqueue(ctx, EnqueueImageCacheJobInput{
			TargetType: ImageCacheTargetItem, TargetContentID: contentID, SeriesID: contentID,
			ContentType: "movie", ImageType: ImageCacheImagePoster, SourcePath: source,
		}); err != nil {
			t.Fatalf("enqueue: %v", err)
		}
		return contentID
	}
	run := func(t *testing.T, roots []string, source string) localArtworkJobRow {
		t.Helper()
		return claimAndProcess(t, enqueue(t, source), roots)
	}
	assertDeferred := func(t *testing.T, got localArtworkJobRow) {
		t.Helper()
		if got.status != ImageCacheStatusQueued || got.attempts != 0 ||
			!strings.HasPrefix(got.lastError, localImageStorageUnavailable) ||
			got.nextAttemptIn < imageCacheRootUnavailableRetry-time.Minute || got.nextAttemptIn > imageCacheRootUnavailableRetry+time.Minute {
			t.Fatalf("job = %+v, want queued again in %s with no attempt counted", got, imageCacheRootUnavailableRetry)
		}
	}
	assertStableFailure := func(t *testing.T, got localArtworkJobRow, wantError string) {
		t.Helper()
		if got.status != ImageCacheStatusQueued || got.attempts != 1 || !strings.Contains(got.lastError, wantError) ||
			got.nextAttemptIn < imageCacheDeferredRetry-time.Hour {
			t.Fatalf("job = %+v, want one attempt counted, %q, and the %s stable-failure delay", got, wantError, imageCacheDeferredRetry)
		}
	}

	t.Run("root absent on this server", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "unmounted")
		source := "file://" + filepath.Join(root, "Film", "poster.jpg") + "?v=12-1700000000"
		contentID := enqueue(t, source)
		assertDeferred(t, claimAndProcess(t, contentID, []string{root}))
		if waiting, err := repo.targetHasDeferredLocalJobs(ctx, contentID); err != nil || !waiting {
			t.Fatalf("targetHasDeferredLocalJobs = %v, %v; want the deferred job reported", waiting, err)
		}

		// Deferred again for the same reason, it waits longer, still without
		// counting an attempt.
		got := claimAndProcess(t, contentID, []string{root})
		if got.status != ImageCacheStatusQueued || got.attempts != 0 ||
			got.nextAttemptIn < imageCacheRootUnavailableRepeatRetry-time.Minute {
			t.Fatalf("repeat deferral = %+v, want queued again in %s with no attempt counted", got, imageCacheRootUnavailableRepeatRetry)
		}

		// This server's discovery copy, which ignores the deferral, cannot
		// push the job further out either.
		if _, err := pool.Exec(ctx, `
			UPDATE metadata_image_cache_jobs SET next_attempt_at = NOW() + interval '20 minutes' WHERE target_content_id = $1
		`, contentID); err != nil {
			t.Fatalf("shorten the wait: %v", err)
		}
		before := 20 * time.Minute
		job, err := repo.claimQueuedLocalJob(ctx, EnqueueImageCacheJobInput{
			TargetType: ImageCacheTargetItem, TargetContentID: contentID, ImageType: ImageCacheImagePoster, SourcePath: source,
		}, "mountless-copy")
		if err != nil || job == nil {
			t.Fatalf("discovery claim of the deferred job = %+v, %v", job, err)
		}
		p, _, _ := newLocalArtworkDBProcessor(pool, []string{root})
		p.runClaimedJobs(ctx, "mountless-copy", []*models.MetadataImageCacheJob{job}, 1, time.Now(), false)
		if got := readLocalArtworkJob(t, pool, ImageCacheTargetItem, contentID, ImageCacheImagePoster); got.status != ImageCacheStatusQueued ||
			got.attempts != 0 || got.nextAttemptIn > before+time.Minute {
			t.Fatalf("after a discovery copy = %+v, want queued with its wait (%s) kept", got, before)
		}

		// A manual refresh starts the deferral over, so refreshing on this
		// server does not push the job to the long delay; also when the
		// deferral had already run out.
		if err := repo.retryTargetNow(ctx, contentID); err != nil {
			t.Fatalf("retryTargetNow: %v", err)
		}
		assertDeferred(t, claimAndProcess(t, contentID, []string{root}))
		if _, err := pool.Exec(ctx, `
			UPDATE metadata_image_cache_jobs SET next_attempt_at = NOW() - interval '1 second' WHERE target_content_id = $1
		`, contentID); err != nil {
			t.Fatalf("let the deferral run out: %v", err)
		}
		if err := repo.retryTargetNow(ctx, contentID); err != nil {
			t.Fatalf("retryTargetNow: %v", err)
		}
		assertDeferred(t, claimAndProcess(t, contentID, []string{root}))
	})

	t.Run("root is an empty mount point", func(t *testing.T) {
		root := t.TempDir()
		assertDeferred(t, run(t, []string{root}, "file://"+filepath.Join(root, "Film", "poster.jpg")+"?v=12-1700000000"))
	})

	t.Run("file missing from a mounted folder", func(t *testing.T) {
		root := t.TempDir()
		writeSidecar(t, filepath.Join(root, "Film", "Film.mkv"))
		assertStableFailure(t, run(t, []string{root}, "file://"+filepath.Join(root, "Film", "poster.jpg")+"?v=12-1700000000"), "local image missing")
	})

	t.Run("symlink escaping a present root", func(t *testing.T) {
		root := t.TempDir()
		outside := t.TempDir()
		writeSidecar(t, filepath.Join(outside, "poster.jpg"))
		if err := os.Symlink(outside, filepath.Join(root, "Film")); err != nil {
			t.Fatalf("symlink: %v", err)
		}
		assertStableFailure(t, run(t, []string{root}, "file://"+filepath.Join(root, "Film", "poster.jpg")+"?v=12-1700000000"), "outside library roots")

		// A file missing behind a link to an empty folder outside the root
		// fails too: that folder says nothing about the library's storage.
		if err := os.Symlink(t.TempDir(), filepath.Join(root, "Art")); err != nil {
			t.Fatalf("symlink: %v", err)
		}
		assertStableFailure(t, run(t, []string{root}, "file://"+filepath.Join(root, "Art", "poster.jpg")+"?v=12-1700000000"), "local image missing")
	})
}
