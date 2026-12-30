package metadata

import (
	"context"
	"errors"
	"fmt"

	"slices"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Silo-Server/silo-server/internal/blobstore"
	"github.com/Silo-Server/silo-server/internal/models"
)

type fakeImageCacheJobs struct {
	claimed       []*models.MetadataImageCacheJob
	succeededID   int64
	failedID      int64
	failedText    string
	deletedCount  int
	requeuedIDs   []int64
	currentSource *string // when set, overrides CurrentTargetSourcePath
}

type targetImageCacheJobs struct {
	fakeImageCacheJobs
	retriedTarget  string
	retryCalls     int
	claimedTarget  string
	targetClaims   [][]*models.MetadataImageCacheJob
	targetCalls    int
	runningResults []bool
	runningCalls   int
	alwaysRunning  bool
	// deferredElsewhere answers targetHasDeferredLocalJobs.
	deferredElsewhere bool
}

func (f *targetImageCacheJobs) targetHasDeferredLocalJobs(context.Context, string) (bool, error) {
	return f.deferredElsewhere, nil
}

func (f *targetImageCacheJobs) retryTargetNow(_ context.Context, targetContentID string) error {
	f.retriedTarget = targetContentID
	f.retryCalls++
	return nil
}

func (f *targetImageCacheJobs) claimDueForTarget(_ context.Context, _ string, targetContentID string, _ int) ([]*models.MetadataImageCacheJob, error) {
	f.claimedTarget = targetContentID
	var jobs []*models.MetadataImageCacheJob
	if f.targetCalls < len(f.targetClaims) {
		jobs = f.targetClaims[f.targetCalls]
	}
	f.targetCalls++
	return jobs, nil
}

func (f *targetImageCacheJobs) targetHasRunningJobs(context.Context, string) (bool, error) {
	running := f.alwaysRunning
	if f.runningCalls < len(f.runningResults) {
		running = f.runningResults[f.runningCalls]
	}
	f.runningCalls++
	return running, nil
}

func (f *fakeImageCacheJobs) ClaimDue(context.Context, string, int) ([]*models.MetadataImageCacheJob, error) {
	return f.claimed, nil
}

func (f *fakeImageCacheJobs) MarkSucceeded(_ context.Context, id int64, _ string) error {
	f.succeededID = id
	return nil
}

func (f *fakeImageCacheJobs) MarkFailed(_ context.Context, id int64, _ int, _ string, errText string) error {
	f.failedID = id
	f.failedText = errText
	return nil
}

func (f *fakeImageCacheJobs) RequeueClaimed(_ context.Context, ids []int64, _ string) error {
	f.requeuedIDs = append(f.requeuedIDs, ids...)
	return nil
}

func (f *fakeImageCacheJobs) CurrentTargetSourcePath(_ context.Context, job *models.MetadataImageCacheJob) (string, error) {
	if f.currentSource != nil {
		return *f.currentSource, nil
	}
	return job.SourcePath, nil
}

func (f *fakeImageCacheJobs) EnqueueExistingProviderArtwork(context.Context, imageCacheDiscoveryCursor, int) (imageCacheDiscoveryPage, error) {
	return imageCacheDiscoveryPage{Complete: true}, nil
}

func (f *fakeImageCacheJobs) DeleteSucceededBefore(context.Context, time.Time, int) (int, error) {
	return f.deletedCount, nil
}

type loopingImageCacheJobs struct {
	enqueueResults []int
	enqueuePages   []imageCacheDiscoveryPage
	enqueueErrors  []error
	claimedResults [][]*models.MetadataImageCacheJob
	succeededIDs   []int64
	enqueueCalls   int
	enqueueLimits  []int
	enqueueCursors []imageCacheDiscoveryCursor
	claimCalls     int
	backlog        ImageCacheBacklog
	backlogCalls   int
	// mu guards succeededIDs: the processor marks jobs from concurrent workers.
	mu sync.Mutex
}

func (f *loopingImageCacheJobs) GetBacklog(context.Context) (ImageCacheBacklog, error) {
	f.backlogCalls++
	return f.backlog, nil
}

func (f *loopingImageCacheJobs) EnqueueExistingProviderArtwork(_ context.Context, cursor imageCacheDiscoveryCursor, limit int) (imageCacheDiscoveryPage, error) {
	call := f.enqueueCalls
	page := imageCacheDiscoveryPage{Next: cursor, Complete: true}
	if call < len(f.enqueuePages) {
		page = f.enqueuePages[call]
	} else if call < len(f.enqueueResults) {
		result := f.enqueueResults[call]
		page = imageCacheDiscoveryPage{
			Enqueued:   result,
			Discovered: result,
			Scanned:    result,
			Next:       imageCacheDiscoveryCursor{Surface: cursor.Surface + 1},
			Complete:   result == 0,
		}
	}
	var err error
	if call < len(f.enqueueErrors) {
		err = f.enqueueErrors[call]
	}
	f.enqueueLimits = append(f.enqueueLimits, limit)
	f.enqueueCursors = append(f.enqueueCursors, cursor)
	f.enqueueCalls++
	return page, err
}

func (f *loopingImageCacheJobs) ClaimDue(_ context.Context, workerID string, _ int) ([]*models.MetadataImageCacheJob, error) {
	var result []*models.MetadataImageCacheJob
	if f.claimCalls < len(f.claimedResults) {
		result = f.claimedResults[f.claimCalls]
		for _, job := range result {
			job.LockedBy = workerID
		}
	}
	f.claimCalls++
	return result, nil
}

func (f *loopingImageCacheJobs) MarkSucceeded(_ context.Context, id int64, _ string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.succeededIDs = append(f.succeededIDs, id)
	return nil
}

func (f *loopingImageCacheJobs) MarkFailed(context.Context, int64, int, string, string) error {
	return nil
}

func (f *loopingImageCacheJobs) RequeueClaimed(context.Context, []int64, string) error {
	return nil
}

func (f *loopingImageCacheJobs) CurrentTargetSourcePath(_ context.Context, job *models.MetadataImageCacheJob) (string, error) {
	return job.SourcePath, nil
}

func (f *loopingImageCacheJobs) DeleteSucceededBefore(context.Context, time.Time, int) (int, error) {
	return 0, nil
}

type fakeImageCacher struct {
	result *CacheImageResult
	err    error
	reqs   []CacheImageRequest
	after  func()
	// mu guards reqs: the processor caches images from concurrent workers.
	mu sync.Mutex
}

func (f *fakeImageCacher) CacheImage(_ context.Context, req CacheImageRequest) (*CacheImageResult, error) {
	f.mu.Lock()
	f.reqs = append(f.reqs, req)
	f.mu.Unlock()
	if f.after != nil {
		f.after()
	}
	if f.err != nil {
		return nil, f.err
	}
	return f.result, nil
}

type fakeImageResolver struct {
	url string
}

func (f *fakeImageResolver) ResolveImageURL(context.Context, string, string) string {
	return f.url
}

type fakeEpisodeStillUpdater struct {
	updated    bool
	contentID  string
	sourcePath string
	cachedPath string
	thumbhash  string
	// mu guards the recorded call: the processor updates targets from
	// concurrent workers.
	mu sync.Mutex
}

func (f *fakeEpisodeStillUpdater) UpdateStillIfSourceMatches(_ context.Context, contentID, sourcePath, cachedPath, thumbhash string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.contentID = contentID
	f.sourcePath = sourcePath
	f.cachedPath = cachedPath
	f.thumbhash = thumbhash
	return f.updated, nil
}

type fakeItemArtworkUpdater struct {
	updated    bool
	contentID  string
	imageType  string
	sourcePath string
	cachedPath string
	thumbhash  string
}

func (f *fakeItemArtworkUpdater) UpdateArtworkIfSourceMatches(_ context.Context, contentID, imageType, sourcePath, cachedPath, thumbhash string) (bool, error) {
	f.contentID = contentID
	f.imageType = imageType
	f.sourcePath = sourcePath
	f.cachedPath = cachedPath
	f.thumbhash = thumbhash
	return f.updated, nil
}

type fakePersonPhotoUpdater struct {
	updated    bool
	personID   int64
	sourcePath string
	cachedPath string
	thumbhash  string
}

func (f *fakePersonPhotoUpdater) UpdatePhotoIfSourceMatches(_ context.Context, personID int64, sourcePath, cachedPath, thumbhash string) (bool, error) {
	f.personID = personID
	f.sourcePath = sourcePath
	f.cachedPath = cachedPath
	f.thumbhash = thumbhash
	return f.updated, nil
}

func TestImageCacheProcessorStopsWaitingOnStuckBackgroundWorker(t *testing.T) {
	// A worker that claimed the job and died holds its lease for
	// ImageCacheLeaseDuration. The interactive refresh must not block that
	// long: it gives up and reports the artwork as still pending.
	jobs := &targetImageCacheJobs{alwaysRunning: true}
	processor := NewImageCacheProcessorWithTargets(
		jobs,
		&fakeImageCacher{},
		&fakeImageResolver{},
		ImageCacheProcessorTargets{Items: &fakeItemArtworkUpdater{}},
	)
	processor.idleWaitTimeout = 20 * time.Millisecond

	err := processor.CacheTargetArtwork(context.Background(), "series-1")
	if !errors.Is(err, ErrTargetArtworkPending) {
		t.Fatalf("CacheTargetArtwork() error = %v, want ErrTargetArtworkPending", err)
	}
	if jobs.retryCalls != 1 {
		t.Fatalf("target retry calls = %d, want 1", jobs.retryCalls)
	}
	// A hot 10 Hz poll would issue far more probes than this in 20ms.
	if jobs.runningCalls > 4 {
		t.Fatalf("running probes = %d, want a backed-off poll", jobs.runningCalls)
	}
}

// A changed source can put a running row on the next page. Completing the
// old copy must not own the replacement. A reread requested during the new
// copy only becomes claimable when that copy finishes.
func TestImageCacheProcessorDrainReplacementAndReread(t *testing.T) {
	original := testSeriesPosterJob(1, "https://example.test/a.jpg")
	replacement := testSeriesPosterJob(1, "https://example.test/b.jpg")
	reread := testSeriesPosterJob(1, replacement.SourcePath)
	jobs := &loopingImageCacheJobs{
		claimedResults: [][]*models.MetadataImageCacheJob{{original}, {replacement}, {}, {reread}},
	}
	cacher := &fakeImageCacher{result: &CacheImageResult{OriginalPath: "poster.webp"}}
	p := NewImageCacheProcessorWithTargets(jobs, cacher, nil, ImageCacheProcessorTargets{Items: syncItemArtworkUpdater{}})
	stats, err := p.DrainUntilIdle(t.Context(), "worker", 1, 1, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	if original.LockedBy == replacement.LockedBy {
		t.Error("the old copy can finish the replacement's lease")
	}
	if stats.Succeeded != 3 {
		t.Errorf("drain stopped before the reread: %+v", stats)
	}
}

func TestImageCacheProcessorRequeuesClaimedTailWhenDisabled(t *testing.T) {
	jobs := &fakeImageCacheJobs{}
	for i := int64(1); i <= 4; i++ {
		jobs.claimed = append(jobs.claimed, testEpisodeStillJob(i, 1, "tvdb://banners/episode-1.jpg", false))
	}
	cacher := &fakeImageCacher{result: &CacheImageResult{BasePath: "tvdb/series/1/seasons/1/episodes/1/still", Ext: ".webp"}}
	processor := newTestImageCacheProcessor(jobs, cacher, &fakeImageResolver{url: "https://artworks.thetvdb.com/episode.jpg"}, nil, &fakeEpisodeStillUpdater{updated: true})
	cacher.after = func() { processor.SetEnabled(false) }
	stats, err := processor.RunOnce(context.Background(), "test-worker", 4, 1)
	if err != nil {
		t.Fatalf("RunOnce() error = %v", err)
	}
	if stats.Succeeded != 1 || len(cacher.reqs) != 1 {
		t.Fatalf("stats=%+v requests=%d, want one in-flight job to finish", stats, len(cacher.reqs))
	}
	// Jobs reach the encoder in the order their sources arrive, so the one
	// that finished can be any of them; the other three go back.
	requeued := slices.Sorted(slices.Values(jobs.requeuedIDs))
	if len(requeued) != 3 || slices.Contains(requeued, jobs.succeededID) || jobs.succeededID == 0 {
		t.Fatalf("requeued IDs = %#v with job %d finished, want the other three", requeued, jobs.succeededID)
	}
}

func TestImageCacheProcessorSkipsWhenTargetSourceChanged(t *testing.T) {
	// A stale job whose target no longer references its source must not upload.
	changed := "tmdb://poster/new.jpg"
	jobs := &fakeImageCacheJobs{
		claimed:       []*models.MetadataImageCacheJob{testSeriesPosterJob(40, "tmdb://poster/old.jpg")},
		currentSource: &changed,
	}
	cacher := &fakeImageCacher{result: &CacheImageResult{BasePath: "tmdb/series/1396/poster", Ext: ".webp"}}
	resolver := &fakeImageResolver{url: "https://image.tmdb.org/t/p/original/poster.jpg"}
	items := &fakeItemArtworkUpdater{updated: true}

	processor := NewImageCacheProcessorWithTargets(jobs, cacher, resolver, ImageCacheProcessorTargets{Items: items})
	stats, err := processor.RunOnce(context.Background(), "test-worker", 10, 1)
	if err != nil {
		t.Fatalf("RunOnce() error = %v", err)
	}
	if stats.Skipped != 1 {
		t.Fatalf("Skipped = %d, want 1", stats.Skipped)
	}
	if len(cacher.reqs) != 0 {
		t.Fatalf("CacheImage called %d times, want 0 (stale job must not upload)", len(cacher.reqs))
	}
	if items.cachedPath != "" {
		t.Fatalf("item updater called with cachedPath = %q, want none", items.cachedPath)
	}
	if jobs.succeededID != 40 {
		t.Fatalf("succeededID = %d, want 40", jobs.succeededID)
	}
}

// testEpisodeStillJob returns a TVDB still job for episode 1x<episode> of
// series 1, read from source; numbered sets its season and episode numbers.
func testEpisodeStillJob(id int64, episode int, source string, numbered bool) *models.MetadataImageCacheJob {
	job := &models.MetadataImageCacheJob{
		ID:                id,
		TargetType:        ImageCacheTargetEpisode,
		TargetContentID:   fmt.Sprintf("episode-tvdb-1-1-%d", episode),
		SourcePath:        source,
		ProviderID:        "tvdb",
		ProviderContentID: "1",
		ContentType:       "series",
		ImageType:         ImageCacheImageStill,
	}
	if numbered {
		job.SeasonNumber, job.EpisodeNumber = intPointer(1), intPointer(episode)
	}
	return job
}

// testSeriesPosterJob returns a TMDB poster job for series-1, read from source.
func testSeriesPosterJob(id int64, source string) *models.MetadataImageCacheJob {
	return &models.MetadataImageCacheJob{
		ID:                id,
		TargetType:        ImageCacheTargetItem,
		TargetContentID:   "series-1",
		SourcePath:        source,
		ProviderID:        "tmdb",
		ProviderContentID: "1396",
		ContentType:       "series",
		ImageType:         ImageCacheImagePoster,
	}
}

func intPointer(v int) *int {
	return &v
}

type deferringImageCacheJobs struct {
	fakeImageCacheJobs
	mu          sync.Mutex
	deferredIDs []int64
	deferText   string
}

// DeferClaimed may be called by a fetcher and an encoder at once.
func (f *deferringImageCacheJobs) DeferClaimed(_ context.Context, id int64, _ string, errText string, _, _ time.Duration) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deferredIDs = append(f.deferredIDs, id)
	f.deferText = errText
	return nil
}

// deferringTargetImageCacheJobs adds the queue's deferral to a refresh's jobs.
type deferringTargetImageCacheJobs struct {
	*targetImageCacheJobs
	deferring deferringImageCacheJobs
}

func (f *deferringTargetImageCacheJobs) DeferClaimed(ctx context.Context, id int64, lockedBy, errText string, delay, repeatDelay time.Duration) error {
	return f.deferring.DeferClaimed(ctx, id, lockedBy, errText, delay, repeatDelay)
}

// A full artwork store must not spend the queue's attempts: failing each job
// would park every one of them for a week before the admin could free space.
// The jobs after the first wait without being downloaded.
func TestImageCacheProcessorDefersJobsWhileStorageIsFull(t *testing.T) {
	jobs := &deferringImageCacheJobs{fakeImageCacheJobs: fakeImageCacheJobs{claimed: []*models.MetadataImageCacheJob{
		testSeriesPosterJob(41, "tmdb://poster/a.jpg"),
		testSeriesPosterJob(42, "tmdb://poster/b.jpg"),
	}}}
	cacher := &fakeImageCacher{err: fmt.Errorf("imagecache: upload poster: %w", syscall.ENOSPC)}
	resolver := &fakeImageResolver{url: "https://image.tmdb.org/t/p/original/poster.jpg"}

	processor := NewImageCacheProcessorWithTargets(jobs, cacher, resolver, ImageCacheProcessorTargets{Items: &fakeItemArtworkUpdater{updated: true}})
	stats, err := processor.RunOnce(context.Background(), "test-worker", 10, 1)
	if err != nil {
		t.Fatalf("RunOnce() error = %v", err)
	}
	if jobs.failedID != 0 || stats.Failed != 0 {
		t.Fatalf("job %d marked failed (%d failures), want every job deferred", jobs.failedID, stats.Failed)
	}
	if len(jobs.deferredIDs) != 2 || jobs.deferText != imageCacheStorageFullError || stats.Deferred != 2 {
		t.Fatalf("deferred %v (%q, stats %d), want both jobs waiting for space", jobs.deferredIDs, jobs.deferText, stats.Deferred)
	}
	if len(cacher.reqs) != 1 {
		t.Fatalf("CacheImage called %d times, want 1", len(cacher.reqs))
	}
}

// limitedImageCacheJobs hands out its jobs up to the claim's limit.
type limitedImageCacheJobs struct{ deferringImageCacheJobs }

func (f *limitedImageCacheJobs) ClaimDue(_ context.Context, _ string, limit int) ([]*models.MetadataImageCacheJob, error) {
	return f.claimed[:min(limit, len(f.claimed))], nil
}

// An artwork store that does not answer must not spend the queue's attempts,
// nor have every queued image downloaded and encoded for each of them.
func TestImageCacheProcessorPausesWhileStorageIsDown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const queued = imageCacheStorageDownAfter + 1
		jobs := &limitedImageCacheJobs{}
		for id := range queued {
			jobs.claimed = append(jobs.claimed, testSeriesPosterJob(int64(41+id), "tmdb://poster/a.jpg"))
		}
		cacher := &fakeImageCacher{err: fmt.Errorf("imagecache: upload poster: %w", blobstore.ErrThrottled)}
		resolver := &fakeImageResolver{url: "https://image.tmdb.org/t/p/original/poster.jpg"}
		processor := NewImageCacheProcessorWithTargets(jobs, cacher, resolver, ImageCacheProcessorTargets{Items: &fakeItemArtworkUpdater{updated: true}})
		run := func() ImageCacheRunStats {
			t.Helper()
			stats, err := processor.RunOnce(t.Context(), "test-worker", 10, 1)
			if err != nil {
				t.Fatal(err)
			}
			return stats
		}

		if stats := run(); stats.Failed != 0 || stats.Deferred != queued || len(cacher.reqs) != imageCacheStorageDownAfter {
			t.Fatalf("outage: %d failed, %d deferred, %d images cached; want no attempt lost and the last job put back untried", stats.Failed, stats.Deferred, len(cacher.reqs))
		}
		if stats := run(); stats.Claimed != 0 {
			t.Fatalf("claimed %d jobs right after the outage began, want none", stats.Claimed)
		}
		time.Sleep(imageCacheStorageDownPause) //nolint:forbidigo // synctest fake clock: sleeping advances time; nothing waits on the real clock.
		cacher.err, cacher.result = nil, &CacheImageResult{OriginalPath: "tmdb/series/1396/poster/original.webp"}
		if stats := run(); stats.Claimed != 1 || stats.Succeeded != 1 {
			t.Fatalf("after the pause: claimed %d, cached %d, want one job to find the store back", stats.Claimed, stats.Succeeded)
		}
		if stats := run(); stats.Claimed != queued {
			t.Fatalf("claimed %d jobs once the store answered, want all %d", stats.Claimed, queued)
		}

		// A store that takes a request and never finishes it is down as well.
		stalled := NewImageCacheProcessorWithTargets(jobs, &stalledImageCacher{splitImageCacher{encoded: make(chan struct{}, queued)}}, resolver, ImageCacheProcessorTargets{})
		jobs.deferredIDs = nil
		stats, err := stalled.RunOnce(t.Context(), "test-worker", 1, 1)
		if err != nil || stats.Failed != 0 || len(jobs.deferredIDs) != 1 {
			t.Fatalf("stalled store: %d failed, deferred %v, %v; want the job to wait", stats.Failed, jobs.deferredIDs, err)
		}

		// A manual refresh tries one page and leaves the rest to the queue,
		// also when the page ends long after its last failure.
		target := &targetImageCacheJobs{targetClaims: [][]*models.MetadataImageCacheJob{jobs.claimed, jobs.claimed}}
		refresh := NewImageCacheProcessorWithTargets(&deferringTargetImageCacheJobs{targetImageCacheJobs: target}, &lastImageLateCacher{images: queued}, resolver, ImageCacheProcessorTargets{})
		if err := refresh.CacheTargetArtwork(t.Context(), "series-1"); !errors.Is(err, ErrTargetArtworkPending) || target.targetCalls != 1 {
			t.Fatalf("manual refresh during an outage: %d claims, %v; want one and pending artwork", target.targetCalls, err)
		}

		// A failure now and then, with images stored in between, pauses nothing.
		for range 2 * imageCacheStorageDownAfter {
			processor.storageDown(t.Context(), jobs.claimed[0], blobstore.ErrThrottled)
			processor.finishCachedSource(t.Context(), jobs.claimed[1], cacher.result, nil)
		}
		if processor.storageRecentlyDown() {
			t.Fatal("paused although the store keeps storing images")
		}
	})
}

// timedImageCacher takes encode and then store for each image.
type timedImageCacher struct {
	splitImageCacher
	encode, store time.Duration
	storing, most atomic.Int32 // stores running now, and at most
}

func (c *timedImageCacher) EncodeImageBytes(_ []byte, req CacheImageRequest) (*EncodedImage, error) {
	time.Sleep(c.encode) //nolint:forbidigo // synctest fake clock: sleeping advances time; nothing waits on the real clock.
	return &EncodedImage{Request: req}, nil
}

func (c *timedImageCacher) StoreEncodedImage(ctx context.Context, _ *EncodedImage) (*CacheImageResult, error) {
	c.most.Store(max(c.most.Load(), c.storing.Add(1)))
	defer c.storing.Add(-1)
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(c.store):
		return &CacheImageResult{OriginalPath: "tmdb/series/1396/poster/original.webp"}, nil
	}
}

func (c *timedImageCacher) CacheImageBytes(ctx context.Context, data []byte, req CacheImageRequest) (*CacheImageResult, error) {
	encoded, _ := c.EncodeImageBytes(data, req)
	return c.StoreEncodedImage(ctx, encoded)
}

func newTimedProcessor(jobs ImageCacheJobClaimer, cacher *timedImageCacher) *ImageCacheProcessor {
	return NewImageCacheProcessorWithTargets(jobs, cacher, &fakeImageResolver{url: "https://image.tmdb.org/t/p/original/poster.jpg"},
		ImageCacheProcessorTargets{Items: &fakeItemArtworkUpdater{updated: true}})
}

// An image that takes a job's time to encode says nothing about storage. Taken
// for an outage it would be encoded again forever, and pause all other artwork.
// Storage that has the image and does not answer is one, however late it got it.
func TestImageCacheProcessorTellsSlowEncodesFromOutages(t *testing.T) {
	for name, tc := range map[string]struct {
		encode, store time.Duration
		want          string
	}{
		"slow encode":             {ImageCacheJobTimeout - time.Second/2, time.Second, "succeeded"},
		"encode over the limit":   {ImageCacheJobTimeout + time.Second, time.Second, "failed"},
		"slow encode, then stall": {ImageCacheJobTimeout - time.Second/2, time.Hour, imageCacheOutcomeDeferred},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				jobs := &limitedImageCacheJobs{}
				job := testSeriesPosterJob(41, "tmdb://poster/a.jpg")
				jobs.claimed = []*models.MetadataImageCacheJob{job}
				processor := newTimedProcessor(jobs, &timedImageCacher{encode: tc.encode, store: tc.store})
				stats, err := processor.RunOnce(t.Context(), "test-worker", 1, 1)
				got := map[string]int{"succeeded": stats.Succeeded, "failed": stats.Failed, imageCacheOutcomeDeferred: stats.Deferred}
				if err != nil || got[tc.want] != 1 {
					t.Fatalf("drain: %v, %v; want it %s", got, err, tc.want)
				}
				// Artwork found beside the media is encoded and stored here.
				ctx, cancel := context.WithTimeout(t.Context(), ImageCacheJobTimeout)
				defer cancel()
				if got := processor.processOne(ctx, job).outcome; got != tc.want {
					t.Fatalf("copy outside a drain %s, want %s", got, tc.want)
				}
				if want := map[bool]int{true: 2}[tc.want == imageCacheOutcomeDeferred]; processor.outage.failures != want {
					t.Fatalf("%d signs of an outage, want %d", processor.outage.failures, want)
				}
			})
		})
	}
}

// While storage is down a drain tries one image at a time, and a manual refresh
// that keeps meeting failures ends, though storage takes some images.
func TestImageCacheProcessorGoesEasyOnFailingStorage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pages := [][]*models.MetadataImageCacheJob{{testSeriesPosterJob(1, "tmdb://poster/a.jpg")}, {testSeriesPosterJob(2, "tmdb://poster/b.jpg")}}
		cacher := &timedImageCacher{store: time.Hour}
		drain := newTimedProcessor(&loopingImageCacheJobs{claimedResults: pages}, cacher)
		for range imageCacheStorageDownAfter {
			drain.outage.failed()
		}
		time.Sleep(imageCacheStorageDownPause) //nolint:forbidigo // synctest fake clock: sleeping advances time; nothing waits on the real clock.
		if _, err := drain.DrainUntilIdle(t.Context(), "test-worker", 100, 1, 0, nil); err != nil || cacher.most.Load() != 1 {
			t.Errorf("drain tried %d images at once, %v; want one", cacher.most.Load(), err)
		}

		target := &targetImageCacheJobs{}
		for range 4 {
			target.targetClaims = append(target.targetClaims, pages[0])
		}
		refresh := newTimedProcessor(&deferringTargetImageCacheJobs{targetImageCacheJobs: target}, cacher)
		if err := refresh.CacheTargetArtwork(t.Context(), "series-1"); !errors.Is(err, ErrTargetArtworkPending) || target.targetCalls != 1 {
			t.Fatalf("manual refresh: %d claims, %v; want it to end after a job's time", target.targetCalls, err)
		}

		// Artwork found beside the media waits for the queue's one try as well.
		drain.outage.last = time.Now().Add(-imageCacheStorageDownPause)
		copies := &recordingLocalArtworkStore{}
		drain.copyDiscoveredLocalArtwork(copies, EnqueueImageCacheJobInput{})
		if len(copies.tokens) != 0 {
			t.Fatal("a discovered copy was tried beside the drain's")
		}
	})
}

// While a storage change waits for a restart, artwork stays queued untouched
// so the next start copies it at once. A job claimed before the change was
// saved meets it at the write and must not lose an attempt.
// Another server can also restart first and record the new location.
func TestImageCacheProcessorWaitsForStorageRestart(t *testing.T) {
	for _, held := range []error{blobstore.ErrLocationPending, blobstore.ErrLocationMoved} {
		t.Run(held.Error(), func(t *testing.T) { testProcessorWaitsForStorage(t, held) })
	}
}

func testProcessorWaitsForStorage(t *testing.T, held error) {
	newProcessor := func(cacher *fakeImageCacher) (*ImageCacheProcessor, *deferringImageCacheJobs) {
		jobs := &deferringImageCacheJobs{fakeImageCacheJobs: fakeImageCacheJobs{claimed: []*models.MetadataImageCacheJob{
			testSeriesPosterJob(41, "tmdb://poster/a.jpg"),
		}}}
		resolver := &fakeImageResolver{url: "https://image.tmdb.org/t/p/original/poster.jpg"}
		return NewImageCacheProcessorWithTargets(jobs, cacher, resolver, ImageCacheProcessorTargets{Items: &fakeItemArtworkUpdater{updated: true}}), jobs
	}

	cacher := &fakeImageCacher{}
	processor, _ := newProcessor(cacher)
	processor.SetStorageCheck(func(context.Context) error { return held })
	stats, err := processor.RunOnce(t.Context(), "test-worker", 10, 1)
	if err != nil || stats.Claimed != 0 || len(cacher.reqs) != 0 {
		t.Fatalf("RunOnce() claimed %d, cached %d, error %v; want the job left in the queue", stats.Claimed, len(cacher.reqs), err)
	}
	if work, err := processor.HasDrainWork(t.Context()); work || err != nil {
		t.Fatalf("HasDrainWork() = %v, %v; want no run while storage waits", work, err)
	}
	if err := processor.CopyLocalArtwork(t.Context(), nil); !errors.Is(err, blobstore.ErrLocationPending) {
		t.Fatalf("CopyLocalArtwork() error = %v, want the artwork left to the queue", err)
	}

	processor, jobs := newProcessor(&fakeImageCacher{err: fmt.Errorf("imagecache: upload poster: %w", held)})
	stats, err = processor.RunOnce(t.Context(), "test-worker", 10, 1)
	if err != nil || stats.Failed != 0 || len(jobs.deferredIDs) != 1 {
		t.Fatalf("RunOnce() failed %d, deferred %v, error %v; want the job deferred", stats.Failed, jobs.deferredIDs, err)
	}
}

// splitImageCacher downloads, encodes and stores apart (ImageVariantEncoder).
// Each store waits for proceed.
type splitImageCacher struct {
	fakeImageCacher
	encoded chan struct{}
	proceed chan struct{}
}

func (c *splitImageCacher) DownloadImage(context.Context, string) ([]byte, error) {
	return []byte("source"), nil
}

func (c *splitImageCacher) CacheImageBytes(context.Context, []byte, CacheImageRequest) (*CacheImageResult, error) {
	return nil, errors.New("CacheImageBytes called; want the split encode and store")
}

func (c *splitImageCacher) EncodeImageBytes(_ []byte, req CacheImageRequest) (*EncodedImage, error) {
	c.encoded <- struct{}{}
	return &EncodedImage{Request: req, Thumbhash: "hash"}, nil
}

func (c *splitImageCacher) StoreEncodedImage(_ context.Context, encoded *EncodedImage) (*CacheImageResult, error) {
	<-c.proceed
	return &CacheImageResult{OriginalPath: "tmdb/series/1396/poster/original.webp", Thumbhash: encoded.Thumbhash, UploadedVariants: 1}, nil
}

// lastImageLateCacher meets an outage with every image but the last of images,
// which fails by itself long after.
type lastImageLateCacher struct {
	images int32
	calls  atomic.Int32
}

func (c *lastImageLateCacher) CacheImage(context.Context, CacheImageRequest) (*CacheImageResult, error) {
	if c.calls.Add(1) < c.images {
		return nil, blobstore.ErrThrottled
	}
	time.Sleep(2 * imageCacheStorageDownPause) //nolint:forbidigo // synctest fake clock: sleeping advances time; nothing waits on the real clock.
	return nil, errors.New("imagecache: invalid image")
}

// stalledImageCacher never finishes a store before its deadline.
type stalledImageCacher struct{ splitImageCacher }

func (*stalledImageCacher) StoreEncodedImage(ctx context.Context, _ *EncodedImage) (*CacheImageResult, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

// syncImageCacheJobs is fakeImageCacheJobs safe for the store workers, which
// finish jobs at once.
type syncImageCacheJobs struct {
	fakeImageCacheJobs
	mu        sync.Mutex
	succeeded []int64
}

func (f *syncImageCacheJobs) MarkSucceeded(_ context.Context, id int64, _ string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.succeeded = append(f.succeeded, id)
	return nil
}

// syncItemArtworkUpdater updates every target, from any goroutine.
type syncItemArtworkUpdater struct{}

func (syncItemArtworkUpdater) UpdateArtworkIfSourceMatches(context.Context, string, string, string, string, string) (bool, error) {
	return true, nil
}

// cancelingStoreCacher's store cancels the run while it uploads.
type cancelingStoreCacher struct {
	splitImageCacher
	cancelRun context.CancelFunc
}

func (c *cancelingStoreCacher) StoreEncodedImage(ctx context.Context, _ *EncodedImage) (*CacheImageResult, error) {
	c.cancelRun()
	<-ctx.Done()
	return nil, ctx.Err()
}

// A run canceled while a job stores sends the job back to the queue rather
// than charging it a failed attempt.
func TestImageCacheProcessorRequeuesJobWhoseStoreTheRunCanceled(t *testing.T) {
	jobs := &syncImageCacheJobs{fakeImageCacheJobs: fakeImageCacheJobs{claimed: []*models.MetadataImageCacheJob{
		testSeriesPosterJob(7, "tmdb://poster/a.jpg"),
	}}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cacher := &cancelingStoreCacher{cancelRun: cancel}
	p := NewImageCacheProcessorWithTargets(jobs, cacher, &fakeImageResolver{url: "https://image.tmdb.org/t/p/original/poster.jpg"}, ImageCacheProcessorTargets{Items: syncItemArtworkUpdater{}})
	tally := &imageCachePageTally{}
	page := &imageCachePageJobs{tally: tally}
	page.pending.Add(1)
	p.storeEncoded(ctx, cacher, imageCacheStoreItem{
		page:     page,
		job:      jobs.claimed[0],
		deadline: time.Now().Add(time.Minute),
		encoded:  &EncodedImage{},
	})
	if tally.stats.Failed != 0 || !slices.Equal(tally.unstarted, []int64{7}) {
		t.Fatalf("stats=%+v unstarted=%v, want job 7 requeued and none failed", tally.stats, tally.unstarted)
	}
	if jobs.failedID != 0 {
		t.Fatalf("failedID = %d, want no failed attempt", jobs.failedID)
	}
}

func newTestImageCacheProcessor(
	jobs ImageCacheJobClaimer,
	cacher ImageCacher,
	resolver interface {
		ResolveImageURL(ctx context.Context, path string, variant string) string
	},
	seasons SeasonArtworkUpdater,
	episodes EpisodeStillUpdater,
) *ImageCacheProcessor {
	return NewImageCacheProcessorWithTargets(jobs, cacher, resolver, ImageCacheProcessorTargets{
		Seasons:  seasons,
		Episodes: episodes,
	})
}
