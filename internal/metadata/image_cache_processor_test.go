package metadata

import (
	"context"
	"errors"
	"fmt"

	"slices"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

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

type serializingImageCacheJobs struct {
	fakeImageCacheJobs
	mu            sync.Mutex
	claimCalls    int
	firstEntered  chan struct{}
	secondEntered chan struct{}
	releaseFirst  chan struct{}
}

func (f *serializingImageCacheJobs) ClaimDue(context.Context, string, int) ([]*models.MetadataImageCacheJob, error) {
	f.mu.Lock()
	f.claimCalls++
	call := f.claimCalls
	f.mu.Unlock()
	switch call {
	case 1:
		close(f.firstEntered)
		<-f.releaseFirst
	case 2:
		close(f.secondEntered)
	}
	return nil, nil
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

func TestImageCacheProcessorRetriesTargetAfterConcurrentWorkerFinishes(t *testing.T) {
	job := testSeriesPosterJob(25, "tmdb://poster/series.jpg")
	jobs := &targetImageCacheJobs{
		targetClaims:   [][]*models.MetadataImageCacheJob{nil, {job}, nil},
		runningResults: []bool{true, false},
	}
	processor := NewImageCacheProcessorWithTargets(
		jobs,
		&fakeImageCacher{result: &CacheImageResult{BasePath: "tmdb/series/1396/poster", Ext: ".webp"}},
		&fakeImageResolver{url: "https://image.tmdb.org/t/p/original/poster.jpg"},
		ImageCacheProcessorTargets{Items: &fakeItemArtworkUpdater{updated: true}},
	)

	if err := processor.CacheTargetArtwork(context.Background(), "series-1"); err != nil {
		t.Fatalf("CacheTargetArtwork() error = %v", err)
	}
	if jobs.retryCalls != 1 {
		t.Fatalf("target retry calls = %d, want 1", jobs.retryCalls)
	}
	if jobs.succeededID != 25 {
		t.Fatalf("succeededID = %d, want 25", jobs.succeededID)
	}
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

func TestImageCacheProcessorMarksSkippedWhenSourceNoLongerMatches(t *testing.T) {
	jobs := &fakeImageCacheJobs{claimed: []*models.MetadataImageCacheJob{testEpisodeStillJob(2, 1, "tvdb://banners/episode.jpg", true)}}
	cacher := &fakeImageCacher{result: &CacheImageResult{BasePath: "tvdb/series/1/seasons/1/episodes/1/still", Ext: ".webp"}}
	resolver := &fakeImageResolver{url: "https://artworks.thetvdb.com/banners/episode.jpg"}
	episodes := &fakeEpisodeStillUpdater{updated: false}

	processor := newTestImageCacheProcessor(jobs, cacher, resolver, nil, episodes)
	stats, err := processor.RunOnce(context.Background(), "test-worker", 10, 1)
	if err != nil {
		t.Fatalf("RunOnce() error = %v", err)
	}
	if stats.Skipped != 1 {
		t.Fatalf("Skipped = %d, want 1", stats.Skipped)
	}
	if jobs.succeededID != 2 {
		t.Fatalf("succeededID = %d, want 2", jobs.succeededID)
	}
}

func TestImageCacheProcessorRunUntilIdleDrainsNewWorkAddedDuringRun(t *testing.T) {
	job1 := testEpisodeStillJob(10, 1, "tvdb://banners/episode-1.jpg", true)
	job2 := testEpisodeStillJob(11, 2, "tvdb://banners/episode-2.jpg", true)
	// Discovery now runs only when the queue drains, not on every batch: drain
	// job1, find the queue empty and sweep (enqueues 1 more), drain job2, finish
	// the sweep, then confirm from the beginning that the catalog is idle.
	jobs := &loopingImageCacheJobs{
		enqueueResults: []int{1, 0, 0},
		backlog:        ImageCacheBacklog{Known: true, Queued: 2, Running: 1},
		claimedResults: [][]*models.MetadataImageCacheJob{
			{job1},
			{}, {}, // An empty claim ahead, then a fresh check before discovery.
			{job2},
			{}, {},
		},
	}
	cacher := &fakeImageCacher{result: &CacheImageResult{
		BasePath: "tvdb/series/1/seasons/1/episodes/1/still",
		Ext:      ".webp",
	}}
	resolver := &fakeImageResolver{url: "https://artworks.thetvdb.com/banners/episode.jpg"}
	episodes := &fakeEpisodeStillUpdater{updated: true}

	processor := newTestImageCacheProcessor(jobs, cacher, resolver, nil, episodes)
	var progressUpdates []ImageCacheRunStats
	stats, err := processor.RunUntilIdle(
		context.Background(),
		"test-worker",
		1000,
		2,
		0,
		func(update ImageCacheRunStats) {
			progressUpdates = append(progressUpdates, update)
		},
	)
	if err != nil {
		t.Fatalf("RunUntilIdle() error = %v", err)
	}
	if stats.Batches != jobs.claimCalls {
		t.Fatalf("Batches = %d for %d claims", stats.Batches, jobs.claimCalls)
	}
	if stats.RuntimeLimited {
		t.Fatal("manual backfill without a deadline reported RuntimeLimited")
	}
	if stats.EnqueuedExisting != 1 || stats.Claimed != 2 || stats.Succeeded != 2 {
		t.Fatalf("stats = %+v, want enqueued=1 claimed=2 succeeded=2", stats)
	}
	if jobs.enqueueCalls != 3 {
		t.Fatalf("discovery calls = %d, want 3", jobs.enqueueCalls)
	}
	for _, limit := range jobs.enqueueLimits {
		if limit != imageCacheDiscoveryBatchSize {
			t.Fatalf("discovery limit = %d, want %d", limit, imageCacheDiscoveryBatchSize)
		}
	}
	if len(jobs.succeededIDs) != 2 || jobs.succeededIDs[0] != 10 || jobs.succeededIDs[1] != 11 {
		t.Fatalf("succeededIDs = %#v, want [10 11]", jobs.succeededIDs)
	}
	if len(progressUpdates) == 0 {
		t.Fatal("RunUntilIdle() did not report progress")
	}
	if got := progressUpdates[0].Backlog; got != jobs.backlog {
		t.Fatalf("initial backlog = %+v, want %+v", got, jobs.backlog)
	}
	if progressUpdates[0].Processed() != 0 {
		t.Fatalf("initial processed = %d, want 0", progressUpdates[0].Processed())
	}
	if jobs.backlogCalls != 1 {
		t.Fatalf("GetBacklog calls = %d, want exactly 1 per run", jobs.backlogCalls)
	}
	if got := progressUpdates[len(progressUpdates)-1]; got != stats {
		t.Fatalf("last progress update = %+v, want final stats %+v", got, stats)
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

func TestImageCacheProcessorDiscoveryWrapsForConcurrentUpdates(t *testing.T) {
	job := testEpisodeStillJob(42, 2, "tvdb://banners/episode-2.jpg", false)
	jobs := &loopingImageCacheJobs{
		enqueuePages: []imageCacheDiscoveryPage{
			// A candidate races with enqueue while the first sweep is in progress.
			{Scanned: 1000, Discovered: 1, Next: imageCacheDiscoveryCursor{Surface: 8, Key: "episode-z"}},
			{Next: imageCacheDiscoveryCursor{Surface: imageCacheDiscoverySurfaceCount}, Complete: true},
			// The wrap sees the concurrent update behind the old cursor.
			{Enqueued: 1, Scanned: 1, Discovered: 1, Next: imageCacheDiscoveryCursor{Surface: 1}},
			{Next: imageCacheDiscoveryCursor{Surface: imageCacheDiscoverySurfaceCount}, Complete: true},
			// A second wrap confirms there are no more candidates.
			{Next: imageCacheDiscoveryCursor{Surface: imageCacheDiscoverySurfaceCount}, Complete: true},
		},
		claimedResults: [][]*models.MetadataImageCacheJob{{}, {job}, {}},
	}
	processor := newTestImageCacheProcessor(
		jobs,
		&fakeImageCacher{result: &CacheImageResult{BasePath: "tvdb/series/1/seasons/1/episodes/2/still", Ext: ".webp"}},
		&fakeImageResolver{url: "https://artworks.thetvdb.com/episode-2.jpg"},
		nil,
		&fakeEpisodeStillUpdater{updated: true},
	)

	stats, err := processor.RunUntilIdle(context.Background(), "test-worker", 1000, 2, 0, nil)
	if err != nil {
		t.Fatalf("RunUntilIdle() error = %v", err)
	}
	if stats.EnqueuedExisting != 1 || stats.Succeeded != 1 {
		t.Fatalf("stats = %+v, want one wrapped discovery processed", stats)
	}
	wantCursors := []imageCacheDiscoveryCursor{
		{},
		{Surface: 8, Key: "episode-z"},
		{},
		{Surface: 1},
		{},
	}
	if len(jobs.enqueueCursors) != len(wantCursors) {
		t.Fatalf("discovery cursors = %+v, want %+v", jobs.enqueueCursors, wantCursors)
	}
	for i := range wantCursors {
		if jobs.enqueueCursors[i] != wantCursors[i] {
			t.Fatalf("discovery cursor %d = %+v, want %+v", i+1, jobs.enqueueCursors[i], wantCursors[i])
		}
	}
}

func TestImageCacheProcessorDiscoveryRetryStartsFromDurableState(t *testing.T) {
	discoveryErr := errors.New("temporary discovery failure")
	jobs := &loopingImageCacheJobs{
		enqueuePages:  []imageCacheDiscoveryPage{{}, {Complete: true}},
		enqueueErrors: []error{discoveryErr, nil},
		claimedResults: [][]*models.MetadataImageCacheJob{
			{},
			{},
		},
	}
	processor := newTestImageCacheProcessor(jobs, &fakeImageCacher{}, &fakeImageResolver{}, nil, nil)

	if _, err := processor.RunUntilIdle(context.Background(), "test-worker", 1000, 2, 0, nil); !errors.Is(err, discoveryErr) {
		t.Fatalf("first RunUntilIdle() error = %v, want %v", err, discoveryErr)
	}
	if _, err := processor.RunUntilIdle(context.Background(), "test-worker", 1000, 2, 0, nil); err != nil {
		t.Fatalf("retry RunUntilIdle() error = %v", err)
	}
	if len(jobs.enqueueCursors) != 2 || jobs.enqueueCursors[0] != (imageCacheDiscoveryCursor{}) || jobs.enqueueCursors[1] != (imageCacheDiscoveryCursor{}) {
		t.Fatalf("retry cursors = %+v, want both runs to resume from durable queue/catalog state", jobs.enqueueCursors)
	}
}

func TestImageCacheProcessorManualBackfillFailsClosedWhenDisabled(t *testing.T) {
	jobs := &loopingImageCacheJobs{}
	processor := newTestImageCacheProcessor(jobs, &fakeImageCacher{}, &fakeImageResolver{}, nil, nil)
	processor.SetEnabled(false)
	_, err := processor.RunUntilIdle(context.Background(), "test-worker", 2, 2, 0, nil)
	if !errors.Is(err, ErrImageCachingDisabled) {
		t.Fatalf("RunUntilIdle() error = %v, want ErrImageCachingDisabled", err)
	}
	if jobs.claimCalls != 0 || jobs.enqueueCalls != 0 {
		t.Fatalf("disabled backfill calls claim=%d discovery=%d, want 0/0", jobs.claimCalls, jobs.enqueueCalls)
	}
}

func TestImageCacheProcessorManualBackfillStopsDiscoveryWhenDisabledMidRun(t *testing.T) {
	job := testEpisodeStillJob(91, 1, "tvdb://banners/episode-1.jpg", false)
	jobs := &loopingImageCacheJobs{claimedResults: [][]*models.MetadataImageCacheJob{{job}}}
	cacher := &fakeImageCacher{result: &CacheImageResult{BasePath: "tvdb/series/1/seasons/1/episodes/1/still", Ext: ".webp"}}
	processor := newTestImageCacheProcessor(jobs, cacher, &fakeImageResolver{url: "https://artworks.thetvdb.com/episode.jpg"}, nil, &fakeEpisodeStillUpdater{updated: true})
	cacher.after = func() { processor.SetEnabled(false) }
	_, err := processor.RunUntilIdle(context.Background(), "test-worker", 2, 2, 0, nil)
	if !errors.Is(err, ErrImageCachingDisabled) {
		t.Fatalf("RunUntilIdle() error = %v, want ErrImageCachingDisabled", err)
	}
	if jobs.enqueueCalls != 0 {
		t.Fatalf("discovery calls after disabling cache = %d, want 0", jobs.enqueueCalls)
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

func TestImageCacheProcessorSerializesDrainAndBackfill(t *testing.T) {
	jobs := &serializingImageCacheJobs{
		firstEntered:  make(chan struct{}),
		secondEntered: make(chan struct{}),
		releaseFirst:  make(chan struct{}),
	}
	processor := newTestImageCacheProcessor(jobs, &fakeImageCacher{}, &fakeImageResolver{}, nil, nil)
	firstDone := make(chan error, 1)
	go func() {
		_, err := processor.DrainUntilIdle(context.Background(), "drain-worker", 1000, 2, time.Minute, nil)
		firstDone <- err
	}()
	<-jobs.firstEntered

	secondDone := make(chan error, 1)
	go func() {
		_, err := processor.RunUntilIdle(context.Background(), "backfill-worker", 1000, 2, 0, nil)
		secondDone <- err
	}()

	enteredBeforeRelease := false
	select {
	case <-jobs.secondEntered:
		enteredBeforeRelease = true
	case <-time.After(50 * time.Millisecond):
	}
	close(jobs.releaseFirst)
	if err := <-firstDone; err != nil {
		t.Fatalf("DrainUntilIdle() error = %v", err)
	}
	if err := <-secondDone; err != nil {
		t.Fatalf("RunUntilIdle() error = %v", err)
	}
	if enteredBeforeRelease {
		t.Fatal("manual backfill entered the queue while scheduled drain still held the processor run lock")
	}
}

func TestImageCacheProcessorCancelsWhileWaitingForRunGate(t *testing.T) {
	jobs := &serializingImageCacheJobs{
		firstEntered:  make(chan struct{}),
		secondEntered: make(chan struct{}),
		releaseFirst:  make(chan struct{}),
	}
	processor := newTestImageCacheProcessor(jobs, &fakeImageCacher{}, &fakeImageResolver{}, nil, nil)
	firstDone := make(chan error, 1)
	go func() {
		_, err := processor.DrainUntilIdle(context.Background(), "drain-worker", 2, 2, time.Minute, nil)
		firstDone <- err
	}()
	<-jobs.firstEntered

	ctx, cancel := context.WithCancel(context.Background())
	secondDone := make(chan error, 1)
	go func() {
		_, err := processor.RunUntilIdle(ctx, "backfill-worker", 2, 2, 0, nil)
		secondDone <- err
	}()
	cancel()
	if err := <-secondDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("RunUntilIdle() waiting error = %v, want context.Canceled", err)
	}
	close(jobs.releaseFirst)
	if err := <-firstDone; err != nil {
		t.Fatalf("DrainUntilIdle() error = %v", err)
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

// An encoder hands an encoded image to a store worker and frees its artwork
// budget slot, so the next encode does not wait on the uploads and database
// writes of the one before. The page still returns only once every store has
// finished its job.
func TestImageCacheProcessorEncodesWhileEarlierJobsStore(t *testing.T) {
	jobs := &syncImageCacheJobs{fakeImageCacheJobs: fakeImageCacheJobs{claimed: []*models.MetadataImageCacheJob{
		testSeriesPosterJob(1, "tmdb://poster/a.jpg"),
		testSeriesPosterJob(2, "tmdb://poster/b.jpg"),
		testSeriesPosterJob(3, "tmdb://poster/c.jpg"),
	}}}
	cacher := &splitImageCacher{encoded: make(chan struct{}), proceed: make(chan struct{})}
	resolver := &fakeImageResolver{url: "https://image.tmdb.org/t/p/original/poster.jpg"}
	p := NewImageCacheProcessorWithTargets(jobs, cacher, resolver, ImageCacheProcessorTargets{Items: syncItemArtworkUpdater{}})
	p.SetWorkerBudget(1)

	type result struct {
		stats ImageCacheRunStats
		err   error
	}
	done := make(chan result, 1)
	go func() {
		stats, err := p.RunOnce(context.Background(), "w1", 10, 1)
		done <- result{stats, err}
	}()
	// One encoder and one budget slot encode all three while none is stored.
	for range 3 {
		<-cacher.encoded
	}
	acquireCtx, cancelAcquire := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelAcquire()
	release, err := p.workBudget.acquire(acquireCtx)
	if err != nil {
		t.Fatalf("budget while the jobs store: %v, want the encodes to have freed it", err)
	}
	release()
	select {
	case r := <-done:
		t.Fatalf("RunOnce returned %+v before its jobs were stored", r.stats)
	default:
	}
	close(cacher.proceed)
	r := <-done
	if r.err != nil {
		t.Fatalf("RunOnce: %v", r.err)
	}
	if r.stats.Succeeded != 3 || r.stats.UploadedVariants != 3 {
		t.Fatalf("stats = %+v, want three stored jobs", r.stats)
	}
	jobs.mu.Lock()
	defer jobs.mu.Unlock()
	if slices.Sort(jobs.succeeded); !slices.Equal(jobs.succeeded, []int64{1, 2, 3}) {
		t.Fatalf("succeeded = %v, want every job finished", jobs.succeeded)
	}
}

func TestImageCacheProcessorFailsExpiredJobInsteadOfRequeuing(t *testing.T) {
	jobs := &syncImageCacheJobs{fakeImageCacheJobs: fakeImageCacheJobs{claimed: []*models.MetadataImageCacheJob{
		testSeriesPosterJob(7, "tmdb://poster/slow.jpg"),
	}}}
	cacher := &splitImageCacher{encoded: make(chan struct{}), proceed: make(chan struct{})}
	close(cacher.proceed)
	p := NewImageCacheProcessorWithTargets(jobs, cacher, &fakeImageResolver{url: "https://image.tmdb.org/t/p/original/poster.jpg"}, ImageCacheProcessorTargets{Items: syncItemArtworkUpdater{}})
	tally := &imageCachePageTally{}
	page := &imageCachePageJobs{tally: tally}
	page.pending.Add(1)
	p.storeEncoded(context.Background(), cacher, imageCacheStoreItem{
		page:     page,
		job:      jobs.claimed[0],
		deadline: time.Now().Add(-time.Second),
		encoded:  &EncodedImage{},
	})
	if tally.stats.Failed != 1 || len(tally.unstarted) != 0 {
		t.Fatalf("expired job after encode: stats=%+v unstarted=%d, want 1 failed and 0 requeued", tally.stats, len(tally.unstarted))
	}
	jobs.mu.Lock()
	defer jobs.mu.Unlock()
	if jobs.failedID != 7 || len(jobs.requeuedIDs) != 0 {
		t.Fatalf("failedID=%d requeued=%v, want failedID=7 and no requeue", jobs.failedID, jobs.requeuedIDs)
	}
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

// requeueRaceJobs scripts a drain: the first page holds more jobs than the
// run can start before their lease cutoff, and the page claimed ahead of it
// finds nothing while those jobs are still running. Every method may be
// called from the pipeline's goroutines.
type requeueRaceJobs struct {
	fakeImageCacheJobs
	mu        sync.Mutex
	pages     [][]*models.MetadataImageCacheJob
	claims    int
	requeued  []*models.MetadataImageCacheJob
	succeeded []int64
	// claimedAhead is closed by the second claim.
	claimedAhead chan struct{}
}

func (f *requeueRaceJobs) ClaimDue(context.Context, string, int) ([]*models.MetadataImageCacheJob, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.claims++
	switch {
	case f.claims == 2:
		close(f.claimedAhead)
		return nil, nil
	case f.claims == 3:
		// The jobs the first page sent back are due again.
		jobs := f.requeued
		f.requeued = nil
		return jobs, nil
	case f.claims <= len(f.pages):
		return f.pages[f.claims-1], nil
	}
	return nil, nil
}

func (f *requeueRaceJobs) RequeueClaimed(_ context.Context, ids []int64, _ string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, job := range f.pages[0] {
		if slices.Contains(ids, job.ID) {
			f.requeued = append(f.requeued, job)
		}
	}
	return nil
}

func (f *requeueRaceJobs) MarkSucceeded(_ context.Context, id int64, _ string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.succeeded = append(f.succeeded, id)
	return nil
}

func (f *requeueRaceJobs) MarkFailed(context.Context, int64, int, string, string) error {
	return nil
}

// heldDownloadCacher's downloads wait for release, ignoring their deadline.
type heldDownloadCacher struct {
	fakeImageCacher
	release chan struct{}
}

func (c *heldDownloadCacher) DownloadImage(context.Context, string) ([]byte, error) {
	<-c.release
	return []byte("source"), nil
}

func (c *heldDownloadCacher) CacheImageBytes(context.Context, []byte, CacheImageRequest) (*CacheImageResult, error) {
	return &CacheImageResult{OriginalPath: "tmdb/series/1396/poster/original.webp"}, nil
}

// A page claimed ahead can find the queue empty only because the page
// before it still holds jobs it then sends back unstarted. The drain claims
// again instead of stopping with those jobs due.
func TestImageCacheProcessorDrainClaimsAgainAfterPageRequeues(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// One encoder fetches eight sources at once; the ninth job cannot
		// start before its lease cutoff while the eight downloads hang.
		var first []*models.MetadataImageCacheJob
		for id := range int64(9) {
			first = append(first, testSeriesPosterJob(id+1, fmt.Sprintf("https://example.test/%d.jpg", id+1)))
		}
		jobs := &requeueRaceJobs{pages: [][]*models.MetadataImageCacheJob{first}, claimedAhead: make(chan struct{})}
		cacher := &heldDownloadCacher{release: jobs.claimedAhead}
		p := NewImageCacheProcessorWithTargets(jobs, cacher, &fakeImageResolver{}, ImageCacheProcessorTargets{Items: syncItemArtworkUpdater{}})

		stats, err := p.DrainUntilIdle(context.Background(), "w1", 100, 1, 0, nil)
		if err != nil {
			t.Fatalf("DrainUntilIdle: %v", err)
		}
		jobs.mu.Lock()
		defer jobs.mu.Unlock()
		if !slices.Contains(jobs.succeeded, 9) || len(jobs.requeued) != 0 {
			t.Fatalf("succeeded=%v still queued=%d claims=%d stats=%+v, want the requeued job 9 claimed again and cached", jobs.succeeded, len(jobs.requeued), jobs.claims, stats)
		}
	})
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
