package metadata

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/artworkkey"
	"github.com/Silo-Server/silo-server/internal/blobstore/blobstoretest"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
)

func localArtworkTestPool(t *testing.T) *pgxpool.Pool {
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

// TestEnqueueRequeuesSucceededJobOnlyWhenAskedDB pins the per-input requeue: a
// succeeded job for an unchanged source stays succeeded unless its input asks
// to run again, and one batch can carry both kinds of input.
func TestEnqueueRequeuesSucceededJobOnlyWhenAskedDB(t *testing.T) {
	pool := localArtworkTestPool(t)
	ctx := context.Background()
	repo := NewImageCacheJobRepository(pool)
	prefix := fmt.Sprintf("local-art-requeue-%d", time.Now().UnixNano())
	kept, rerun := prefix+"-kept", prefix+"-rerun"
	ids := []string{kept, rerun}
	t.Cleanup(func() {
		_, _ = pool.Exec(ctx, `DELETE FROM metadata_image_cache_jobs WHERE target_content_id = ANY($1)`, ids)
	})
	input := func(contentID string, requeue bool) EnqueueImageCacheJobInput {
		return EnqueueImageCacheJobInput{
			TargetType:       ImageCacheTargetItem,
			TargetContentID:  contentID,
			SeriesID:         contentID,
			SourcePath:       "file:///media/Other/Show/poster.jpg",
			ContentType:      "series",
			ImageType:        ImageCacheImagePoster,
			RequeueSucceeded: requeue,
		}
	}

	if _, err := repo.EnqueueBatch(ctx, []EnqueueImageCacheJobInput{input(kept, false), input(rerun, false)}); err != nil {
		t.Fatalf("enqueue jobs: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		UPDATE metadata_image_cache_jobs
		SET status = 'succeeded', attempt_count = 1, completed_at = NOW()
		WHERE target_content_id = ANY($1)
	`, ids); err != nil {
		t.Fatalf("mark jobs succeeded: %v", err)
	}

	n, err := repo.EnqueueBatch(ctx, []EnqueueImageCacheJobInput{input(kept, false), input(rerun, true)})
	if err != nil {
		t.Fatalf("re-enqueue jobs: %v", err)
	}
	if n != 1 {
		t.Fatalf("re-enqueue affected %d rows, want 1", n)
	}
	if status, attempts := readImageCacheJobState(t, pool, kept); status != ImageCacheStatusSucceeded || attempts != 1 {
		t.Fatalf("unflagged job = %s/%d, want %s/1", status, attempts, ImageCacheStatusSucceeded)
	}
	if status, attempts := readImageCacheJobState(t, pool, rerun); status != ImageCacheStatusQueued || attempts != 0 {
		t.Fatalf("flagged job = %s/%d, want %s/0", status, attempts, ImageCacheStatusQueued)
	}
}

// republishingItemTargets is the real item target. When republish is set, an
// admin picks the old copy again right after the image cache moves the item
// to its new one, publishing the key the re-cache just replaced.
type republishingItemTargets struct {
	items     *catalog.ItemRepository
	details   *catalog.DetailService
	republish string
}

func (r republishingItemTargets) UpdateArtworkIfSourceMatches(ctx context.Context, contentID, imageType, sourcePath, cachedPath, thumbhash string) (bool, error) {
	updated, err := r.items.UpdateArtworkIfSourceMatches(ctx, contentID, imageType, sourcePath, cachedPath, thumbhash)
	if err != nil || !updated || r.republish == "" {
		return updated, err
	}
	return true, r.details.PublishArtworkSelection(ctx, catalog.ArtworkSelection{
		TargetContentID: contentID, ImageType: imageType, StoredPath: r.republish,
		SourcePath: sourcePath,
	})
}

// A re-cached sidecar leaves its old copy to the artwork revision GC, which
// deletes it once nothing references it. An admin pick of the same bytes
// shares the old copy's key, so a copy published again in the meantime stays.
func TestRecachedSidecarRetiresTheOldCopyThroughRevisionGCDB(t *testing.T) {
	pool := localArtworkTestPool(t)
	ctx := context.Background()
	run := fmt.Sprintf("sidecar-recache-%d", time.Now().UnixNano())
	t.Cleanup(func() {
		_, _ = pool.Exec(ctx, `DELETE FROM media_items WHERE content_id LIKE $1`, run+"-%")
		_, _ = pool.Exec(ctx, `DELETE FROM artwork_revision_gc_candidates WHERE original_path LIKE $1`, "local/movies/"+run+"-%")
	})
	items := catalog.NewItemRepository(pool)
	details := catalog.NewDetailService(items, catalog.NewEpisodeRepository(pool), catalog.NewSeasonRepository(pool), catalog.NewPersonRepository(pool), nil)
	store := blobstoretest.New()
	root := t.TempDir()

	// recache stores oldPath as the item's cached sidecar, replaces the
	// sidecar's bytes, and runs its cache job.
	recache := func(name string, republish bool) (oldKeys []string) {
		t.Helper()
		contentID := run + "-" + name
		oldPath := "local/movies/" + contentID + "/00000000/poster/original.webp"
		sidecar := filepath.Join(root, name+".jpg")
		if err := os.WriteFile(sidecar, []byte("replaced "+name), 0o644); err != nil {
			t.Fatal(err)
		}
		source := "file://" + sidecar
		if err := items.Upsert(ctx, &models.MediaItem{
			ContentID: contentID, Type: "movie", Title: name, Status: "matched",
			PosterPath: oldPath, PosterSourcePath: source,
		}); err != nil {
			t.Fatal(err)
		}
		oldKeys = artworkkey.ObjectKeys(oldPath, "poster")
		for _, key := range oldKeys {
			if err := store.Put(ctx, key, []byte("old")); err != nil {
				t.Fatal(err)
			}
		}
		job := localArtworkJob(source)
		job.TargetContentID, job.SeriesID, job.ProviderContentID = contentID, contentID, contentID
		jobs := &fakeImageCacheJobs{claimed: []*models.MetadataImageCacheJob{job}}
		targets := republishingItemTargets{items: items, details: details}
		if republish {
			targets.republish = oldPath
		}
		p := NewImageCacheProcessorWithTargets(jobs, &fakeByteImageCacher{}, nil, ImageCacheProcessorTargets{Items: targets})
		p.SetLibraryRootResolver(&fakeLibraryRootResolver{roots: []string{root}})
		if stats, err := p.RunOnce(ctx, "w1", 10, 1); err != nil || stats.Succeeded != 1 {
			t.Fatalf("%s RunOnce = %+v, %v (failed text %q)", name, stats, err, jobs.failedText)
		}
		got, err := items.GetByID(ctx, contentID)
		if err != nil {
			t.Fatal(err)
		}
		if republish != (got.PosterPath == oldPath) {
			t.Fatalf("%s poster = %q after the re-cache", name, got.PosterPath)
		}
		return oldKeys
	}
	republished := recache("republished", true)
	replaced := recache("replaced", false)
	for _, key := range append(append([]string(nil), republished...), replaced...) {
		if _, err := store.Stat(ctx, key); err != nil {
			t.Fatalf("%s is gone before its grace period ended: %v", key, err)
		}
	}

	// End the grace period, then collect.
	if _, err := pool.Exec(ctx, `
		UPDATE artwork_revision_gc_candidates SET not_before = NOW() - interval '1 second', next_attempt_at = NOW() - interval '1 second'
		WHERE original_path LIKE $1`, "local/movies/"+run+"-%"); err != nil {
		t.Fatal(err)
	}
	if _, err := NewArtworkRevisionGarbageCollector(pool, store).Run(ctx); err != nil {
		t.Fatal(err)
	}
	for _, key := range republished {
		if _, err := store.Stat(ctx, key); err != nil {
			t.Errorf("republished %s was deleted: %v", key, err)
		}
	}
	for _, key := range replaced {
		if _, err := store.Stat(ctx, key); err == nil {
			t.Errorf("replaced %s outlived its grace period", key)
		}
	}
}

// interleavingCacher stands in for the artwork store and runs during, with the
// number of the call, once a worker has read the file and before it finishes
// its job, which is the window an explicit re-read can land in.
type interleavingCacher struct {
	fakeByteImageCacher
	during    func(call int)
	failFirst bool
}

func (c *interleavingCacher) CacheImageBytes(ctx context.Context, data []byte, req CacheImageRequest) (*CacheImageResult, error) {
	call := len(c.byteReqs) + 1
	if c.during != nil {
		c.during(call)
	}
	if c.failFirst && call == 1 {
		c.byteReqs = append(c.byteReqs, data)
		return nil, errors.New("artwork store unavailable")
	}
	return c.fakeByteImageCacher.CacheImageBytes(ctx, data, req)
}

// rereadCopy is one poster job being copied by a worker, with the processor
// and cacher that copy it.
type rereadCopy struct {
	contentID string
	path      string
	processor *ImageCacheProcessor
	cacher    *interleavingCacher
	job       *models.MetadataImageCacheJob
}

// rereadHarness queues, claims and inspects the jobs of
// TestExplicitRereadStartsFreshCopyDB.
type rereadHarness struct {
	pool  *pgxpool.Pool
	repo  *ImageCacheJobRepository
	items *catalog.ItemRepository
	run   string
}

func (h *rereadHarness) input(f *rereadCopy, requeue, reread bool) EnqueueImageCacheJobInput {
	return EnqueueImageCacheJobInput{
		TargetType: ImageCacheTargetItem, TargetContentID: f.contentID, SeriesID: f.contentID,
		SourcePath: "file://" + f.path, ContentType: "movies", ImageType: ImageCacheImagePoster,
		RequeueSucceeded: requeue, Reread: reread,
	}
}

func (h *rereadHarness) jobRow(t *testing.T, f *rereadCopy) (status string, attempts int, rerun bool, lockedBy, lastError string) {
	t.Helper()
	if err := h.pool.QueryRow(context.Background(), `
		SELECT status, attempt_count, rerun_requested, locked_by, last_error
		FROM metadata_image_cache_jobs WHERE target_content_id = $1`, f.contentID).Scan(&status, &attempts, &rerun, &lockedBy, &lastError); err != nil {
		t.Fatalf("read job: %v", err)
	}
	return status, attempts, rerun, lockedBy, lastError
}

// start queues the poster's job, has a worker claim it, and returns the copy
// with the worker about to copy.
func (h *rereadHarness) start(t *testing.T, name string) *rereadCopy {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	f := &rereadCopy{contentID: h.run + "-" + name, path: filepath.Join(dir, "poster.jpg")}
	if err := os.WriteFile(f.path, []byte("old bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := h.items.Upsert(ctx, &models.MediaItem{
		ContentID: f.contentID, Type: "movie", Title: name, Status: "matched",
		PosterSourcePath: "file://" + f.path,
	}); err != nil {
		t.Fatal(err)
	}
	if err := h.repo.Enqueue(ctx, h.input(f, false, false)); err != nil {
		t.Fatal(err)
	}
	f.cacher = &interleavingCacher{fakeByteImageCacher: fakeByteImageCacher{thumbhash: "th"}}
	f.processor = NewImageCacheProcessorWithTargets(h.repo, f.cacher, nil, ImageCacheProcessorTargets{Items: h.items})
	f.processor.SetLibraryRootResolver(&fakeLibraryRootResolver{roots: []string{dir}})
	claimed, err := h.repo.claimDueForTarget(ctx, "worker-1", f.contentID, 1)
	if err != nil || len(claimed) != 1 {
		t.Fatalf("claim = %d jobs, %v; want the queued poster job", len(claimed), err)
	}
	f.job = claimed[0]
	return f
}

func (h *rereadHarness) enqueue(t *testing.T, f *rereadCopy, requeue, reread bool) {
	t.Helper()
	if _, err := h.repo.EnqueueBatch(context.Background(), []EnqueueImageCacheJobInput{h.input(f, requeue, reread)}); err != nil {
		t.Fatalf("enqueue: %v", err)
	}
}

// request changes the file under the running copy, then has a scan and, unless
// scanOnly, an explicit refresh enqueue the same source.
func (h *rereadHarness) request(t *testing.T, f *rereadCopy, scanOnly bool) {
	t.Helper()
	f.cacher.during = func(call int) {
		if call != 1 {
			return
		}
		if err := os.WriteFile(f.path, []byte("new bytes, longer"), 0o644); err != nil {
			t.Error(err)
		}
		// A scan's enqueue, with or without a cached copy to keep.
		h.enqueue(t, f, false, false)
		h.enqueue(t, f, true, false)
		if status, _, rerun, _, _ := h.jobRow(t, f); status != ImageCacheStatusRunning || rerun {
			t.Errorf("after a scan's enqueue the job is %s with rerun_requested %v, want running and not requested", status, rerun)
		}
		if scanOnly {
			return
		}
		h.enqueue(t, f, false, true)
		if status, _, rerun, lockedBy, _ := h.jobRow(t, f); status != ImageCacheStatusRunning || !rerun || lockedBy != "worker-1" {
			t.Errorf("after an explicit enqueue the job is %s with rerun_requested %v and lease %q, want the running copy kept and a rerun requested", status, rerun, lockedBy)
		}
	}
}

func (h *rereadHarness) wantFreshJob(t *testing.T, f *rereadCopy) {
	t.Helper()
	if status, attempts, rerun, lockedBy, lastError := h.jobRow(t, f); status != ImageCacheStatusQueued || attempts != 0 || rerun || lockedBy != "" || lastError != "" {
		t.Fatalf("after the first copy finished the job is %s/%d rerun %v lease %q error %q, want a fresh queued job", status, attempts, rerun, lockedBy, lastError)
	}
}

func (h *rereadHarness) wantCopies(t *testing.T, f *rereadCopy, want ...string) {
	t.Helper()
	var got []string
	for _, data := range f.cacher.byteReqs {
		got = append(got, string(data))
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("copies = %q, want %q", got, want)
	}
}

// TestExplicitRereadStartsFreshCopyDB pins that an admin's explicit re-read is
// not satisfied by a copy that was already running: that copy may have read the
// file before the request, so its job goes back to the queue when it finishes,
// whether it succeeded or failed, and the next copy publishes last. A scan's
// enqueue of the same source leaves the running copy alone.
func TestExplicitRereadStartsFreshCopyDB(t *testing.T) {
	pool := localArtworkTestPool(t)
	ctx := context.Background()
	h := &rereadHarness{
		pool: pool, repo: NewImageCacheJobRepository(pool), items: catalog.NewItemRepository(pool),
		run: fmt.Sprintf("explicit-reread-%d", time.Now().UnixNano()),
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(ctx, `DELETE FROM metadata_image_cache_jobs WHERE target_content_id LIKE $1`, h.run+"-%")
		_, _ = pool.Exec(ctx, `DELETE FROM media_items WHERE content_id LIKE $1`, h.run+"-%")
	})

	t.Run("a copy that succeeded runs again", func(t *testing.T) {
		f := h.start(t, "succeeded")
		h.request(t, f, false)
		if outcome := f.processor.processOne(ctx, f.job).outcome; outcome != "succeeded" {
			t.Fatalf("first copy outcome = %q, want succeeded", outcome)
		}
		h.wantFreshJob(t, f)
		if err := f.processor.CacheTargetArtwork(ctx, f.contentID); err != nil {
			t.Fatalf("drain: %v", err)
		}
		h.wantCopies(t, f, "old bytes", "new bytes, longer")
		if status, _, rerun, _, _ := h.jobRow(t, f); status != ImageCacheStatusSucceeded || rerun {
			t.Fatalf("after the second copy the job is %s with rerun_requested %v, want succeeded", status, rerun)
		}
	})

	t.Run("a copy that failed runs again with a fresh budget", func(t *testing.T) {
		f := h.start(t, "failed")
		f.cacher.failFirst = true
		h.request(t, f, false)
		if outcome := f.processor.processOne(ctx, f.job).outcome; outcome != "failed" {
			t.Fatalf("first copy outcome = %q, want failed", outcome)
		}
		h.wantFreshJob(t, f)
		if err := f.processor.CacheTargetArtwork(ctx, f.contentID); err != nil {
			t.Fatalf("drain: %v", err)
		}
		h.wantCopies(t, f, "old bytes", "new bytes, longer")
	})

	// A copy returned to the queue unfinished (a canceled run, a lost lease)
	// keeps the request; the copy claimed next reads the file after it, so it
	// answers the request and no third copy follows.
	t.Run("a copy claimed after the request answers it", func(t *testing.T) {
		f := h.start(t, "requeued")
		h.enqueue(t, f, false, true)
		if err := os.WriteFile(f.path, []byte("new bytes, longer"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := h.repo.RequeueClaimed(ctx, []int64{f.job.ID}, "worker-1"); err != nil {
			t.Fatal(err)
		}
		if err := f.processor.CacheTargetArtwork(ctx, f.contentID); err != nil {
			t.Fatalf("drain: %v", err)
		}
		h.wantCopies(t, f, "new bytes, longer")
		if status, _, rerun, _, _ := h.jobRow(t, f); status != ImageCacheStatusSucceeded || rerun {
			t.Fatalf("the job is %s with rerun_requested %v, want succeeded and not requested", status, rerun)
		}
	})

	t.Run("a scan's enqueue leaves the running copy to finish", func(t *testing.T) {
		f := h.start(t, "scan")
		h.request(t, f, true)
		if outcome := f.processor.processOne(ctx, f.job).outcome; outcome != "succeeded" {
			t.Fatalf("copy outcome = %q, want succeeded", outcome)
		}
		if status, _, rerun, _, _ := h.jobRow(t, f); status != ImageCacheStatusSucceeded || rerun {
			t.Fatalf("the job is %s with rerun_requested %v, want succeeded and not requested", status, rerun)
		}
		h.wantCopies(t, f, "old bytes")
	})
}
