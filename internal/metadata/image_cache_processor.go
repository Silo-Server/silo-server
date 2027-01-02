package metadata

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/google/uuid"

	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/fspath"
	"github.com/Silo-Server/silo-server/internal/imageutil"
	"github.com/Silo-Server/silo-server/internal/procgroup"
	"github.com/Silo-Server/silo-server/internal/procmem"

	"github.com/Silo-Server/silo-server/internal/blobstore"
	"github.com/Silo-Server/silo-server/internal/models"
)

const (
	immediateImageCacheClaimLimit  = 16
	immediateImageCacheConcurrency = 3
	// Discovery is a read/enqueue page, not a processing lease. Keep it large
	// even though processing now claims only jobs that can start immediately.
	imageCacheDiscoveryBatchSize = 1000
	// Waiting for a background worker to release a job polls with backoff and
	// gives up after immediateImageCacheIdleTimeout without progress. The
	// worker's own lease runs for ImageCacheLeaseDuration, and its pod can die
	// while holding it, so an interactive refresh must not wait that long.
	immediateImageCacheMinPoll     = 100 * time.Millisecond
	immediateImageCacheMaxPoll     = 2 * time.Second
	immediateImageCacheIdleTimeout = 30 * time.Second

	// ImageCacheJobTimeout bounds one job end to end: source check, download
	// (which also has its own 30-second cap in imagecache), variant encode, and
	// uploads. Only the download had a deadline before; a hung upload or encode
	// could hold a job past its claim lease, letting another worker reclaim and
	// duplicate it. Two minutes is generous for the slowest realistic job, and
	// worker/claim-page sizing (internal/taskmanager/tasks) relies on it to
	// prove a claimed page always drains inside ImageCacheLeaseDuration. A job
	// that hits it is marked failed and retried on the normal backoff. Storing
	// may take it a little further (imageCacheStoreReserve).
	ImageCacheJobTimeout = 2 * time.Minute
)

// ErrTargetArtworkPending reports that some of a refreshed target's artwork was
// still held by a background worker when the interactive wait gave up. The
// metadata refresh itself is complete and the artwork finishes on the normal
// queue, so callers should surface this as a warning, not a failure.
var ErrTargetArtworkPending = errors.New("artwork caching is still running in the background")

// ErrImageCachingDisabled prevents an explicit manual backfill from being
// recorded as successfully complete when metadata image caching is disabled.
var ErrImageCachingDisabled = errors.New("metadata image caching is disabled")

type ImageCacheJobClaimer interface {
	ClaimDue(ctx context.Context, workerID string, limit int) ([]*models.MetadataImageCacheJob, error)
	MarkSucceeded(ctx context.Context, id int64, lockedBy string) error
	MarkFailed(ctx context.Context, id int64, attemptCount int, lockedBy string, errText string) error
	RequeueClaimed(ctx context.Context, ids []int64, workerID string) error
	CurrentTargetSourcePath(ctx context.Context, job *models.MetadataImageCacheJob) (string, error)
	EnqueueExistingProviderArtwork(ctx context.Context, cursor imageCacheDiscoveryCursor, limit int) (imageCacheDiscoveryPage, error)
	DeleteSucceededBefore(ctx context.Context, before time.Time, limit int) (int, error)
}

// imageCacheJobDiscarder is optional so processor fakes need not implement it.
// A store without it records a superseded job as succeeded.
type imageCacheJobDiscarder interface {
	DiscardClaimed(ctx context.Context, id int64, lockedBy string) error
}

// imageCacheDiscoveryCursor is deliberately scoped to one explicit backfill
// run. Queue rows and cached target paths are the durable resume markers; a
// persisted catalog cursor would add state that can drift away from them.
type imageCacheDiscoveryCursor struct {
	Surface    int
	Key        string
	Subkey     string
	NumericKey int64
}

type imageCacheDiscoveryPage struct {
	Enqueued   int
	Scanned    int
	Discovered int
	Next       imageCacheDiscoveryCursor
	Complete   bool
}

// imageCacheLadderBackfiller is optional so lightweight stores that only serve
// the normal queue do not have to implement the one-shot ladder sweep. A store
// that does not implement it simply has no ladder backfill.
type imageCacheLadderBackfiller interface {
	EnqueueLadderBackfill(ctx context.Context, limit int) (int, error)
	// HasLadderBackfillRemaining is the completion signal and is deliberately
	// independent of the enqueue: it asks whether any artwork still lacks the
	// new rung, not whether anything is enqueueable right now.
	HasLadderBackfillRemaining(ctx context.Context) (bool, error)
}

// imageCacheWorkChecker is optional: a store without it always counts as
// having work.
type imageCacheWorkChecker interface {
	HasDrainWork(ctx context.Context, succeededBefore time.Time) (bool, error)
}

// localArtworkReplayer is optional so lightweight stores and processor fakes
// have no replay. ReplayRefusedLocalArtwork reports done once the replay has
// run, here or on another node.
type localArtworkReplayer interface {
	ReplayRefusedLocalArtwork(ctx context.Context) (done bool, err error)
}

type targetImageCacheJobStore interface {
	retryTargetNow(ctx context.Context, targetContentID string) error
	claimDueForTarget(ctx context.Context, workerID, targetContentID string, limit int) ([]*models.MetadataImageCacheJob, error)
	targetHasRunningJobs(ctx context.Context, targetContentID string) (bool, error)
	targetHasDeferredLocalJobs(ctx context.Context, targetContentID string) (bool, error)
}

// imageCacheBacklogReader is optional so lightweight processor fakes and
// alternate stores do not need a database-backed count implementation.
type imageCacheBacklogReader interface {
	GetBacklog(ctx context.Context) (ImageCacheBacklog, error)
}

// LibraryRootResolver reports the media folder root paths a piece of content
// belongs to (media_folders.Paths via media_item_libraries). The processor
// confines local file:// sources to these roots before reading them.
type LibraryRootResolver interface {
	LibraryRootsForContent(ctx context.Context, contentID string) ([]string, error)
}

type SeasonArtworkUpdater interface {
	UpdateArtworkIfSourceMatches(ctx context.Context, contentID, imageType, sourcePath, cachedPath, thumbhash string) (bool, error)
}

type EpisodeStillUpdater interface {
	UpdateStillIfSourceMatches(ctx context.Context, contentID, sourcePath, cachedPath, thumbhash string) (bool, error)
}

type ItemArtworkUpdater interface {
	UpdateArtworkIfSourceMatches(ctx context.Context, contentID, imageType, sourcePath, cachedPath, thumbhash string) (bool, error)
}

type ItemLocalizationArtworkUpdater interface {
	UpdateArtworkIfSourceMatches(ctx context.Context, contentID, language, imageType, sourcePath, cachedPath, thumbhash string) (bool, error)
}

type SeasonLocalizationArtworkUpdater interface {
	UpdateArtworkIfSourceMatches(ctx context.Context, contentID, language, sourcePath, cachedPath, thumbhash string) (bool, error)
}

type PersonPhotoUpdater interface {
	UpdatePhotoIfSourceMatches(ctx context.Context, personID int64, sourcePath, cachedPath, thumbhash string) (bool, error)
}

type ItemBackdropArtworkUpdater interface {
	UpdateArtworkIfSourceMatches(ctx context.Context, id int64, sourcePath, cachedPath, thumbhash string) (bool, error)
}

type ImageCacheProcessorTargets struct {
	Items               ItemArtworkUpdater
	ItemBackdrops       ItemBackdropArtworkUpdater
	Seasons             SeasonArtworkUpdater
	Episodes            EpisodeStillUpdater
	ItemLocalizations   ItemLocalizationArtworkUpdater
	SeasonLocalizations SeasonLocalizationArtworkUpdater
	People              PersonPhotoUpdater
}

type ImageCacheProcessor struct {
	jobs     ImageCacheJobClaimer
	cacher   ImageCacher
	resolver interface {
		ResolveImageURL(ctx context.Context, path string, variant string) string
	}
	targets ImageCacheProcessorTargets
	logger  *slog.Logger

	// Local file:// artwork support. libraryRoots confines reads to the
	// owning library's roots. localCopies copies art this process
	// discovered (CopyLocalArtwork).
	libraryRoots LibraryRootResolver
	localCopies  localArtworkCopies
	// workBudget bounds artwork jobs across drains, manual refreshes and
	// discovery copies (SetWorkerBudget).
	workBudget imageWorkBudget

	// enabled mirrors metadata.cache_images. While it is off nothing is
	// cached, remote or local: clients load artwork straight from the
	// providers.
	enabled atomic.Bool

	// storageFullAt is when a write last found the artwork store full, so
	// the background jobs after it wait without downloading anything
	// (deferForFullStorage). A time.Time keeps the monotonic reading, so a
	// wall-clock step does not stretch the pause.
	storageFullAt atomic.Pointer[time.Time]

	// outage pauses background work while the artwork store does not answer.
	outage storageOutage

	// storageCheck is SetStorageCheck's; nil never holds a job.
	storageCheck func(context.Context) error

	// idleWaitTimeout bounds how long CacheTargetArtwork waits on jobs held by
	// a background worker. Zero means immediateImageCacheIdleTimeout.
	idleWaitTimeout time.Duration

	// localReplayDone remembers that the one-time requeue of refused local
	// artwork has run, so a drain stops asking the database.
	localReplayDone atomic.Bool

	// runGate serializes the scheduled queue drain and explicit full backfill.
	// They are separate TaskManager tasks, so TaskManager's per-key guard cannot
	// prevent them from racing each other through the shared durable queue. A
	// channel gate keeps waiting cancellable, unlike a sync.Mutex.
	runGate chan struct{}
}

// SetLibraryRootResolver wires the folder repository used to confine local
// file:// sources to their owning library's roots. Without it, local jobs
// fail (and retry on the normal backoff) rather than reading arbitrary paths.
func (p *ImageCacheProcessor) SetLibraryRootResolver(resolver LibraryRootResolver) {
	if p == nil {
		return
	}
	p.libraryRoots = resolver
}

// SetStorageCheck wires the check that artwork may be stored now
// (blobstore.CheckWritable). While a storage change waits for a restart, jobs
// stay queued as they are, so the next start copies them at once.
func (p *ImageCacheProcessor) SetStorageCheck(check func(context.Context) error) {
	if p == nil {
		return
	}
	p.storageCheck = check
}

// storageHeld reports whether artwork waits for this process to restart onto
// another storage location. Any other failed check is left to the write itself.
func (p *ImageCacheProcessor) storageHeld(ctx context.Context) bool {
	return p.storageCheck != nil && blobstore.NeedsRestart(p.storageCheck(ctx))
}

// SetEnabled toggles artwork caching. When disabled the processor begins no
// new discovery, claims, downloads, or local copies; a job already in flight
// may finish, and the stored-artwork release sweep undoes what it publishes.
// This honors metadata.cache_images so merely configuring object storage does
// not download the whole catalog.
func (p *ImageCacheProcessor) SetEnabled(enabled bool) {
	if p == nil {
		return
	}
	p.enabled.Store(enabled)
}

func NewImageCacheProcessorWithTargets(
	jobs ImageCacheJobClaimer,
	cacher ImageCacher,
	resolver interface {
		ResolveImageURL(ctx context.Context, path string, variant string) string
	},
	targets ImageCacheProcessorTargets,
) *ImageCacheProcessor {
	p := &ImageCacheProcessor{
		jobs:            jobs,
		cacher:          cacher,
		resolver:        resolver,
		targets:         targets,
		logger:          slog.Default(),
		idleWaitTimeout: immediateImageCacheIdleTimeout,
		runGate:         make(chan struct{}, 1),
	}
	p.runGate <- struct{}{}
	// Default to enabled; callers gate on metadata.cache_images via SetEnabled.
	p.enabled.Store(true)
	return p
}

type ImageCacheRunStats struct {
	Batches          int
	EnqueuedExisting int
	Claimed          int
	Succeeded        int
	Failed           int
	Skipped          int
	// Deferred counts jobs, also counted in Skipped, that were released
	// without an attempt: for a server that can see the job's library root,
	// or until the artwork store has room.
	Deferred         int
	DeletedSucceeded int
	UploadedVariants int
	ExistingVariants int
	RuntimeLimited   bool
	// LadderBlocked is set by RunLadderBackfill when artwork still lacks the
	// new size but the run could queue none of it.
	LadderBlocked bool

	// Backlog is the outstanding queue sampled once, when this run started, and
	// never moves during the run. It forms this execution's progress denominator
	// together with EnqueuedExisting, so retention deleting old rows underneath
	// the run cannot move reported progress.
	Backlog ImageCacheBacklog
}

// Processed reports how many jobs this run has finished with, in any terminal
// way.
func (s ImageCacheRunStats) Processed() int {
	return s.Succeeded + s.Failed + s.Skipped
}

// ImageCacheRunProgressReporter receives cumulative stats for the current
// execution after each queue or discovery batch.
type ImageCacheRunProgressReporter func(ImageCacheRunStats)

func (s *ImageCacheRunStats) add(other ImageCacheRunStats) {
	s.EnqueuedExisting += other.EnqueuedExisting
	s.Claimed += other.Claimed
	s.Succeeded += other.Succeeded
	s.Failed += other.Failed
	s.Skipped += other.Skipped
	s.Deferred += other.Deferred
	s.DeletedSucceeded += other.DeletedSucceeded
	s.UploadedVariants += other.UploadedVariants
	s.ExistingVariants += other.ExistingVariants
}

// RunOnce claims and processes one batch of already-queued jobs. It does not
// run catalog discovery; callers choose between queue-only draining and an
// explicit full-catalog backfill.
func (p *ImageCacheProcessor) RunOnce(ctx context.Context, workerID string, claimLimit int, concurrency int) (ImageCacheRunStats, error) {
	if p == nil {
		return ImageCacheRunStats{}, nil
	}
	pipe := p.startImageCachePipeline(ctx, concurrency, false)
	defer pipe.close()
	return p.runPage(ctx, workerID, claimLimit, pipe, nil)
}

// runPage is RunOnce with the run's pipeline. It calls started, when not nil,
// once every job it claimed has started or gone back to the queue, with the
// number it claimed; a run claims its next page then (runUntilIdle).
func (p *ImageCacheProcessor) runPage(ctx context.Context, workerID string, claimLimit int, pipe *imageCachePipeline, started func(claimed int)) (ImageCacheRunStats, error) {
	var stats ImageCacheRunStats
	if started == nil {
		started = func(int) {}
	}
	if p == nil || p.jobs == nil || p.cacher == nil || !p.enabled.Load() || p.storageHeld(ctx) || p.storageRecentlyDown() {
		started(0)
		return stats, nil
	}
	if claimLimit <= 0 {
		claimLimit = 100
	}
	if p.outage.unsettled() {
		claimLimit = 1
	}

	claimStarted := time.Now()
	jobs, err := p.jobs.ClaimDue(ctx, workerID, claimLimit)
	if err != nil {
		started(0)
		return stats, err
	}
	if len(jobs) == 0 {
		started(0)
		p.cleanupSucceeded(ctx, &stats)
		return stats, nil
	}
	stats = p.runClaimedPage(ctx, workerID, jobs, pipe, claimStarted, false, func() { started(len(jobs)) })
	p.cleanupSucceeded(ctx, &stats)
	return stats, nil
}

// ArtworkCachingEnabled reports whether the processor caches anything. Callers
// use it to decide whether to advertise an artwork step at all.
func (p *ImageCacheProcessor) ArtworkCachingEnabled() bool {
	return p != nil && p.jobs != nil && p.cacher != nil && p.enabled.Load()
}

// WireArtworkCaching connects the services that queue artwork to the queue and
// makes them follow metadata.cache_images. current returns the live config,
// which must already hold a change when onChange reports it.
func WireArtworkCaching(
	onChange func(func(old, updated *config.Config)),
	current func() *config.Config,
	service *MetadataService,
	people *PersonRefreshService,
	jobs ImageCacheJobEnqueuer,
	processor *ImageCacheProcessor,
) {
	service.SetImageCacheJobEnqueuer(jobs)
	people.SetPhotoCaching(jobs, processor)
	// The lock spans the read, so the first apply can't put an older value
	// back over a change reported while it runs.
	var mu sync.Mutex
	apply := func() {
		mu.Lock()
		defer mu.Unlock()
		enabled := current().Metadata.CacheImages
		service.SetAutoCacheImages(enabled)
		processor.SetEnabled(enabled)
	}
	onChange(func(_, _ *config.Config) { apply() })
	// After registering, so a change saved during startup isn't missed.
	apply()
}

// CacheTargetArtwork processes only the artwork queued for a manually
// refreshed item, and for a series also the artwork of its seasons, episodes,
// and localizations, which are queued under their own content IDs. It waits a
// bounded while for jobs a background worker already holds so the interactive
// refresh does not report success before the cached paths have been updated;
// past that it returns ErrTargetArtworkPending and lets the queue finish. It
// does the same when a job was left for a server that can see its library
// root. While metadata.cache_images is off it does nothing.
func (p *ImageCacheProcessor) CacheTargetArtwork(ctx context.Context, targetContentID string) error {
	if !p.ArtworkCachingEnabled() {
		return nil
	}
	targetContentID = strings.TrimSpace(targetContentID)
	if targetContentID == "" {
		return fmt.Errorf("target content ID is required")
	}
	store, ok := p.jobs.(targetImageCacheJobStore)
	if !ok {
		return fmt.Errorf("metadata image cache does not support targeted processing")
	}
	if p.storageHeld(ctx) {
		return ErrTargetArtworkPending
	}

	// Once, up front: the user asked for this item, so artwork deferred by an
	// earlier failure becomes due now. Repeating it on every poll would clear
	// backoff that background workers set on sibling jobs and would turn the
	// wait below into a write-heavy hot loop.
	if err := store.retryTargetNow(ctx, targetContentID); err != nil {
		return err
	}

	idleTimeout := p.idleWaitTimeout
	if idleTimeout <= 0 {
		idleTimeout = immediateImageCacheIdleTimeout
	}
	workerID := uuid.NewString()
	poll := immediateImageCacheMinPoll
	began := time.Now()
	deadline := began.Add(idleTimeout)
	failed, deferred := 0, 0
	pending := false
	for {
		// Re-read each round: once caching is turned off, jobs must not be
		// claimed only to be handed straight back.
		if !p.enabled.Load() {
			return nil
		}
		claimStarted := time.Now()
		jobs, err := store.claimDueForTarget(ctx, workerID, targetContentID, immediateImageCacheClaimLimit)
		if err != nil {
			return err
		}
		if len(jobs) > 0 {
			stats := p.runClaimedJobs(ctx, workerID, jobs, immediateImageCacheConcurrency, claimStarted, true)
			if err := ctx.Err(); err != nil {
				return err
			}
			// Failures are collected rather than returned: the remaining
			// artwork still gets cached, and a failed job carries its own
			// backoff so it is not reclaimed by the loop below. A deferred
			// job waits for a server that can see its library root; the
			// check after the loop finds it.
			failed += stats.Failed
			deferred += stats.Deferred
			// While storage does not answer, or not always, every further page
			// may hold the refresh, and the admin jobs behind it, for as long as
			// a job takes. The queue has the rest.
			if deferred > 0 && (p.outage.unsettled() || time.Since(began) >= ImageCacheJobTimeout) {
				pending = true
				break
			}
			// A page that went back to the queue unstarted (no worker or
			// budget slot in time) leaves the rest to the background drain
			// rather than claiming it again.
			if stats.Processed() == 0 {
				pending = true
				break
			}
			poll = immediateImageCacheMinPoll
			deadline = time.Now().Add(idleTimeout)
			continue
		}

		running, err := store.targetHasRunningJobs(ctx, targetContentID)
		if err != nil {
			return err
		}
		if !running {
			break
		}
		if !time.Now().Before(deadline) {
			if failed > 0 {
				return fmt.Errorf("%d refreshed artwork image(s) failed to cache, and %w", failed, ErrTargetArtworkPending)
			}
			return ErrTargetArtworkPending
		}
		timer := time.NewTimer(poll)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
		poll = min(2*poll, immediateImageCacheMaxPoll)
	}
	// A target job left for a server with its storage mounted, by this call
	// or another worker, keeps the artwork pending while it still waits; one
	// such a server has copied since does not.
	if !pending {
		waiting, err := store.targetHasDeferredLocalJobs(ctx, targetContentID)
		if err != nil {
			return err
		}
		pending = waiting
	}
	switch {
	case failed > 0 && pending:
		return fmt.Errorf("%d refreshed artwork image(s) failed to cache, and %w", failed, ErrTargetArtworkPending)
	case failed > 0:
		return fmt.Errorf("%d refreshed artwork image(s) failed to cache", failed)
	case pending:
		return ErrTargetArtworkPending
	}
	return nil
}

// runClaimedJobs is processClaimedJobs for a manual refresh when interactive
// is set: its jobs wait for budget slots ahead of background work.
func (p *ImageCacheProcessor) runClaimedJobs(ctx context.Context, workerID string, jobs []*models.MetadataImageCacheJob, concurrency int, claimStarted time.Time, interactive bool) ImageCacheRunStats {
	pipe := p.startImageCachePipeline(ctx, concurrency, interactive)
	defer pipe.close()
	return p.runClaimedPage(ctx, workerID, jobs, pipe, claimStarted, interactive, nil)
}

// EncodedImage is a source an ImageVariantEncoder has encoded into its
// variant ladder, waiting to be stored. Request is the request it was encoded
// for.
type EncodedImage struct {
	Request   CacheImageRequest
	Variants  *imageutil.VariantResult
	Thumbhash string
}

// ImageVariantEncoder is optional on an ImageByteCacher. It splits
// CacheImageBytes in two: EncodeImageBytes is the CPU work, the decode and
// the variant encodes, and StoreEncodedImage the storage and database writes.
// With it, the processor's encoders hand each encoded image to a store worker
// and take the next source instead of waiting on those writes.
// *imagecache.Cacher implements it.
type ImageVariantEncoder interface {
	EncodeImageBytes(data []byte, req CacheImageRequest) (*EncodedImage, error)
	StoreEncodedImage(ctx context.Context, encoded *EncodedImage) (*CacheImageResult, error)
}

// imageCachePipeline runs the jobs of one run, across the pages it overlaps
// (runUntilIdle claims a page while the last jobs of the one before finish),
// in three stages:
//
//   - A page's fetchers check each job and read its source, a remote download
//     or a local file. fetches is held by a job from the start of its fetch
//     until its source is queued for an encoder, which bounds the source bytes
//     held in memory.
//   - concurrency encoders, which live as long as the run, take the sources
//     from ready. Each holds a slot of the shared artwork budget while it
//     encodes, which bounds the CPU and native memory the process uses. Each
//     stays on one OS thread for the run, so no more than concurrency threads
//     ever run this run's libvips and libwebp work, rather than whichever
//     threads the Go scheduler happened to pick.
//   - When the cacher is an ImageVariantEncoder, store workers take the
//     encoded images from stores and upload them, record their revisions and
//     finish their jobs, so an encoder's core is not idle while it waits on
//     those writes. Otherwise the encoder does that itself.
//
// A provider's latency then overlaps other jobs' encodes, and the writes the
// encodes after them. close waits for every stage to stop.
type imageCachePipeline struct {
	fetches    chan struct{}
	byteBudget *artworkPipelineByteBudget
	ready      chan imageCacheEncodeItem
	// stores is nil when the cacher cannot store apart from encoding.
	stores   chan imageCacheStoreItem
	encoders sync.WaitGroup
	storers  sync.WaitGroup
}

// imageCachePageJobs are the jobs of one claimed page in the pipeline. pending
// counts the started jobs that have neither finished nor been listed to go
// back to the queue; the page waits for it before it requeues the listed jobs
// and returns its stats.
type imageCachePageJobs struct {
	tally       *imageCachePageTally
	interactive bool
	pending     sync.WaitGroup
}

// imageCacheEncodeItem is a started job whose source is read, waiting for an
// encoder. deadline is ImageCacheJobTimeout from the start of its fetch, but
// no later than leaves imageCacheStoreReserve of its lease.
type imageCacheEncodeItem struct {
	page     *imageCachePageJobs
	job      *models.MetadataImageCacheJob
	deadline time.Time
	src      imageCacheSource
	lease    *artworkByteLease
}

// imageCacheStoreItem is an encoded job waiting for a store worker, which must
// take it before deadline: the encode's, or imageCacheStorageStall from its end
// when that is later. Storing then has as long again (storeDeadline), so however
// long the encode took, a deadline that passes in this stage is storage's doing.
type imageCacheStoreItem struct {
	page     *imageCachePageJobs
	job      *models.MetadataImageCacheJob
	deadline time.Time
	encoded  *EncodedImage
	lease    *artworkByteLease
}

// startImageCachePipeline starts a run's pipeline with concurrency encoders,
// 4 when it is not positive. A remote job spends most of its time waiting on
// the provider, so the run fetches up to four sources per encoder (at least
// 8, at most 32) to keep every encoder busy. Storing is mostly waiting on the
// artwork store and the database, so there are two store workers per
// encoder, and as many encoded images may wait for one, which bounds the
// encoded bytes held in memory. Sizing them by the encoders keeps the
// uploads in flight proportional to the configured worker count. Unless the
// run is interactive, its encoders step back for everything else that wants the
// CPU (imageEncodeNice). The caller closes the pipeline.
func (p *ImageCacheProcessor) startImageCachePipeline(ctx context.Context, concurrency int, interactive bool) *imageCachePipeline {
	if concurrency <= 0 {
		concurrency = 4
	}
	pipe := &imageCachePipeline{
		fetches:    make(chan struct{}, min(32, max(8, 4*concurrency))),
		byteBudget: newArtworkPipelineByteBudget(concurrency),
		ready:      make(chan imageCacheEncodeItem, max(concurrency, 4)),
	}
	encoder, split := p.cacher.(ImageVariantEncoder)
	if split {
		storers := 2 * concurrency
		pipe.stores = make(chan imageCacheStoreItem, storers)
		for range storers {
			pipe.storers.Go(func() {
				for item := range pipe.stores {
					p.storeEncoded(ctx, encoder, item)
				}
			})
		}
	}
	for range concurrency {
		pipe.encoders.Go(func() {
			// One thread for the run, which ends with it.
			procgroup.OnDiscardedThread(func() {
				lowered := !interactive && p.lowerEncoder(ctx)
				for item := range pipe.ready {
					item.src.req.Background = lowered
					p.encodeFetched(ctx, item, encoder, pipe.stores)
				}
			})
		})
	}
	return pipe
}

// imageEncodeNice is the nice value of background encoders. They are most of
// the CPU a first scan uses, and on a small machine they compete with the scan,
// PostgreSQL and playback. An encoder still gets about a tenth of a core that
// one other thread wants, which keeps a job within ImageCacheJobTimeout; at the
// lowest priority it would get a seventieth.
const imageEncodeNice = 10

var encoderPriorityWarning sync.Once

// lowerEncoder lowers the calling thread to imageEncodeNice, and reports whether
// that changed its priority. Where it doesn't, as outside Linux, encodes may go
// on using idle cores as well.
func (p *ImageCacheProcessor) lowerEncoder(ctx context.Context) bool {
	lowered, err := procgroup.LowerThread(imageEncodeNice)
	if err != nil {
		encoderPriorityWarning.Do(func() {
			p.logger.WarnContext(ctx, "metadata image cache: could not lower the priority of background encoders", "error", err)
		})
	}
	return lowered
}

// close stops the pipeline once every page using it has returned.
func (pipe *imageCachePipeline) close() {
	close(pipe.ready)
	pipe.encoders.Wait()
	if pipe.stores != nil {
		close(pipe.stores)
		pipe.storers.Wait()
	}
}

// imageCachePageTally collects the outcomes of a page's jobs, and the jobs
// that go back to the queue unstarted, from its fetchers, encoders and store
// workers.
type imageCachePageTally struct {
	mu        sync.Mutex
	stats     ImageCacheRunStats
	unstarted []int64
}

func (t *imageCachePageTally) leave(jobs ...*models.MetadataImageCacheJob) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, job := range jobs {
		t.unstarted = append(t.unstarted, job.ID)
	}
}

func (t *imageCachePageTally) record(result imageCacheProcessResult) {
	t.mu.Lock()
	defer t.mu.Unlock()
	switch result.outcome {
	case "succeeded":
		t.stats.Succeeded++
	case imageCacheOutcomeSkipped:
		t.stats.Skipped++
	case imageCacheOutcomeDeferred:
		t.stats.Skipped++
		t.stats.Deferred++
	default:
		t.stats.Failed++
	}
	t.stats.UploadedVariants += result.uploadedVariants
	t.stats.ExistingVariants += result.existingVariants
}

// runClaimedPage runs a claimed page through pipe (see imageCachePipeline).
// It starts a fetcher for each job, and returns once every job has finished
// or gone back to the queue. allStarted, when not nil, is called once every
// job has started or gone back to the queue.
func (p *ImageCacheProcessor) runClaimedPage(ctx context.Context, workerID string, jobs []*models.MetadataImageCacheJob, pipe *imageCachePipeline, claimStarted time.Time, interactive bool, allStarted func()) ImageCacheRunStats {
	tally := &imageCachePageTally{stats: ImageCacheRunStats{Claimed: len(jobs)}}
	if allStarted == nil {
		allStarted = func() {}
	}
	if len(jobs) == 0 {
		allStarted()
		return tally.stats
	}
	page := &imageCachePageJobs{tally: tally, interactive: interactive}

	// A job waiting for a fetch slot must start early enough to finish inside
	// its lease; past that, another server could recover it as abandoned and
	// run it twice. Jobs not started by then go back to the queue.
	startCtx, cancelStart := context.WithDeadline(ctx, latestImageCacheJobStart(claimStarted))
	defer cancelStart()
	leaseEnd := claimStarted.Add(ImageCacheLeaseDuration - imageCacheStoreReserve)
loop:
	for i, job := range jobs {
		// Disabling caching mid-run stops jobs from starting (see
		// SetEnabled).
		if !p.enabled.Load() {
			tally.leave(job)
			continue
		}
		// Take the slot before spawning so cancellation is observed here
		// rather than inside a goroutine that already holds a claimed job.
		select {
		case pipe.fetches <- struct{}{}:
		case <-startCtx.Done():
			tally.leave(jobs[i:]...)
			break loop
		}
		// A free slot can still be taken after the deadline passed.
		if startCtx.Err() != nil {
			<-pipe.fetches
			tally.leave(jobs[i:]...)
			break loop
		}
		if !p.enabled.Load() {
			<-pipe.fetches
			tally.leave(job)
			continue
		}
		lease, leaseErr := pipe.byteBudget.acquireLease(startCtx)
		if leaseErr != nil {
			<-pipe.fetches
			tally.leave(jobs[i:]...)
			break loop
		}
		if startCtx.Err() != nil {
			lease.release()
			<-pipe.fetches
			tally.leave(jobs[i:]...)
			break loop
		}
		if !p.enabled.Load() {
			lease.release()
			<-pipe.fetches
			tally.leave(job)
			continue
		}
		page.pending.Add(1)
		go func() {
			queued := false
			defer func() {
				<-pipe.fetches
				if !queued {
					lease.release()
					page.pending.Done()
				}
			}()
			// Admitted by the cutoff, but the goroutine may run after it: a
			// deadline past the lease would let the job outlive its claim.
			deadline := time.Now().Add(ImageCacheJobTimeout)
			if deadline.After(leaseEnd) {
				deadline = leaseEnd
			}
			jobCtx, cancelJob := context.WithDeadline(ctx, deadline)
			defer cancelJob()
			// Background jobs right after a full-store failure wait without
			// downloading; a manual refresh always tries.
			if !interactive && p.storageRecentlyFull() && p.deferForFullStorage(jobCtx, job) {
				tally.record(imageCacheProcessResult{outcome: imageCacheOutcomeDeferred})
				return
			}
			if !interactive && p.storageRecentlyDown() && p.deferForStorageDown(jobCtx, job) {
				tally.record(imageCacheProcessResult{outcome: imageCacheOutcomeDeferred})
				return
			}
			fetchCtx := WithArtworkByteReservation(jobCtx, lease.ensureCapacity)
			src, done := p.fetchSource(fetchCtx, job)
			if done != nil {
				tally.record(*done)
				return
			}
			lease.finishFetch(int64(len(src.data)))
			pipe.ready <- imageCacheEncodeItem{page: page, job: job, deadline: deadline, src: src, lease: lease}
			queued = true
		}()
	}
	allStarted()
	page.pending.Wait()

	if len(tally.unstarted) > 0 {
		requeueCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		if err := p.jobs.RequeueClaimed(requeueCtx, tally.unstarted, workerID); err != nil {
			p.logger.WarnContext(ctx, "metadata image cache: failed to requeue unstarted jobs", "count", len(tally.unstarted), "error", err)
		}
		cancel()
	}

	return tally.stats
}

// encodeFetched caches a fetched job's source while holding a slot of the
// artwork budget, within the job's deadline. With an encoder and a stores
// queue, it holds the slot only for the encode and queues the encoded image
// for a store worker; otherwise it caches and finishes the job itself. A job
// interrupted by run cancellation or caching shutdown goes back to the queue
// unfinished; a job whose own per-job deadline expires after fetching records
// a failed attempt with backoff instead of requeuing immediately forever.
func (p *ImageCacheProcessor) encodeFetched(ctx context.Context, item imageCacheEncodeItem, encoder ImageVariantEncoder, stores chan<- imageCacheStoreItem) {
	tally := item.page.tally
	queued := false
	defer func() {
		if !queued {
			item.lease.release()
			item.page.pending.Done()
		}
	}()
	jobCtx, cancel := context.WithDeadline(ctx, item.deadline)
	defer cancel()
	if jobCtx.Err() != nil {
		if ctx.Err() != nil {
			tally.leave(item.job)
		} else {
			tally.record(p.finishCachedSource(ctx, item.job, nil, p.outage.explain(jobCtx.Err())))
		}
		return
	}
	release, err := p.workBudget.acquireFor(jobCtx, item.page.interactive)
	// A free slot can still be taken after the job's time ran out.
	if err == nil && jobCtx.Err() != nil {
		release()
		err = jobCtx.Err()
	}
	if err != nil {
		if ctx.Err() != nil {
			tally.leave(item.job)
		} else {
			tally.record(p.finishCachedSource(ctx, item.job, nil, p.outage.explain(err)))
		}
		return
	}
	defer release()
	if !p.enabled.Load() {
		tally.leave(item.job)
		return
	}
	// A job fetched before another found the store full waits too, rather
	// than writing.
	if !item.page.interactive && p.storageRecentlyFull() && p.deferForFullStorage(jobCtx, item.job) {
		tally.record(imageCacheProcessResult{outcome: imageCacheOutcomeDeferred})
		return
	}
	if !item.page.interactive && p.storageRecentlyDown() && p.deferForStorageDown(jobCtx, item.job) {
		tally.record(imageCacheProcessResult{outcome: imageCacheOutcomeDeferred})
		return
	}
	if stores == nil || item.src.byteCacher == nil {
		tally.record(p.cacheSource(jobCtx, item.job, item.src))
		return
	}
	encoded, err := encoder.EncodeImageBytes(item.src.data, item.src.req)
	item.src.data = nil
	// The encode's native memory is freed; the budget slot goes to the next
	// encode while this one's writes wait. Replace the raw source byte reserve
	// with the encoded WebP size before handing the lease to a store worker.
	release()
	if err == nil && ctx.Err() == nil {
		// Storage never saw an image whose encode took all of the job's time.
		err = jobCtx.Err()
	}
	if err != nil {
		tally.record(p.finishCachedSource(ctx, item.job, nil, err))
		return
	}
	encodedBytes := encodedImageBytes(encoded)
	storeItem := imageCacheStoreItem{page: item.page, job: item.job, deadline: storeDeadline(item.deadline), encoded: encoded, lease: item.lease}
	if item.lease != nil && !item.lease.tryAdjustWithinLimit(encodedBytes) {
		// Encoded variants grew past the pipeline byte budget: account for the
		// bytes to pause prefetching and store synchronously instead of
		// buffering an over-budget ladder in the async store queue.
		item.lease.adjustNonBlocking(encodedBytes)
		queued = true // storeEncoded owns lease.release() and pending.Done()
		p.storeEncoded(ctx, encoder, storeItem)
		return
	}
	stores <- storeItem
	queued = true
}

// storeEncoded stores an encoded image and finishes its job, within the job's
// deadline. Run cancellation, before or during the store, requeues the job; a
// storage error records a failed attempt with backoff, unless it says that
// storage does not answer (storageWaitError, storageDown).
func (p *ImageCacheProcessor) storeEncoded(ctx context.Context, encoder ImageVariantEncoder, item imageCacheStoreItem) {
	defer func() {
		item.lease.release()
		item.page.pending.Done()
	}()
	if ctx.Err() != nil {
		item.page.tally.leave(item.job)
		return
	}
	if !time.Now().Before(item.deadline) {
		item.page.tally.record(p.finishCachedSource(ctx, item.job, nil, storageWaitError(context.DeadlineExceeded, 0)))
		return
	}
	result, err := p.storeImage(ctx, encoder, item.encoded, item.deadline)
	if ctx.Err() != nil {
		// The job cannot be finished on a canceled run; what the store
		// wrote is reused when it runs again.
		item.page.tally.leave(item.job)
		return
	}
	// Its own time: storing may have used all of the job's.
	finishCtx, cancelFinish := terminalJobContext(ctx)
	defer cancelFinish()
	item.page.tally.record(p.finishCachedSource(finishCtx, item.job, result, err))
}

// storeImage stores encoded by deadline, or within imageCacheStorageStall when
// that is later. A deadline that passes comes back as storageWaitError.
func (p *ImageCacheProcessor) storeImage(ctx context.Context, encoder ImageVariantEncoder, encoded *EncodedImage, deadline time.Time) (*CacheImageResult, error) {
	started := time.Now()
	ctx, cancel := context.WithDeadline(ctx, storeDeadline(deadline))
	defer cancel()
	result, err := encoder.StoreEncodedImage(ctx, encoded)
	return result, storageWaitError(err, time.Since(started))
}

// DrainUntilIdle processes only jobs that have already been queued by scans,
// metadata refreshes, or explicit artwork changes. It never performs the
// full-catalog discovery sweep, so it is safe for startup and interval tasks:
// an idle server stays idle instead of turning every scheduler tick into a
// library-wide backfill.
func (p *ImageCacheProcessor) DrainUntilIdle(ctx context.Context, workerID string, claimLimit int, concurrency int, maxRuntime time.Duration, reportProgress ImageCacheRunProgressReporter) (ImageCacheRunStats, error) {
	p.replayRefusedLocalArtwork(ctx)
	return p.runUntilIdle(ctx, workerID, claimLimit, concurrency, maxRuntime, false, reportProgress)
}

// imageCacheSucceededRetention is how long a drain waits before checking
// whether a finished job still identifies the source of a stored image.
const imageCacheSucceededRetention = 30 * 24 * time.Hour

// HasDrainWork reports whether DrainUntilIdle has anything to do: the refused
// artwork replay or, while caching is on, a due job, a lease to recover or
// finished jobs to check.
func (p *ImageCacheProcessor) HasDrainWork(ctx context.Context) (bool, error) {
	if _, ok := p.jobs.(localArtworkReplayer); ok && !p.localReplayDone.Load() {
		return true, nil
	}
	if !p.ArtworkCachingEnabled() || p.storageHeld(ctx) || p.storageRecentlyDown() {
		return false, nil // A drain claims and deletes nothing.
	}
	checker, ok := p.jobs.(imageCacheWorkChecker)
	if !ok {
		return true, nil
	}
	return checker.HasDrainWork(ctx, time.Now().Add(-imageCacheSucceededRetention))
}

// replayRefusedLocalArtwork asks the store to requeue the local artwork jobs
// that older builds refused for an identity check the current build no longer
// makes. The store decides when that is safe (once no older build is live), so
// a drain asks until it reports done. A failure is logged and the drain goes
// on: the replay is a repair, and the next drain asks again.
func (p *ImageCacheProcessor) replayRefusedLocalArtwork(ctx context.Context) {
	if p == nil || p.localReplayDone.Load() {
		return
	}
	replayer, ok := p.jobs.(localArtworkReplayer)
	if !ok {
		return
	}
	done, err := replayer.ReplayRefusedLocalArtwork(ctx)
	if err != nil {
		p.logger.WarnContext(ctx, "metadata image cache: replaying refused local artwork failed", "error", err)
		return
	}
	if done {
		p.localReplayDone.Store(true)
	}
}

// RunUntilIdle drains the queue and explicitly discovers uncached provider
// artwork across the catalog. This is the manual backfill path; scheduled
// cache processing must use DrainUntilIdle.
func (p *ImageCacheProcessor) RunUntilIdle(ctx context.Context, workerID string, claimLimit int, concurrency int, maxRuntime time.Duration, reportProgress ImageCacheRunProgressReporter) (ImageCacheRunStats, error) {
	return p.runUntilIdle(ctx, workerID, claimLimit, concurrency, maxRuntime, true, reportProgress)
}

// imageCacheLadderBackfillBatchSize bounds one enqueue step of the ladder
// backfill. It is smaller than the discovery sweep because each of these jobs
// re-downloads artwork that is already cached: the queue should stay short
// enough that ordinary scan-driven work is not stuck behind a whole library.
const imageCacheLadderBackfillBatchSize = 200

// RunLadderBackfill regenerates already-cached artwork against the current
// variant ladder, in bounded batches, draining each batch before enqueuing the
// next. It reports whether the pass ran to completion; only a complete pass may
// be recorded against artworkkey.LadderVersion.
//
// "Complete" means no artwork is missing the new rung any more — a question
// about storage, asked of the artwork revision manifest, not about this run's
// job bookkeeping. That distinction is what makes the sweep safe on a cluster.
// Running out of enqueueable work only means nothing is actionable here and now:
// another node may hold the rest in flight, a node may have died mid-batch, a
// node still on an older revision may have "succeeded" a job while writing only
// the old rungs, and a job that exhausted its retries is parked out of view. In
// every one of those cases the artwork still lacks the rung, so the sweep must
// not call itself done — and next time round, those rows simply match again.
// The exception is artwork whose job failed for good, which no sweep can help
// (HasLadderBackfillRemaining).
//
// Interrupting it is safe and re-running it is cheap: the cacher skips uploading
// variants whose objects already match, so a repeated pass costs the source
// download and nothing else. An incomplete pass simply resumes on the next
// scheduled run.
func (p *ImageCacheProcessor) RunLadderBackfill(
	ctx context.Context,
	workerID string,
	claimLimit int,
	concurrency int,
	maxRuntime time.Duration,
	reportProgress ImageCacheRunProgressReporter,
) (ImageCacheRunStats, bool, error) {
	var total ImageCacheRunStats
	if p == nil || p.jobs == nil || p.cacher == nil {
		return total, false, nil
	}
	backfiller, ok := p.jobs.(imageCacheLadderBackfiller)
	if !ok {
		return total, false, nil
	}
	// Caching being off is not completion: recording the version would skip the
	// backfill permanently for a deployment that turns caching back on.
	if !p.enabled.Load() {
		return total, false, nil
	}

	limited := maxRuntime > 0
	deadline := time.Time{}
	if limited {
		deadline = time.Now().Add(maxRuntime)
	}

	for {
		if err := ctx.Err(); err != nil {
			return total, false, err
		}
		if !p.enabled.Load() {
			return total, false, nil
		}
		remaining := time.Duration(0)
		if limited {
			remaining = time.Until(deadline)
			if remaining <= 0 {
				total.RuntimeLimited = true
				return total, false, nil
			}
		}

		enqueued, err := backfiller.EnqueueLadderBackfill(ctx, imageCacheLadderBackfillBatchSize)
		if err != nil {
			return total, false, err
		}
		total.EnqueuedExisting += enqueued
		reportImageCacheRunProgress(reportProgress, total)
		if enqueued == 0 {
			// Nothing left to queue here. Whether that means "finished" is a
			// question about the artwork, not about this run.
			remainingWork, err := backfiller.HasLadderBackfillRemaining(ctx)
			if err != nil {
				return total, false, err
			}
			total.LadderBlocked = remainingWork && total.EnqueuedExisting == 0
			return total, !remainingWork, nil
		}

		stats, err := p.DrainUntilIdle(ctx, workerID, claimLimit, concurrency, remaining, reportProgress)
		total.add(stats)
		total.Batches += stats.Batches
		reportImageCacheRunProgress(reportProgress, total)
		if err != nil {
			return total, false, err
		}
		if p.storageRecentlyDown() {
			return total, false, nil // Queueing more would drain nothing.
		}
		if stats.RuntimeLimited {
			total.RuntimeLimited = true
			return total, false, nil
		}
	}
}

func (p *ImageCacheProcessor) runUntilIdle(ctx context.Context, workerID string, claimLimit int, concurrency int, maxRuntime time.Duration, discover bool, reportProgress ImageCacheRunProgressReporter) (ImageCacheRunStats, error) {
	var total ImageCacheRunStats
	if p == nil {
		return total, nil
	}
	select {
	case <-ctx.Done():
		return total, ctx.Err()
	case <-p.runGate:
	}
	defer func() {
		p.runGate <- struct{}{}
		if total.Succeeded >= 8 {
			procmem.NoteBurst()
		}
	}()
	if p.jobs == nil || p.cacher == nil {
		return total, nil
	}
	// With caching off the provider-artwork backfill does not run, and
	// draining claims nothing (RunOnce).
	if discover && !p.enabled.Load() {
		return total, ErrImageCachingDisabled
	}
	if discover && p.storageHeld(ctx) {
		return total, blobstore.ErrLocationPending
	}
	// The backlog counts due and running jobs; with caching off this run touches
	// none of them, so it reports no denominator.
	if p.enabled.Load() {
		total.Backlog = p.sampleBacklog(ctx)
	}
	reportImageCacheRunProgress(reportProgress, total)

	// A positive runtime bounds scheduled draining; zero or negative means the
	// explicit manual backfill keeps going until the catalog is exhausted or its
	// context is canceled.
	limited := maxRuntime > 0
	deadline := time.Time{}
	if limited {
		deadline = time.Now().Add(maxRuntime)
	}
	var discoveryCursor imageCacheDiscoveryCursor
	discoveredThisSweep := false
	enqueuedThisSweep := false
	confirmationSweep := false

	// The run claims a page while the last jobs of the page before it finish,
	// so the encoders do not idle through the next claim and its first
	// downloads. The pages share the run's pipeline, so the run still encodes
	// concurrency jobs and fetches a bounded number at once. next is the page
	// claimed ahead; every return waits for it, so no job of this run is still
	// in flight once it returns, and the pipeline closes after that.
	pipe := p.startImageCachePipeline(ctx, concurrency, false)
	defer pipe.close()
	var next *imageCachePage
	collect := func(page *imageCachePage) error {
		result := <-page.done
		if result.stats.Processed() > 0 {
			// Back-to-back batches keep the decode budget from going idle,
			// which is when it hands freed native memory back on its own.
			imageutil.TrimNativeMemory()
		}
		total.Batches++
		total.add(result.stats)
		reportImageCacheRunProgress(reportProgress, total)
		return result.err
	}
	finish := func(err error) (ImageCacheRunStats, error) {
		if next != nil {
			if nextErr := collect(next); err == nil {
				err = nextErr
			}
			next = nil
		}
		return total, err
	}
	mayClaimAhead := func() bool {
		// While storage is down the one job tried must finish first.
		return ctx.Err() == nil && p.enabled.Load() && !p.outage.unsettled() && (!limited || time.Now().Before(deadline))
	}
	for {
		current := next
		next = nil
		claimedAhead := current != nil
		if current == nil {
			if err := ctx.Err(); err != nil {
				return total, err
			}
			if discover && !p.enabled.Load() {
				return total, ErrImageCachingDisabled
			}
			if limited && !time.Now().Before(deadline) {
				total.RuntimeLimited = true
				return total, nil
			}
			current = p.startPage(ctx, workerID, claimLimit, pipe)
		}
		<-current.started
		if current.claimed > 0 && mayClaimAhead() {
			next = p.startPage(ctx, workerID, claimLimit, pipe)
		}
		if err := collect(current); err != nil {
			return finish(err)
		}
		// SetEnabled may change while a claimed batch is in flight. Re-check
		// before looping or discovering so disabling caching cannot turn an
		// unbounded manual backfill into a rapid enqueue-only catalog sweep.
		if discover && !p.enabled.Load() {
			return finish(ErrImageCachingDisabled)
		}
		if discover && p.storageRecentlyDown() {
			return finish(errArtworkStorageDown)
		}
		// An earlier page may release unstarted jobs or make an explicit
		// reread due when it finishes. Confirm an empty early claim after
		// that page finishes before declaring the queue idle.
		if current.claimed > 0 || claimedAhead {
			continue
		}
		if !discover {
			return total, nil
		}
		// Keep walking source-keyed discovery pages until one queues work. When a
		// sweep reaches the end after seeing candidates, wrap once and confirm
		// that no work appeared behind the in-memory cursor during the sweep.
		for {
			if err := ctx.Err(); err != nil {
				return total, err
			}
			if !p.enabled.Load() {
				return total, ErrImageCachingDisabled
			}
			if limited && !time.Now().Before(deadline) {
				total.RuntimeLimited = true
				return total, nil
			}
			page, err := p.jobs.EnqueueExistingProviderArtwork(ctx, discoveryCursor, imageCacheDiscoveryBatchSize)
			if err != nil {
				return total, err
			}
			discoveryCursor = page.Next
			discoveredThisSweep = discoveredThisSweep || page.Discovered > 0
			total.EnqueuedExisting += page.Enqueued
			reportImageCacheRunProgress(reportProgress, total)
			if page.Enqueued > 0 {
				enqueuedThisSweep = true
				break
			}
			if !page.Complete {
				continue
			}
			if !discoveredThisSweep {
				return total, nil
			}
			if confirmationSweep && !enqueuedThisSweep {
				// A second complete sweep reported candidates but could not enqueue
				// any of them. Repeating the same non-actionable catalog state cannot
				// make progress; a later explicit backfill starts fresh from durable
				// queue and catalog state.
				return total, nil
			}
			// Queue rows and cached paths now reflect the completed sweep. Resetting
			// catches concurrent changes that sorted behind the cursor. A retry or
			// process restart also starts here and safely reuses those durable rows.
			discoveryCursor = imageCacheDiscoveryCursor{}
			discoveredThisSweep = false
			enqueuedThisSweep = false
			confirmationSweep = true
		}
	}
}

// imageCachePage is a page a run has claimed, or is claiming, and processes
// in the background (runPage). started is closed once its jobs have all
// started or gone back to the queue, with claimed set to how many there
// were; done then delivers its result.
type imageCachePage struct {
	started chan struct{}
	claimed int
	done    chan imageCachePageResult
}

type imageCachePageResult struct {
	stats ImageCacheRunStats
	err   error
}

func (p *ImageCacheProcessor) startPage(ctx context.Context, workerID string, claimLimit int, pipe *imageCachePipeline) *imageCachePage {
	page := &imageCachePage{started: make(chan struct{}), done: make(chan imageCachePageResult, 1)}
	go func() {
		// Enqueue can replace a running row's source and release its lease.
		// Give each overlapping page a distinct owner so the old copy cannot
		// complete the replacement after this worker claims it again.
		owner := workerID + "/" + uuid.NewString()
		stats, err := p.runPage(ctx, owner, claimLimit, pipe, func(claimed int) {
			page.claimed = claimed
			close(page.started)
		})
		page.done <- imageCachePageResult{stats: stats, err: err}
	}()
	return page
}

// sampleBacklog counts the outstanding queue once per run. It is deliberately
// not called per batch: the count is the run's fixed progress denominator, and
// repeating it would put an aggregate over the whole queue on the hot path.
func (p *ImageCacheProcessor) sampleBacklog(ctx context.Context) ImageCacheBacklog {
	reader, ok := p.jobs.(imageCacheBacklogReader)
	if !ok {
		return ImageCacheBacklog{}
	}
	backlog, err := reader.GetBacklog(ctx)
	if err != nil {
		p.logger.WarnContext(ctx, "metadata image cache: failed to count queue backlog", "error", err)
		return ImageCacheBacklog{}
	}
	return backlog
}

func reportImageCacheRunProgress(reportProgress ImageCacheRunProgressReporter, stats ImageCacheRunStats) {
	if reportProgress == nil {
		return
	}
	reportProgress(stats)
}

func (p *ImageCacheProcessor) cleanupSucceeded(ctx context.Context, stats *ImageCacheRunStats) {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	deleted, err := p.jobs.DeleteSucceededBefore(cleanupCtx, time.Now().Add(-imageCacheSucceededRetention), 1000)
	if err != nil {
		p.logger.WarnContext(ctx, "metadata image cache: failed to delete old succeeded jobs", "error", err)
	} else {
		stats.DeletedSucceeded = deleted
	}
}

func terminalJobContext(parent context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(parent), 10*time.Second)
}

func (p *ImageCacheProcessor) markFailed(parent context.Context, job *models.MetadataImageCacheJob, errText string) {
	writeCtx, cancel := terminalJobContext(parent)
	defer cancel()
	if err := p.jobs.MarkFailed(writeCtx, job.ID, job.AttemptCount, job.LockedBy, errText); err != nil {
		p.logger.WarnContext(parent, "metadata image cache: failed to mark job failed", "job_id", job.ID, "error", err)
	}
}

func (p *ImageCacheProcessor) markSucceeded(parent context.Context, job *models.MetadataImageCacheJob) {
	writeCtx, cancel := terminalJobContext(parent)
	defer cancel()
	if err := p.jobs.MarkSucceeded(writeCtx, job.ID, job.LockedBy); err != nil {
		p.logger.WarnContext(parent, "metadata image cache: failed to mark job succeeded", "job_id", job.ID, "error", err)
	}
}

// discardSuperseded ends a job whose target shows another source by now. The
// job leaves no succeeded row behind, so its source is copied if the target
// takes it again (see ImageCacheJobRepository.DiscardClaimed).
func (p *ImageCacheProcessor) discardSuperseded(parent context.Context, job *models.MetadataImageCacheJob) {
	discarder, ok := p.jobs.(imageCacheJobDiscarder)
	if !ok {
		p.markSucceeded(parent, job)
		return
	}
	writeCtx, cancel := terminalJobContext(parent)
	defer cancel()
	if err := discarder.DiscardClaimed(writeCtx, job.ID, job.LockedBy); err != nil {
		p.logger.WarnContext(parent, "metadata image cache: failed to discard superseded job", "job_id", job.ID, "error", err)
	}
}

// imageCacheOutcomeSkipped is the outcome of a job finished without caching
// anything: its target had moved on, or already pointed elsewhere.
const imageCacheOutcomeSkipped = "skipped"

type imageCacheProcessResult struct {
	outcome          string
	uploadedVariants int
	existingVariants int
}

// imageSourceDownloader is optional on the cacher. One that implements it,
// together with ImageByteCacher, lets the processor download a remote source
// apart from encoding it, so the encoders never wait on the network
// (runClaimedJobs). *imagecache.Cacher implements it.
type imageSourceDownloader interface {
	DownloadImage(ctx context.Context, sourceURL string) ([]byte, error)
}

// imageCacheSource is a job's source, ready to cache: the request, and the
// source's bytes when they have been read. Without bytes, CacheImage
// downloads req.SourceURL itself.
type imageCacheSource struct {
	req        CacheImageRequest
	data       []byte
	byteCacher ImageByteCacher
}

func (p *ImageCacheProcessor) processOne(ctx context.Context, job *models.MetadataImageCacheJob) imageCacheProcessResult {
	src, done := p.fetchSource(ctx, job)
	if done != nil {
		return *done
	}
	return p.cacheSource(ctx, job, src)
}

// fetchSource checks that job is still current and reads its source: a local
// file, or a remote image when the cacher can download apart from caching
// (imageSourceDownloader). When the job ends here, it returns the job's
// result instead.
func (p *ImageCacheProcessor) fetchSource(ctx context.Context, job *models.MetadataImageCacheJob) (imageCacheSource, *imageCacheProcessResult) {
	ended := func(outcome string) (imageCacheSource, *imageCacheProcessResult) {
		return imageCacheSource{}, &imageCacheProcessResult{outcome: outcome}
	}
	if job == nil {
		return ended(imageCacheOutcomeSkipped)
	}
	imageType, err := imageCacheJobImageType(job.ImageType)
	if err != nil {
		p.markFailed(ctx, job, err.Error())
		return ended("failed")
	}

	// Confirm the target still references this job's source before doing the
	// download and immutable upload. The conditional update below remains the
	// final concurrency guard; this early check avoids work for an obsolete job.
	current, err := p.jobs.CurrentTargetSourcePath(ctx, job)
	if err != nil {
		p.markFailed(ctx, job, err.Error())
		return ended("failed")
	}
	if current != job.SourcePath {
		p.discardSuperseded(ctx, job)
		return ended(imageCacheOutcomeSkipped)
	}

	downloadURL := job.SourcePath
	if url, ok := localMetadataImageURL(job.SourcePath); ok {
		// An image URL an NFO names downloads like a provider's, through the
		// cacher's public-address guard.
		downloadURL = url
	} else if isLocalImageSourcePath(job.SourcePath) {
		return p.fetchLocalSource(ctx, job, imageType)
	}
	if isProviderImagePath(downloadURL) {
		if p.resolver == nil {
			p.markFailed(ctx, job, "missing image resolver")
			return ended("failed")
		}
		downloadURL = p.resolver.ResolveImageURL(ctx, job.SourcePath, "original")
		if downloadURL == "" {
			p.markFailed(ctx, job, imageCacheEmptyResolvedURLError)
			return ended("failed")
		}
	}

	src := imageCacheSource{req: CacheImageRequest{
		SourceURL:     downloadURL,
		ProviderID:    job.ProviderID,
		ContentType:   job.ContentType,
		ContentID:     job.ProviderContentID,
		ImageType:     imageType,
		SeasonNumber:  job.SeasonNumber,
		EpisodeNumber: job.EpisodeNumber,
		Language:      job.TargetLanguage,
	}}
	downloader, canDownload := p.cacher.(imageSourceDownloader)
	byteCacher, canCacheBytes := p.cacher.(ImageByteCacher)
	if !canDownload || !canCacheBytes {
		return src, nil
	}
	if src.data, err = downloader.DownloadImage(ctx, downloadURL); err != nil {
		p.markFailed(ctx, job, err.Error())
		return ended("failed")
	}
	src.byteCacher = byteCacher
	return src, nil
}

// cacheSource encodes and stores src, a source fetchSource returned for job,
// then points the job's target at it and finishes the job.
func (p *ImageCacheProcessor) cacheSource(ctx context.Context, job *models.MetadataImageCacheJob, src imageCacheSource) imageCacheProcessResult {
	var result *CacheImageResult
	var err error
	encoder, split := p.cacher.(ImageVariantEncoder)
	switch {
	case src.byteCacher != nil && split:
		// In two steps, so storing has its own time here as well.
		var encoded *EncodedImage
		encoded, err = encoder.EncodeImageBytes(src.data, src.req)
		if err == nil {
			err = ctx.Err()
		}
		if err != nil {
			break
		}
		// The caller cancels nothing but its deadline (copyDiscoveredLocalArtwork).
		deadline, _ := ctx.Deadline()
		ctx = context.WithoutCancel(ctx)
		result, err = p.storeImage(ctx, encoder, encoded, deadline)
		finishCtx, cancel := terminalJobContext(ctx)
		defer cancel()
		return p.finishCachedSource(finishCtx, job, result, err)
	case src.byteCacher != nil:
		result, err = src.byteCacher.CacheImageBytes(ctx, src.data, src.req)
	default:
		result, err = p.cacher.CacheImage(ctx, src.req)
	}
	return p.finishCachedSource(ctx, job, result, err)
}

// finishCachedSource finishes job after its source was cached as result, or
// failed to cache with err: it points the job's target at the cached artwork
// and marks the job, or defers it while the artwork store is full.
func (p *ImageCacheProcessor) finishCachedSource(ctx context.Context, job *models.MetadataImageCacheJob, result *CacheImageResult, err error) imageCacheProcessResult {
	if err != nil {
		if p.storageFull(ctx, job, err) || p.deferForPendingStorage(ctx, job, err) || p.storageDown(ctx, job, err) {
			return imageCacheProcessResult{outcome: imageCacheOutcomeDeferred}
		}
		p.markFailed(ctx, job, err.Error())
		return imageCacheProcessResult{outcome: "failed"}
	}
	p.outage.over()
	if result == nil {
		p.markFailed(ctx, job, "image cache returned no result")
		return imageCacheProcessResult{outcome: "failed"}
	}
	processResult := imageCacheProcessResult{
		uploadedVariants: result.UploadedVariants,
		existingVariants: result.ExistingVariants,
	}
	cachedPath := CachedImageOriginalPath(result)
	if cachedPath == "" {
		p.markFailed(ctx, job, "image cache returned empty stored path")
		processResult.outcome = "failed"
		return processResult
	}
	// For a local source, the target update displaces the previous copy, and
	// the displacement trigger hands it to the artwork revision GC, which
	// deletes it only once nothing references it. Deleting it here would
	// break an admin pick of the same bytes, which shares this key, published
	// since the update.
	p.finishJobWithTargetUpdate(ctx, job, cachedPath, result.Thumbhash, &processResult)
	return processResult
}

// finishJobWithTargetUpdate persists the cached path/thumbhash to the job's
// target row and ends the job, setting processResult.outcome.
func (p *ImageCacheProcessor) finishJobWithTargetUpdate(ctx context.Context, job *models.MetadataImageCacheJob, cachedPath, thumbhash string, processResult *imageCacheProcessResult) {
	updated, err := p.updateTargetArtwork(ctx, job, cachedPath, thumbhash)
	if err != nil {
		p.markFailed(ctx, job, err.Error())
		processResult.outcome = "failed"
		return
	}
	if !updated {
		p.discardSuperseded(ctx, job)
		processResult.outcome = imageCacheOutcomeSkipped
		return
	}
	p.markSucceeded(ctx, job)
	processResult.outcome = "succeeded"
}

func (p *ImageCacheProcessor) updateTargetArtwork(ctx context.Context, job *models.MetadataImageCacheJob, cachedPath, thumbhash string) (bool, error) {
	switch job.TargetType {
	case ImageCacheTargetItem:
		if p.targets.Items == nil {
			return false, errors.New("missing item updater")
		}
		return p.targets.Items.UpdateArtworkIfSourceMatches(ctx, job.TargetContentID, job.ImageType, job.SourcePath, cachedPath, thumbhash)
	case ImageCacheTargetItemBackdrop:
		if p.targets.ItemBackdrops == nil {
			return false, errors.New("missing item backdrop updater")
		}
		rowID, parseErr := strconv.ParseInt(job.TargetContentID, 10, 64)
		if parseErr != nil {
			return false, fmt.Errorf("invalid item backdrop image cache target %q: %w", job.TargetContentID, parseErr)
		}
		return p.targets.ItemBackdrops.UpdateArtworkIfSourceMatches(ctx, rowID, job.SourcePath, cachedPath, thumbhash)
	case ImageCacheTargetItemLocalization:
		if p.targets.ItemLocalizations == nil {
			return false, errors.New("missing item localization updater")
		}
		return p.targets.ItemLocalizations.UpdateArtworkIfSourceMatches(ctx, job.TargetContentID, job.TargetLanguage, job.ImageType, job.SourcePath, cachedPath, thumbhash)
	case ImageCacheTargetSeason:
		if p.targets.Seasons == nil {
			return false, errors.New("missing season updater")
		}
		return p.targets.Seasons.UpdateArtworkIfSourceMatches(ctx, job.TargetContentID, job.ImageType, job.SourcePath, cachedPath, thumbhash)
	case ImageCacheTargetSeasonLocalization:
		if p.targets.SeasonLocalizations == nil {
			return false, errors.New("missing season localization updater")
		}
		return p.targets.SeasonLocalizations.UpdateArtworkIfSourceMatches(ctx, job.TargetContentID, job.TargetLanguage, job.SourcePath, cachedPath, thumbhash)
	case ImageCacheTargetEpisode:
		if p.targets.Episodes == nil {
			return false, errors.New("missing episode updater")
		}
		return p.targets.Episodes.UpdateStillIfSourceMatches(ctx, job.TargetContentID, job.SourcePath, cachedPath, thumbhash)
	case ImageCacheTargetPerson:
		if p.targets.People == nil {
			return false, errors.New("missing person updater")
		}
		personID, parseErr := strconv.ParseInt(job.TargetContentID, 10, 64)
		if parseErr != nil {
			return false, fmt.Errorf("invalid person image cache target %q: %w", job.TargetContentID, parseErr)
		}
		return p.targets.People.UpdatePhotoIfSourceMatches(ctx, personID, job.SourcePath, cachedPath, thumbhash)
	default:
		return false, fmt.Errorf("unknown image cache target type %q", job.TargetType)
	}
}

// fetchLocalSource reads a local sidecar image (file:// source) for
// cacheSource, which pushes it to S3 under a content-hashed local/ key. The
// file is confined to the owning library's roots by a lexical check on the
// logical path followed by a symlink-resolving re-check (both path and roots
// are resolved, so scanner-recorded logical paths under symlinked roots stay
// valid while an intermediate directory symlink escaping a root is
// rejected), then read through an opened handle with fstat re-checks.
func (p *ImageCacheProcessor) fetchLocalSource(ctx context.Context, job *models.MetadataImageCacheJob, imageType ImageType) (imageCacheSource, *imageCacheProcessResult) {
	ended := func(outcome string) (imageCacheSource, *imageCacheProcessResult) {
		return imageCacheSource{}, &imageCacheProcessResult{outcome: outcome}
	}
	byteCacher, ok := p.cacher.(ImageByteCacher)
	if !ok {
		p.markFailed(ctx, job, "image cacher does not support local artwork")
		return ended("failed")
	}
	if p.libraryRoots == nil {
		p.markFailed(ctx, job, "missing library root resolver for local artwork")
		return ended("failed")
	}

	// The source carries a size+mtime fingerprint that only exists to change
	// the source path when the file is replaced; confinement and the read use
	// the bare path.
	localPath, _ := localImageSourceFilePath(job.SourcePath)
	rootsContentID := firstNonEmpty(job.SeriesID, job.TargetContentID)
	roots, err := p.libraryRoots.LibraryRootsForContent(ctx, rootsContentID)
	if err != nil {
		p.markFailed(ctx, job, fmt.Sprintf("resolving library roots: %v", err))
		return ended("failed")
	}
	if !localImagePathWithinRoots(localPath, roots) {
		p.markFailed(ctx, job, localImageOutsideRootsError(localPath).Error())
		return ended("failed")
	}
	// readConfinedLocalImage re-confines the path through symlinks and reads it
	// through an opened library root. A failure there first asks whether this
	// server has the file's storage mounted at all; when it does not, the job
	// waits for one that does (deferLocalJobWithoutStorage).
	data, err := readLocalImageOfTitle(ctx, p.libraryRoots, rootsContentID, localPath, roots)
	if err != nil {
		if ctx.Err() == nil && p.deferLocalJobWithoutStorage(ctx, job, localPath, roots) {
			return ended(imageCacheOutcomeDeferred)
		}
		p.markFailed(ctx, job, err.Error())
		return ended("failed")
	}

	digest := sha256.Sum256(data)
	discriminator := hex.EncodeToString(digest[:4])
	if job.TargetType == ImageCacheTargetItemBackdrop {
		// An item's backdrops share its key folder, and two sidecars can hold
		// the same bytes. A hash of the sidecar's own path keeps each file's
		// key apart from the primary's and every other file's, so each copy is
		// replaced and retired on its own, even after rows shift. A backdrop
		// that moves to another row keeps its key.
		pathDigest := sha256.Sum256([]byte(localPath))
		discriminator += "-" + hex.EncodeToString(pathDigest[:4])
	}
	return imageCacheSource{
		req: CacheImageRequest{
			SourceURL:        job.SourcePath,
			ProviderID:       imageCacheLocalProviderID,
			ContentType:      job.ContentType,
			ContentID:        job.ProviderContentID,
			ImageType:        imageType,
			SeasonNumber:     job.SeasonNumber,
			EpisodeNumber:    job.EpisodeNumber,
			Language:         job.TargetLanguage,
			KeyDiscriminator: discriminator,
		},
		data:       data,
		byteCacher: byteCacher,
	}, nil
}

func readConfinedLocalImageContext(ctx context.Context, localPath string, roots []string) ([]byte, error) {
	if !localImagePathWithinRoots(localPath, roots) {
		return nil, localImageOutsideRootsError(localPath)
	}
	// Open every library root before resolving anything. All reads go through
	// one of these handles, so a root or an intermediate directory replaced
	// after this point cannot redirect the read outside the library.
	opened := openLibraryRoots(roots)
	defer closeLibraryRoots(opened)
	// The lexical check above cannot see through symlinks. Resolve the path and
	// roots and re-confine so an intermediate directory symlink planted inside a
	// root (e.g. a link pointing out of the library) cannot pull an out-of-root
	// file into the cache. EvalSymlinks resolves both sides, so a legitimately
	// symlinked root still matches. A not-yet-existent path (ErrNotExist) is the
	// stable "missing" failure.
	resolvedPath, resolvedRoot, err := localImagePathResolvedWithinRoots(localPath, roots)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("local image missing: %s", localPath)
	}
	if errors.Is(err, errLocalImageOutsideRoots) {
		return nil, fmt.Errorf("%w: %w", localImageOutsideRootsError(localPath), errLocalImageEscapedRoots)
	}
	if err != nil {
		return nil, localImageOutsideRootsError(localPath)
	}
	// The resolved root must be one of the directories opened above; a root
	// replaced in between resolves somewhere else and is refused.
	root, err := openedLibraryRootFor(opened, resolvedRoot)
	if err != nil {
		// A root that could not be opened or stat'ed is a read failure, not a
		// path outside the library: keep it off the stable-failure texts so a
		// transient error (EMFILE, EIO, a mount hiccup) is retried normally.
		if errors.Is(err, errLocalImageRootChanged) {
			return nil, err
		}
		if errors.Is(err, fs.ErrPermission) {
			return nil, fmt.Errorf("local image forbidden: %s", localPath)
		}
		return nil, fmt.Errorf("local image read failed: library root: %w", err)
	}
	rel, relErr := filepath.Rel(resolvedRoot, resolvedPath)
	if root == nil || relErr != nil || !filepath.IsLocal(rel) {
		return nil, localImageOutsideRootsError(localPath)
	}
	return readLocalImageFileContext(ctx, localPath, root, rel)
}

// errLocalImageEscapedRoots marks an outside-roots failure for a path that is
// inside a library root as written but leads out of every root through a
// symlink, such as a per-title folder linked into another tree.
var errLocalImageEscapedRoots = errors.New("a symlink leads out of the library roots")

// catalogedFileLister lists the files the scanner cataloged for a title.
// The image cache processor's LibraryRootResolver may implement it to let
// local artwork through a title folder that is a symlink out of the library;
// *catalog.FolderRepository does.
type catalogedFileLister interface {
	// CatalogedFilesUnder returns up to limit present media file paths of
	// contentID (a title, or a series for its episodes' files) under dir
	// that sort after after, in path order, as the scanner recorded them.
	CatalogedFilesUnder(ctx context.Context, contentID, dir, after string, limit int) ([]string, error)
}

// catalogedFilePageSize is how many cataloged files are listed at a time
// while looking for one that vouches for a folder. Usually the first one is
// enough.
const catalogedFilePageSize = 32

// readLocalImageOfTitle reads a local image of contentID under roots with
// readConfinedLocalImage. When the image's folder leads out of the roots
// through a symlink and resolver can list cataloged files, it gets one more
// chance through readCatalogedLocalImage.
func readLocalImageOfTitle(ctx context.Context, resolver LibraryRootResolver, contentID, localPath string, roots []string) ([]byte, error) {
	data, err := readConfinedLocalImageContext(ctx, localPath, roots)
	if !errors.Is(err, errLocalImageEscapedRoots) {
		return data, err
	}
	lister, ok := resolver.(catalogedFileLister)
	if !ok || contentID == "" {
		return nil, err
	}
	return readCatalogedLocalImage(ctx, lister, contentID, localPath, roots, err)
}

// readCatalogedLocalImage reads a local image whose folder leads out of the
// library roots through a symlink, as a per-title folder linked into another
// tree does. The scanner follows those links and catalogs the videos behind
// them, so the image is trusted when a folder it sits in, below the library
// root, also holds a file the scanner cataloged for the same title. That
// folder is opened as a root, the cataloged file must be the same file
// reached through it, and the image is read through it with the usual leaf
// checks. Anything else keeps the outside-roots failure, escaped, unless
// checking ran into an I/O error, or a cataloged file that differed from its
// cataloged self only by identity (errLocalImageCatalogedChanged); either is
// reported as a read failure so the job is retried as usual rather than
// parked.
func readCatalogedLocalImage(ctx context.Context, lister catalogedFileLister, contentID, localPath string, roots []string, escaped error) ([]byte, error) {
	libraryRoot := ""
	for _, root := range roots {
		root = filepath.Clean(strings.TrimSpace(root))
		if localImagePathWithinRoots(localPath, []string{root}) && len(root) > len(libraryRoot) {
			libraryRoot = root
		}
	}
	if libraryRoot == "" {
		return nil, escaped
	}
	// ioErr is the first failure that says nothing about where the image is,
	// such as a mount that stopped answering.
	var ioErr, changed error
	noteIOErr := func(err error) {
		if localFileIOError(err) {
			ioErr = cmp.Or(ioErr, err)
		}
		if errors.Is(err, errLocalImageCatalogedChanged) {
			changed = err
		}
	}
	untrusted := func() error {
		if ioErr != nil {
			return fmt.Errorf("local image read failed: checking cataloged files: %w", ioErr)
		}
		// A file that differed only by identity may be vouched for by a
		// later page or folder, so it is told only when none was.
		return cmp.Or(changed, escaped)
	}
	resolvedImageDir, err := fspath.EvalSymlinks(filepath.Dir(localPath))
	if err != nil {
		noteIOErr(err)
		return nil, untrusted()
	}
	for dir := filepath.Dir(localPath); dir != libraryRoot && localImagePathWithinRoots(dir, []string{libraryRoot}); dir = filepath.Dir(dir) {
		// Only a folder the image physically sits in can vouch for it: one
		// above the link that leads out holds the image only through that
		// link.
		resolvedDir, err := fspath.EvalSymlinks(dir)
		if err != nil {
			noteIOErr(err)
			continue
		}
		if !localImagePathWithinRoots(resolvedImageDir, []string{resolvedDir}) {
			continue
		}
		// Every cataloged file is tried, a page at a time, so the answer
		// does not depend on which files happen to be listed first.
		for after := ""; ; {
			files, err := lister.CatalogedFilesUnder(ctx, contentID, dir, after, catalogedFilePageSize)
			if err != nil {
				return nil, fmt.Errorf("local image read failed: listing cataloged files: %w", err)
			}
			if len(files) == 0 {
				break
			}
			data, trusted, err := readLocalImageBesideCatalogedFile(ctx, localPath, dir, resolvedDir, resolvedImageDir, files)
			if trusted {
				return data, err
			}
			noteIOErr(err)
			if len(files) < catalogedFilePageSize {
				break
			}
			after = files[len(files)-1]
		}
	}
	return nil, untrusted()
}

// localFileIOError reports whether err is the operating system failing a
// call on storage, such as a share that stopped answering, rather than a path
// that is missing, forbidden, refused for leaving an opened folder, or no
// longer shaped as cataloged (a file where a folder was, a link loop, a name
// too long).
func localFileIOError(err error) bool {
	var errno syscall.Errno
	if !errors.As(err, &errno) || errors.Is(err, fs.ErrNotExist) || errors.Is(err, fs.ErrPermission) {
		return false
	}
	switch errno {
	case syscall.ENOTDIR, syscall.ELOOP, syscall.ENAMETOOLONG:
		return false
	}
	return true
}

// readLocalImageBesideCatalogedFile opens dir, which resolves to
// resolvedDir, as a root and reads localPath through it when one of files,
// cataloged paths under dir, is the same file inside the root as at its
// cataloged path. The image's path inside the root comes from its resolved
// path, as in readConfinedLocalImage, so a link inside the folder that stays
// in it, absolute or not, doesn't stop the read. trusted reports whether a
// file vouched for the folder; when none did, err is a storage failure met
// while checking, or errLocalImageCatalogedChanged when a file differed from
// its cataloged self only by identity.
func readLocalImageBesideCatalogedFile(ctx context.Context, localPath, dir, resolvedDir, resolvedImageDir string, files []string) (data []byte, trusted bool, err error) {
	imageRel, err := filepath.Rel(resolvedDir, filepath.Join(resolvedImageDir, filepath.Base(localPath)))
	if err != nil || !filepath.IsLocal(imageRel) {
		return nil, false, nil
	}
	root, err := os.OpenRoot(fspath.Decode(dir))
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = root.Close() }()
	var ioErr, changed error
	noteIOErr := func(err error) {
		if localFileIOError(err) {
			ioErr = cmp.Or(ioErr, err)
		}
	}
	for _, file := range files {
		rel, err := filepath.Rel(dir, file)
		if err != nil || !filepath.IsLocal(rel) {
			continue
		}
		// A cataloged file behind a link out of the folder is no proof, and
		// the link's target, which may be a stalled mount, is never touched.
		rel, inFolder, err := pathInsideFolder(resolvedDir, rel)
		if !inFolder {
			noteIOErr(err)
			continue
		}
		inside, err := root.Stat(fspath.Decode(rel))
		if err != nil {
			noteIOErr(err)
			continue
		}
		cataloged, err := fspath.Stat(file)
		if err != nil {
			noteIOErr(err)
			continue
		}
		if !sameLocalFolder(inside, cataloged) {
			// Two regular files of one size and time that differ only by
			// identity are one file the file system numbered twice, or one
			// replaced under the check. Either way it is not an answer about
			// the path, so it is not an escape.
			if inside.Mode().IsRegular() && cataloged.Mode().IsRegular() &&
				inside.Size() == cataloged.Size() && inside.ModTime().Equal(cataloged.ModTime()) {
				changed = errLocalImageCatalogedChanged
			}
			continue
		}
		data, err := readLocalImageFileContext(ctx, localPath, root, imageRel)
		return data, true, err
	}
	return nil, false, cmp.Or(ioErr, changed)
}

// maxFolderLinks bounds how many symlinks pathInsideFolder follows, so a
// loop ends.
const maxFolderLinks = 40

// pathInsideFolder resolves rel, a path under the folder at resolvedDir (a
// path with no symlinks), one component at a time without leaving the folder.
// A symlink is read, not followed: its target, absolute or relative, must lie
// inside the folder, and resolution carries on from there. A ".." steps back
// from the link-free path resolved so far, as the kernel does after following
// a link, and never above the folder. It returns the link-free path relative
// to resolvedDir, or inFolder false when a link leads out of the folder, a
// component is missing, or links loop; err is a failure met on the way. Only
// paths inside the folder are ever looked at.
func pathInsideFolder(resolvedDir, rel string) (resolved string, inFolder bool, err error) {
	sep := string(filepath.Separator)
	pending := strings.Split(filepath.Clean(rel), sep)
	links := 0
	for len(pending) > 0 {
		part := pending[0]
		pending = pending[1:]
		if part == "" || part == "." {
			continue
		}
		if part == ".." {
			if resolved == "" {
				return "", false, nil
			}
			if resolved = filepath.Dir(resolved); resolved == "." {
				resolved = ""
			}
			continue
		}
		next := filepath.Join(resolved, part)
		full := filepath.Join(resolvedDir, next)
		info, err := fspath.Lstat(full)
		if err != nil {
			return "", false, err
		}
		if info.Mode()&fs.ModeSymlink == 0 {
			resolved = next
			continue
		}
		if links++; links > maxFolderLinks {
			return "", false, nil
		}
		target, err := fspath.Readlink(full)
		if err != nil {
			return "", false, err
		}
		// A relative target carries on from the link's folder, resolved so
		// far; an absolute one from the folder's root, which it must name
		// as written. Its components are not cleaned, so a ".." after a link
		// in it applies to where that link leads.
		if filepath.IsAbs(target) {
			prefix := strings.TrimSuffix(resolvedDir, sep) + sep
			if target != resolvedDir && !strings.HasPrefix(target, prefix) {
				return "", false, nil
			}
			target = strings.TrimPrefix(strings.TrimPrefix(target, resolvedDir), sep)
			resolved = ""
		}
		pending = append(strings.Split(target, sep), pending...)
	}
	return resolved, resolved != "", nil
}

// openedLibraryRoot is a library root opened before the image path is
// resolved, or the error that kept it from opening.
type openedLibraryRoot struct {
	path   string
	handle *os.Root
	err    error
}

// openLibraryRoots opens each library root that exists as an os.Root. A root
// that exists but fails to open keeps its error.
func openLibraryRoots(roots []string) []openedLibraryRoot {
	opened := make([]openedLibraryRoot, 0, len(roots))
	for _, root := range roots {
		root = filepath.Clean(strings.TrimSpace(root))
		if root == "" || root == "." || !filepath.IsAbs(root) {
			continue
		}
		handle, err := os.OpenRoot(root)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		opened = append(opened, openedLibraryRoot{path: root, handle: handle, err: err})
	}
	return opened
}

func closeLibraryRoots(opened []openedLibraryRoot) {
	for _, root := range opened {
		if root.handle != nil {
			_ = root.handle.Close()
		}
	}
}

// openedLibraryRootFor returns the opened root that is the same directory as
// resolvedRoot. It returns nil and no error when no opened root is that
// directory, which means the path left the library. An error means the
// matching root failed to open, or a directory could not be stat'ed, so
// nothing is known about confinement.
//
// A root that was opened but is not the directory at resolvedRoot, though its
// own path still resolves there, has changed under the read: the error is
// errLocalImageRootChanged, which a retry outlives. A file system that
// renumbers inodes looks like that, and so does a real swap, which the retry
// tells apart.
func openedLibraryRootFor(opened []openedLibraryRoot, resolvedRoot string) (*os.Root, error) {
	current, err := fspath.Stat(resolvedRoot)
	if err != nil {
		return nil, err
	}
	var failure error
	for _, root := range opened {
		if root.handle == nil {
			if info, err := fspath.Stat(root.path); err == nil && sameLocalFolder(info, current) && failure == nil {
				failure = root.err
			}
			continue
		}
		info, err := root.handle.Stat(".")
		if err != nil {
			failure = cmp.Or(failure, err)
			continue
		}
		if sameLocalFolder(info, current) {
			return root.handle, nil
		}
	}
	if failure != nil {
		return nil, failure
	}
	for _, root := range opened {
		if root.handle == nil {
			continue
		}
		if resolved, err := fspath.EvalSymlinks(root.path); err == nil && resolved == resolvedRoot {
			return nil, errLocalImageRootChanged
		}
	}
	return nil, nil
}

// sameLocalFolder is fspath.SameFile; a test replaces it to stand in for a file
// system that renumbers inodes, which no local file system does on demand.
var sameLocalFolder = fspath.SameFile

var (
	// errLocalImageRootChanged and errLocalImageCatalogedChanged are the
	// transient failures of the two folder checks when a directory or file
	// differs from the one opened or cataloged only by its identity. Neither
	// text is one isStableProviderImageFailure parks.
	errLocalImageRootChanged      = errors.New("local image read failed: library root changed while it was opened")
	errLocalImageCatalogedChanged = errors.New("local image read failed: cataloged file changed while it was checked")
)

// errLocalImageOutsideRoots is returned by localImagePathResolvedWithinRoots
// when a fully symlink-resolved path escapes every resolved library root.
var errLocalImageOutsideRoots = errors.New("local image path outside library roots")

// localImageOutsideRootsError is the stable failure text for a path outside
// the library roots, which isStableProviderImageFailure matches.
func localImageOutsideRootsError(path string) error {
	return errors.New(errLocalImageOutsideRoots.Error() + ": " + path)
}

// localImagePathResolvedWithinRoots resolves symlinks on both the path and the
// library roots and returns the real path and the real root containing it.
// This closes the gap the lexical check leaves open — an intermediate directory
// symlink planted inside a root that points outside it. Resolving both sides
// keeps a legitimately symlinked root valid. A path that does not exist yet
// surfaces as fs.ErrNotExist for the caller to treat as a stable "missing"
// failure via the reader; any other resolution failure fails closed.
func localImagePathResolvedWithinRoots(path string, roots []string) (string, string, error) {
	resolvedPath, err := fspath.EvalSymlinks(path)
	if err != nil {
		return "", "", err
	}
	for _, root := range roots {
		resolvedRoot, err := fspath.EvalSymlinks(strings.TrimSpace(root))
		if err != nil {
			continue
		}
		if localImagePathWithinRoots(resolvedPath, []string{resolvedRoot}) {
			return resolvedPath, resolvedRoot, nil
		}
	}
	return "", "", errLocalImageOutsideRoots
}

// localImagePathWithinRoots confines path (already cleaned, logical) to the
// given library roots with a separator-aware lexical prefix check.
func localImagePathWithinRoots(path string, roots []string) bool {
	if !filepath.IsAbs(path) {
		return false
	}
	for _, root := range roots {
		root = filepath.Clean(strings.TrimSpace(root))
		if root == "" || root == "." || !filepath.IsAbs(root) {
			continue
		}
		if path == root {
			return true
		}
		prefix := root
		if prefix != string(filepath.Separator) {
			prefix += string(filepath.Separator)
		}
		if strings.HasPrefix(path, prefix) {
			return true
		}
	}
	return false
}

// testHookBeforeLocalImageOpen lets a test change a file between readLocalImageFile's
// Lstat and its open. It is nil outside tests.
var testHookBeforeLocalImageOpen func(path string)

// errLocalImageChanged is the transient failure for a leaf whose type, size or
// modification time is not what Lstat saw: it is not one of the texts
// isStableProviderImageFailure parks, so the job retries.
func errLocalImageChanged(path string) error {
	return fmt.Errorf("local image read failed: file changed while it was opened: %s", path)
}

func readLocalImageFileContext(ctx context.Context, path string, root *os.Root, rel string) ([]byte, error) {
	classify := func(err error) error {
		switch {
		case errors.Is(err, fs.ErrNotExist):
			return fmt.Errorf("local image missing: %s", path)
		case errors.Is(err, fs.ErrPermission):
			return fmt.Errorf("local image forbidden: %s", path)
		default:
			return fmt.Errorf("local image read failed: %w", err)
		}
	}
	info, err := fspath.Lstat(path)
	if err != nil {
		return nil, classify(err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("local image is not a regular file: %s", path)
	}
	if info.Size() > MaxArtworkSourceBytes {
		return nil, fmt.Errorf("local image exceeds %d byte limit: %s", MaxArtworkSourceBytes, path)
	}
	// Open through the root handle: it refuses any path that leaves the root,
	// including through a directory swapped for a symlink after resolution,
	// so confinement holds at the open itself.
	if testHookBeforeLocalImageOpen != nil {
		testHookBeforeLocalImageOpen(path)
	}
	file, err := root.OpenFile(fspath.Decode(rel), os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, classify(err)
	}
	defer func() { _ = file.Close() }()
	stat, err := file.Stat()
	if err != nil {
		return nil, classify(err)
	}
	// Reject unless the opened handle is a regular file of the size and time
	// the Lstat above saw. That detects a change of file type, size or
	// modification time between the two; it does not prove the handle is the
	// file Lstat saw, and a replacement of the same size and time passes. The
	// Lstat said regular, so any other handle means the leaf changed.
	if !stat.Mode().IsRegular() || stat.Size() != info.Size() || !stat.ModTime().Equal(info.ModTime()) {
		return nil, errLocalImageChanged(path)
	}
	if stat.Size() > MaxArtworkSourceBytes {
		return nil, fmt.Errorf("local image exceeds %d byte limit: %s", MaxArtworkSourceBytes, path)
	}
	if reserve := ArtworkByteReservation(ctx); reserve != nil && stat.Size() > 0 {
		if err := reserve(ctx, stat.Size()); err != nil {
			return nil, fmt.Errorf("reserve local image budget: %w", err)
		}
	}
	// Read directly into a single stat.Size()+1 buffer so a local file never
	// allocates a second copy via io.ReadAll and any growth past stat.Size()
	// fails as a retryable change instead of exceeding its atomic reservation.
	data, exceeded, err := ReadBoundedSize(file, stat.Size())
	if err != nil {
		return nil, classify(err)
	}
	if exceeded {
		return nil, errLocalImageChanged(path)
	}
	if len(data) > MaxArtworkSourceBytes {
		return nil, fmt.Errorf("local image exceeds %d byte limit: %s", MaxArtworkSourceBytes, path)
	}
	if len(data) == 0 {
		return nil, fmt.Errorf("local image read failed: empty file %s", path)
	}
	return data, nil
}

func imageCacheJobImageType(value string) (ImageType, error) {
	switch value {
	case ImageCacheImagePoster:
		return ImagePoster, nil
	case ImageCacheImageBackdrop:
		return ImageBackdrop, nil
	case ImageCacheImageLogo:
		return ImageLogo, nil
	case ImageCacheImageStill:
		return ImageStill, nil
	case ImageCacheImageProfile:
		return ImageProfile, nil
	case ImageCacheImageBanner:
		return ImageBanner, nil
	case ImageCacheImageThumb:
		return ImageThumb, nil
	case ImageCacheImageClearArt:
		return ImageClearArt, nil
	case ImageCacheImageDisc:
		return ImageDisc, nil
	default:
		return ImagePoster, fmt.Errorf("unknown metadata image cache image type %q", value)
	}
}

// latestImageCacheJobStart is the latest time a job of a page whose claim
// began at claimStarted can start and still finish, within
// ImageCacheJobTimeout and the time kept for storing, before its lease runs
// out. The lease starts during the claim, so counting from the claim's start on
// this server's clock keeps the job inside it without comparing that clock with
// the database's locked_at.
func latestImageCacheJobStart(claimStarted time.Time) time.Time {
	return claimStarted.Add(ImageCacheLeaseDuration - ImageCacheJobTimeout - imageCacheStoreReserve)
}

const (
	// imageCacheStorageFullError is the last_error of a job waiting for the
	// artwork store to have room. It stays the same from one attempt to the
	// next, so a repeat deferral takes the longer delay.
	imageCacheStorageFullError = "artwork storage is full; waiting for free space"
	// imageCacheStorageFullRetry and imageCacheStorageFullRepeatRetry space
	// a job's attempts while the store is full. Waiting costs no attempt, so
	// cached artwork resumes within the hour once space is freed.
	imageCacheStorageFullRetry       = 10 * time.Minute
	imageCacheStorageFullRepeatRetry = time.Hour
	// imageCacheStorageFullPause is how long after a full-store write the
	// processor defers jobs without downloading or decoding their images.
	imageCacheStorageFullPause = time.Minute
	// imageCacheStoragePendingRetry is short because a restart ends the wait,
	// and few jobs meet it: later ones are not claimed at all (storageHeld).
	imageCacheStoragePendingRetry = time.Minute
	// imageCacheStorageDownAfter is how many images in a row the store must
	// fail to answer for before background work pauses. A provider that fails
	// now and then stores others in between and is not paused for.
	imageCacheStorageDownAfter = 3
	// imageCacheStorageDownPause is how long background work stops then. The
	// next scheduled drain tries one job.
	imageCacheStorageDownPause = 30 * time.Second
	// imageCacheStorageDownRetry and imageCacheStorageDownRepeatRetry space
	// the attempts of a job that met the failure. They bound how long its
	// artwork waits once the store is back, and keep an image the store always
	// fails on from holding up the others.
	imageCacheStorageDownRetry       = 2 * time.Minute
	imageCacheStorageDownRepeatRetry = 10 * time.Minute
	// imageCacheStorageStall is the least time a job has for storing its image,
	// and how long storage must have had the image for a deadline that passes
	// there to say that it does not answer.
	imageCacheStorageStall = 30 * time.Second
	// imageCacheStoreReserve is how far past its deadline a job may run within
	// its lease: waiting for a store worker, storing, and the two writes that
	// finish it (terminalJobContext).
	imageCacheStoreReserve = 2*imageCacheStorageStall + 30*time.Second
)

// errArtworkStorageDown is the last_error of a job whose image could not be
// stored because the artwork store did not answer, and ends a manual backfill
// that meets the same.
var errArtworkStorageDown = errors.New("artwork storage is not available; waiting for it")

// imageCacheStorageWaits are the last_error texts of jobs waiting for the
// artwork store.
var imageCacheStorageWaits = []string{imageCacheStorageFullError, errArtworkStorageDown.Error()}

// errArtworkStorageBusy marks a job whose time ran out behind other images that
// storage had. The job waits like one that storage did not answer, but says
// nothing about storage itself.
var errArtworkStorageBusy = errors.New("artwork storage had no time for the image")

// storeDeadline is when storing an image that is encoded now must be done:
// deadline, its job's, or imageCacheStorageStall from now when that is later.
func storeDeadline(deadline time.Time) time.Time {
	if least := time.Now().Add(imageCacheStorageStall); least.After(deadline) {
		return least
	}
	return deadline
}

// storageWaitError is err from storing an image, marked when its deadline
// (storeDeadline) passed. waited is how long storage had the image itself.
func storageWaitError(err error, waited time.Duration) error {
	switch {
	case !errors.Is(err, context.DeadlineExceeded):
		return err
	case waited < imageCacheStorageStall:
		return fmt.Errorf("%w: %w", errArtworkStorageBusy, err)
	default:
		return fmt.Errorf("%w: %w", errArtworkStorageDown, err)
	}
}

// storageDown reports whether err is the artwork store not answering: it cannot
// be reached, stalls, fails or is rate limiting. That says nothing about the
// image, so the job waits without losing an attempt, and background work pauses
// once it keeps happening. Without this, an outage downloads and encodes every
// queued image again for each of its attempts, then parks them all for
// imageCacheFailedCooldown.
func (p *ImageCacheProcessor) storageDown(ctx context.Context, job *models.MetadataImageCacheJob, err error) bool {
	busy := errors.Is(err, errArtworkStorageBusy)
	if !busy && !blobstore.Unavailable(err) && !errors.Is(err, errArtworkStorageDown) {
		return false
	}
	if !busy && p.outage.failed() {
		p.logger.WarnContext(ctx, "metadata image cache: artwork storage is not available, pausing artwork", "error", err)
	}
	return p.deferForStorage(ctx, job, errArtworkStorageDown.Error(), imageCacheStorageDownRetry, imageCacheStorageDownRepeatRetry)
}

// deferForStorageDown puts back a job claimed before the pause, untried. The
// reason tells a manual refresh that its artwork still waits.
func (p *ImageCacheProcessor) deferForStorageDown(ctx context.Context, job *models.MetadataImageCacheJob) bool {
	return p.deferForStorage(ctx, job, errArtworkStorageDown.Error(), imageCacheStorageDownPause, imageCacheStorageDownPause)
}

// storageRecentlyDown reports whether background work pauses because the store
// does not answer.
func (p *ImageCacheProcessor) storageRecentlyDown() bool { return p.outage.paused() }

// storageOutage follows whether the artwork store answers. Several images in a
// row that it did not answer for begin an outage: background work stops for
// imageCacheStorageDownPause after each, then a page is one job, until the
// store takes an image.
type storageOutage struct {
	mu       sync.Mutex
	failures int
	last     time.Time // of the latest failure, zero outside an outage
}

// failed records an image the store did not answer for, and reports whether an
// outage began with it.
func (o *storageOutage) failed() (began bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.failures++
	if o.failures < imageCacheStorageDownAfter {
		return false
	}
	began = o.last.IsZero()
	o.last = time.Now()
	return began
}

func (o *storageOutage) over() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.failures, o.last = 0, time.Time{}
}

// explain marks err, the deadline of a job no encoder got to, when the store
// does not answer: encoders then wait to hand over what they have made, and the
// jobs behind them run out of time.
func (o *storageOutage) explain(err error) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.failures == 0 {
		return err
	}
	return storageWaitError(err, 0)
}

func (o *storageOutage) paused() bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	return !o.last.IsZero() && time.Since(o.last) < imageCacheStorageDownPause
}

// unsettled reports an outage no image has ended yet.
func (o *storageOutage) unsettled() bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	return !o.last.IsZero()
}

// storageFull reports whether err is the artwork store refusing a write for
// lack of space (a local store at its free-space reserve, or a disk that
// filled anyway). It then defers the job and reports whether that worked; a
// job it could not defer is marked failed as usual by the caller.
func (p *ImageCacheProcessor) storageFull(ctx context.Context, job *models.MetadataImageCacheJob, err error) bool {
	if !errors.Is(err, syscall.ENOSPC) {
		return false
	}
	now := time.Now()
	p.storageFullAt.Store(&now)
	return p.deferForFullStorage(ctx, job)
}

// storageRecentlyFull reports whether a write found the store full within
// imageCacheStorageFullPause.
func (p *ImageCacheProcessor) storageRecentlyFull() bool {
	at := p.storageFullAt.Load()
	return at != nil && time.Since(*at) < imageCacheStorageFullPause
}

// deferForFullStorage puts a claimed job back in the queue without counting
// an attempt. Failing it instead would spend every queued job's attempts
// within hours and park the whole queue for imageCacheFailedCooldown, so
// artwork would stay missing for a week after an admin freed space.
func (p *ImageCacheProcessor) deferForFullStorage(ctx context.Context, job *models.MetadataImageCacheJob) bool {
	return p.deferForStorage(ctx, job, imageCacheStorageFullError, imageCacheStorageFullRetry, imageCacheStorageFullRepeatRetry)
}

// deferForPendingStorage defers a job whose write met a storage change saved
// since the job was claimed. It reports whether it did.
func (p *ImageCacheProcessor) deferForPendingStorage(ctx context.Context, job *models.MetadataImageCacheJob, err error) bool {
	if !blobstore.NeedsRestart(err) {
		return false
	}
	return p.deferForStorage(ctx, job, blobstore.ErrLocationPending.Error(), imageCacheStoragePendingRetry, imageCacheStoragePendingRetry)
}

func (p *ImageCacheProcessor) deferForStorage(ctx context.Context, job *models.MetadataImageCacheJob, reason string, delay, repeatDelay time.Duration) bool {
	deferrer, ok := p.jobs.(imageCacheJobDeferrer)
	if !ok {
		return false
	}
	writeCtx, cancel := terminalJobContext(ctx)
	defer cancel()
	if err := deferrer.DeferClaimed(writeCtx, job.ID, job.LockedBy, reason, delay, repeatDelay); err != nil {
		p.logger.WarnContext(ctx, "metadata image cache: failed to defer job for artwork storage", "job_id", job.ID, "reason", reason, "error", err)
		return false
	}
	return true
}
