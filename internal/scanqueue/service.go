package scanqueue

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/Silo-Server/silo-server/internal/workmetrics"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/database/workpoll"
	evt "github.com/Silo-Server/silo-server/internal/events"
	"github.com/Silo-Server/silo-server/internal/libraryingest"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/scanbatch"
	"github.com/Silo-Server/silo-server/internal/scanner"
	"github.com/Silo-Server/silo-server/internal/scantrigger"
)

const scanRunUnknown = "unknown"

const (
	defaultPollInterval        = 2 * time.Second
	defaultMaxIdlePollInterval = 10 * time.Second
	defaultHeartbeatInterval   = 10 * time.Second
	defaultStaleCheckInterval  = 30 * time.Second
	defaultStaleAfter          = 2 * time.Minute
	// defaultProgressInterval is how often a running scan stores its progress. A
	// scan of one folder passes all its phases in a fraction of it.
	defaultProgressInterval = time.Second
)

type folderLoader interface {
	GetByID(ctx context.Context, id int) (*models.MediaFolder, error)
}

type libraryIngester interface {
	IngestFolder(ctx context.Context, folder *models.MediaFolder) (*libraryingest.Result, error)
	IngestSubtree(ctx context.Context, folder *models.MediaFolder, subtreePath string) (*libraryingest.Result, error)
	IngestFile(ctx context.Context, folder *models.MediaFolder, filePath string) (*libraryingest.Result, error)
}

type Service struct {
	repo                   *Repository
	folders                folderLoader
	ingester               libraryIngester
	eventsHub              *evt.Hub
	appCtx                 context.Context
	maxConcurrentLibraries int
	maxConcurrentScoped    int
	pollInterval           time.Duration
	maxIdlePollInterval    time.Duration
	heartbeatInterval      time.Duration
	progressInterval       time.Duration
	staleCheckInterval     time.Duration
	staleAfter             time.Duration
	wake                   chan struct{}
	queued                 workpoll.Signal // accepted runs to dispatch
	active                 workpoll.Signal // runs to recover if their server dies
	stop                   chan struct{}
	stopOnce               sync.Once
	runningMu              sync.Mutex
	runningCancels         map[string]runningCancel
}

type runningCancel struct {
	libraryID int
	cancel    context.CancelFunc
}

func NewService(
	repo *Repository,
	folders folderLoader,
	ingester libraryIngester,
	eventsHub *evt.Hub,
	appCtx context.Context,
	maxConcurrentLibraries int,
	maxConcurrentScoped int,
) *Service {
	if maxConcurrentLibraries < 1 {
		maxConcurrentLibraries = 1
	}
	if maxConcurrentScoped < 1 {
		maxConcurrentScoped = 1
	}
	if appCtx == nil {
		appCtx = context.Background()
	}
	return &Service{
		repo:                   repo,
		folders:                folders,
		ingester:               ingester,
		eventsHub:              eventsHub,
		appCtx:                 appCtx,
		maxConcurrentLibraries: maxConcurrentLibraries,
		maxConcurrentScoped:    maxConcurrentScoped,
		pollInterval:           defaultPollInterval,
		maxIdlePollInterval:    defaultMaxIdlePollInterval,
		heartbeatInterval:      defaultHeartbeatInterval,
		progressInterval:       defaultProgressInterval,
		staleCheckInterval:     defaultStaleCheckInterval,
		staleAfter:             defaultStaleAfter,
		wake:                   make(chan struct{}, 1),
		stop:                   make(chan struct{}),
		runningCancels:         make(map[string]runningCancel),
	}
}

func (s *Service) Start(queues *workpoll.Poller) {
	if s == nil || s.repo == nil || s.folders == nil || s.ingester == nil {
		return
	}
	s.queued = queues.Watch(workpoll.Queue{
		Name:    "scan_runs_accepted",
		HasWork: `EXISTS (SELECT 1 FROM scan_runs WHERE status = 'accepted')`,
		Every:   s.maxIdlePollInterval,
	})
	s.active = queues.Watch(workpoll.Queue{
		Name:    "scan_runs_active",
		HasWork: `EXISTS (SELECT 1 FROM scan_runs WHERE status IN ('accepted', 'running'))`,
		Every:   s.staleCheckInterval,
	})

	go s.maintenanceLoop()
	go s.dispatchLoop()
}

func (s *Service) wakeDispatcher() {
	if s == nil || s.wake == nil {
		return
	}
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *Service) Stop() {
	if s == nil {
		return
	}
	s.stopOnce.Do(func() {
		close(s.stop)
	})
}

func (s *Service) EnqueueLibraryScan(ctx context.Context, folderID int, trigger string) (bool, error) {
	return s.EnqueueScan(ctx, folderID, ModeLibrary, "", trigger)
}

func (s *Service) EnqueueScan(ctx context.Context, folderID int, mode, path, trigger string) (bool, error) {
	if s == nil || s.repo == nil {
		return false, fmt.Errorf("scan queue is not configured")
	}
	run, created, err := s.repo.Create(ctx, CreateInput{
		LibraryID: folderID,
		Mode:      mode,
		Path:      path,
		Trigger:   trigger,
	})
	if err != nil {
		return false, err
	}
	if created {
		s.publish(ctx, "scan.accepted", run)
	}
	if created || (run != nil && run.Status == StatusAccepted) {
		s.wakeDispatcher()
	}
	return created, nil
}

func (s *Service) EnqueueScans(ctx context.Context, targets []scantrigger.Target) error {
	_, err := s.enqueueScans(ctx, targets, nil)
	return err
}

// EnqueueAutoscanScans enqueues targets linked to an autoscan event and
// reports, per target and in order, which run covers it and whether that run
// was created or an existing queued/running run for the same scope was reused.
func (s *Service) EnqueueAutoscanScans(ctx context.Context, targets []scantrigger.Target, eventID int64) ([]scantrigger.EnqueueOutcome, error) {
	return s.enqueueScans(ctx, targets, &eventID)
}

func (s *Service) enqueueScans(ctx context.Context, targets []scantrigger.Target, autoscanEventID *int64) ([]scantrigger.EnqueueOutcome, error) {
	if s == nil || s.repo == nil {
		return nil, fmt.Errorf("scan queue is not configured")
	}
	inputs := make([]CreateInput, 0, len(targets))
	for _, target := range targets {
		if target.Folder == nil {
			return nil, fmt.Errorf("scan queue: target is missing folder")
		}
		inputs = append(inputs, CreateInput{
			LibraryID:       target.Folder.ID,
			Mode:            target.Mode,
			Path:            target.Path,
			Trigger:         target.Trigger,
			AutoscanEventID: autoscanEventID,
		})
	}
	runs, created, err := s.repo.CreateBatch(ctx, inputs)
	if err != nil {
		return nil, err
	}
	outcomes := make([]scantrigger.EnqueueOutcome, 0, len(runs))
	shouldWake := false
	for i, run := range runs {
		outcome := scantrigger.EnqueueOutcome{Created: i < len(created) && created[i]}
		if run != nil {
			outcome.RunID = run.ID
			// coalesceIntoActive owes a running run's scope one follow-up scan
			// for queue-claimed triggers; that scan, not this run, covers it.
			outcome.FollowUp = !outcome.Created && run.Status == StatusRunning && !isDirectTrigger(targets[i].Trigger)
		}
		if outcome.Created {
			s.publish(ctx, "scan.accepted", run)
		}
		if outcome.Created || (run != nil && run.Status == StatusAccepted) {
			shouldWake = true
		}
		outcomes = append(outcomes, outcome)
	}
	if shouldWake {
		s.wakeDispatcher()
	}
	return outcomes, nil
}

func (s *Service) CancelAcceptedByLibrary(ctx context.Context, libraryID int) (int, error) {
	if s == nil || s.repo == nil {
		return 0, nil
	}
	runs, err := s.repo.CancelAcceptedByLibrary(ctx, libraryID)
	if err != nil {
		return 0, err
	}
	for _, run := range runs {
		s.publish(ctx, "scan.cancelled", run)
	}
	return len(runs), nil
}

func (s *Service) CancelByLibrary(ctx context.Context, libraryID int) (int, error) {
	if s == nil || s.repo == nil {
		return 0, nil
	}

	cancelled, err := s.CancelAcceptedByLibrary(ctx, libraryID)
	if err != nil {
		return 0, err
	}

	s.runningMu.Lock()
	for _, running := range s.runningCancels {
		if running.libraryID != libraryID || running.cancel == nil {
			continue
		}
		running.cancel()
	}
	s.runningMu.Unlock()

	activeRuns, err := s.repo.ListActive(ctx)
	if err != nil {
		return cancelled, err
	}
	for _, run := range activeRuns {
		if run == nil || run.MediaFolderID != libraryID {
			continue
		}
		_, changed, err := s.repo.MarkCancelled(ctx, run.ID)
		if err != nil {
			return cancelled, err
		}
		if changed {
			cancelled++
			if cancelledRun, err := s.repo.GetByID(ctx, run.ID); err == nil {
				s.publish(ctx, "scan.cancelled", cancelledRun)
			}
		}
	}
	return cancelled, nil
}

func (s *Service) ListActiveSnapshot(ctx context.Context, limit int) ([]evt.ScanRun, error) {
	return s.listActive(ctx, limit)
}

func (s *Service) listActive(ctx context.Context, limit int) ([]evt.ScanRun, error) {
	if s == nil || s.repo == nil {
		return []evt.ScanRun{}, nil
	}
	var (
		rows []*models.ScanRun
		err  error
	)
	if limit > 0 {
		rows, err = s.repo.ListActiveLimit(ctx, limit)
	} else {
		rows, err = s.repo.ListActive(ctx)
	}
	if err != nil {
		return nil, err
	}
	runs := make([]evt.ScanRun, 0, len(rows))
	for _, row := range rows {
		runs = append(runs, toEventRun(row))
	}
	return runs, nil
}

func (s *Service) maintenanceLoop() {
	for {
		s.requeueStale()
		select {
		case <-s.stop:
			return
		case <-s.appCtx.Done():
			return
		case <-s.active.C:
		case <-time.After(s.active.Interval):
		}
	}
}

func (s *Service) requeueStale() {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// The two recoveries are independent: a failure to abandon stale direct runs
	// must not disable requeueing of runs abandoned by a crashed queue worker.
	if failed, err := s.repo.FailStaleDirect(ctx, s.staleAfter); err != nil {
		slog.Warn("scan queue: failed to abandon stale direct runs", "error", err)
	} else if failed > 0 {
		workmetrics.Recovered("scan", int64(failed))
		slog.Info("scan queue: failed abandoned direct runs", "count", failed)
	}

	requeued, err := s.repo.RequeueStaleRunning(ctx, s.staleAfter)
	if err != nil {
		slog.Warn("scan queue: failed to requeue stale runs", "error", err)
		return
	}
	if requeued > 0 {
		workmetrics.Recovered("scan", int64(requeued))
		slog.Info("scan queue: requeued stale runs", "count", requeued)
		s.wakeDispatcher()
	}
}

// stopped reports whether Stop() has been called or the application context
// has ended. Unlike shuttingDown, it stops the dispatcher from claiming new
// runs without treating in-flight scans as a process shutdown.
func (s *Service) stopped() bool {
	if s.appCtx != nil && s.appCtx.Err() != nil {
		return true
	}
	select {
	case <-s.stop:
		return true
	default:
		return false
	}
}

// dispatchLoop replaces N concurrent polling worker loops with one dispatcher
// backed by a bounded worker semaphore. Local enqueues and worker completions
// wake it immediately, and s.queued when another server accepted a run; its own
// poll backs off while idle so an empty queue does not keep multiple PostgreSQL
// connections warm.
func (s *Service) dispatchLoop() {
	workerCap := max(1, s.maxConcurrentLibraries+s.maxConcurrentScoped)
	sem := make(chan struct{}, workerCap)

	base := s.pollInterval
	if base <= 0 {
		base = defaultPollInterval
	}
	maxIdle := max(base, s.queued.Interval)
	interval := base
	woken := true
	timer := time.NewTimer(interval)
	timer.Stop()
	defer timer.Stop()

	for !s.stopped() {
		// Wait directly for a worker slot when full; this never deadlocks even
		// if s.wake is nil and ignores unrelated enqueues while full.
		select {
		case <-s.stop:
			return
		case <-s.appCtx.Done():
			return
		case sem <- struct{}{}:
		}
		if s.stopped() {
			<-sem
			return
		}

		claimedAny := false
		holdingSlot := true
		for !s.stopped() {
			if !holdingSlot {
				select {
				case sem <- struct{}{}:
					holdingSlot = true
				default:
					break
				}
				if !holdingSlot {
					break
				}
			}

			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			run, err := s.repo.ClaimNextAccepted(ctx, s.maxConcurrentLibraries, s.maxConcurrentScoped)
			cancel()
			if err != nil {
				<-sem
				holdingSlot = false
				slog.Warn("scan queue: failed to claim run", "error", err)
				break
			}
			if run == nil {
				<-sem
				holdingSlot = false
				break
			}

			claimedAny = true
			holdingSlot = false
			go func(claimed *models.ScanRun) {
				defer func() {
					<-sem
					s.wakeDispatcher()
				}()
				s.publish(context.Background(), "scan.started", claimed)
				s.process(claimed)
			}(run)
		}
		if holdingSlot {
			<-sem
		}
		if s.stopped() {
			return
		}
		if len(sem) == cap(sem) {
			// Every slot is now busy; the top of the loop will block on sem.
			interval = base
			woken = true
			continue
		}

		if claimedAny || woken {
			interval = base
		} else {
			interval = min(interval*2, maxIdle)
		}
		woken = false
		timer.Reset(interval)
		select {
		case <-s.stop:
			return
		case <-s.appCtx.Done():
			return
		case <-s.wake:
			timer.Stop()
			interval = base
			woken = true
		case <-s.queued.C:
			timer.Stop()
		case <-timer.C:
		}
	}
}

func (s *Service) process(run *models.ScanRun) {
	if run == nil {
		return
	}

	ctx, cancel := context.WithCancel(s.appCtx)
	defer cancel()
	ctx, observation := workmetrics.Start(ctx, "scan", run.RequestedAt)
	defer workmetrics.Profile(ctx)()
	defer observation.Finish(scanRunUnknown)
	ctx = scanbatch.WithRunID(ctx, run.ID)
	s.trackRunning(run.ID, run.MediaFolderID, cancel)
	defer s.untrackRunning(run.ID)
	progressReporter := newScanProgressReporter(s, run)
	ctx = libraryingest.WithProgressReporter(ctx, progressReporter.Report)
	stopProgress := progressReporter.start()
	defer stopProgress()

	heartbeatStop := make(chan struct{})
	go s.heartbeatLoop(ctx, run, cancel, heartbeatStop)
	// The heartbeat stops before the run's terminal write, so it cannot take
	// that write for a lost claim.
	stopHeartbeat := sync.OnceFunc(func() { close(heartbeatStop) })
	defer stopHeartbeat()

	folder, err := s.folders.GetByID(ctx, run.MediaFolderID)
	switch {
	case errors.Is(err, catalog.ErrFolderNotFound):
		stopHeartbeat()
		observation.Finish(s.cancelRun(run))
		return
	case err != nil && s.shuttingDown():
		stopHeartbeat()
		observation.Finish(s.requeueRun(run))
		return
	case err != nil:
		stopHeartbeat()
		observation.Finish(s.failRun(run, fmt.Errorf("load library for scan: %w", err)))
		return
	case folder == nil || !folder.Enabled:
		stopHeartbeat()
		observation.Finish(s.cancelRun(run))
		return
	}

	var result *libraryingest.Result
	switch run.Mode {
	case ModeLibrary:
		result, err = s.ingester.IngestFolder(ctx, folder)
	case ModeSubtree:
		result, err = s.ingester.IngestSubtree(ctx, folder, run.Path)
	case ModeFile:
		result, err = s.ingester.IngestFile(scantrigger.FileScanContext(ctx, run.Trigger), folder, run.Path)
	default:
		err = fmt.Errorf("unsupported scan mode %q", run.Mode)
	}
	stopHeartbeat()
	stopProgress()
	if err != nil && !s.shuttingDown() {
		// A failed run keeps its last progress. A requeued one starts anew.
		progressReporter.write()
	}
	progressReporter.logEnd(err)
	switch {
	case err != nil && s.shuttingDown():
		observation.Finish(s.requeueRun(run))
	case errors.Is(err, context.Canceled):
		observation.Finish(s.cancelRun(run))
	case err != nil:
		observation.Finish(s.failRun(run, err))
	default:
		observation.Finish(s.completeRun(run, result))
	}
}

// scanProgressReporter holds a running scan's newest progress and stores it
// once per progressInterval of its service, so the writes follow the clock and
// not the number of phases the scan passes.
type scanProgressReporter struct {
	service *Service
	run     *models.ScanRun
	mu      sync.Mutex
	last    evt.ScanRunResult
	unsaved bool
}

func newScanProgressReporter(service *Service, run *models.ScanRun) *scanProgressReporter {
	return &scanProgressReporter{
		service: service,
		run:     run,
	}
}

// start begins storing the reported progress. stop waits for a write already in
// flight, so that write cannot follow the scan's result.
func (r *scanProgressReporter) start() (stop func()) {
	stopCh := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(r.service.progressInterval)
		defer ticker.Stop()
		for {
			select {
			case <-stopCh:
				return
			case <-ticker.C:
				r.write()
			}
		}
	}()
	return sync.OnceFunc(func() {
		close(stopCh)
		<-done
	})
}

// Report keeps the newest progress for the next write.
func (r *scanProgressReporter) Report(update libraryingest.ProgressUpdate) {
	if r == nil || r.service == nil || r.service.repo == nil || r.run == nil {
		return
	}

	r.mu.Lock()
	r.last.New = update.New
	r.last.Updated = update.Updated
	r.last.Unchanged = update.Unchanged
	r.last.Errors = update.Errors
	r.last.MatchedFiles = update.MatchedFiles
	r.last.RetriedItems = update.RetriedItems
	r.last.Phase = update.Phase
	r.last.Message = update.Message
	r.last.CurrentScope = update.CurrentScope
	r.last.TotalFiles = update.TotalFiles
	r.last.FilesDiscovered = update.FilesDiscovered
	r.last.FilesProcessed = update.FilesProcessed
	r.unsaved = true
	r.mu.Unlock()
	workmetrics.Progress("scan")
}

// write stores the newest progress unless it is stored already.
func (r *scanProgressReporter) write() {
	r.mu.Lock()
	current, unsaved := r.last, r.unsaved
	r.unsaved = false
	r.mu.Unlock()
	if !unsaved {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	run, err := r.service.repo.UpdateProgress(ctx, r.run.ID, r.run.StartedAt, &current)
	cancel()
	if err != nil && !errors.Is(err, ErrScanRunNotFound) {
		slog.Warn("scan queue: failed to persist scan progress", "scan_id", r.run.ID, "error", err)
		r.mu.Lock()
		r.unsaved = true
		r.mu.Unlock()
		return
	}
	if run != nil {
		slog.Info("scan queue: progress", r.logAttrs(current)...)
		r.service.publish(context.Background(), "scan.progress", run)
	}
}

// logEnd logs the last progress once. A short scan stores none, and this line
// keeps its scan_id and last phase in the log.
func (r *scanProgressReporter) logEnd(err error) {
	r.mu.Lock()
	last := r.last
	r.mu.Unlock()
	// The last update of a completed scan carries these counts and no file totals.
	attrs := append(r.logAttrs(last),
		"new", last.New,
		"updated", last.Updated,
		"unchanged", last.Unchanged,
		"errors", last.Errors,
	)
	if err != nil {
		attrs = append(attrs, "error", err)
	}
	slog.Info("scan queue: scan ended", attrs...)
}

func (r *scanProgressReporter) logAttrs(progress evt.ScanRunResult) []any {
	return []any{
		"scan_id", r.run.ID,
		"library_id", r.run.MediaFolderID,
		"phase", progress.Phase,
		"message", progress.Message,
		"processed_files", progress.FilesProcessed,
		"total_files", progress.TotalFiles,
		"matched_files", progress.MatchedFiles,
		"retried_items", progress.RetriedItems,
	}
}

func (s *Service) trackRunning(runID string, libraryID int, cancel context.CancelFunc) {
	if s == nil || cancel == nil {
		return
	}
	s.runningMu.Lock()
	defer s.runningMu.Unlock()
	s.runningCancels[runID] = runningCancel{
		libraryID: libraryID,
		cancel:    cancel,
	}
}

func (s *Service) untrackRunning(runID string) {
	if s == nil {
		return
	}
	s.runningMu.Lock()
	defer s.runningMu.Unlock()
	delete(s.runningCancels, runID)
}

// heartbeatLoop keeps the worker's claim on run alive. When the run is no
// longer that claim, because an admin canceled it on any replica or it was
// requeued as stale, it stops the scan through stopScan.
func (s *Service) heartbeatLoop(ctx context.Context, run *models.ScanRun, stopScan context.CancelFunc, stop <-chan struct{}) {
	ticker := time.NewTicker(s.heartbeatInterval)
	defer ticker.Stop()

	for {
		select {
		case <-stop:
			return
		case <-ctx.Done():
			return
		case <-ticker.C:
			touchCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			err := s.repo.TouchHeartbeat(touchCtx, run.ID, run.StartedAt)
			cancel()
			if errors.Is(err, ErrScanRunNotFound) {
				select {
				case <-stop:
					// The worker's own terminal write ended the claim.
					return
				default:
				}
				slog.InfoContext(ctx, "scan queue: stopping scan whose run was canceled or requeued", "component", "scanqueue", "scan_id", run.ID)
				stopScan()
				return
			}
			if err != nil {
				slog.WarnContext(ctx, "scan queue: failed to touch heartbeat", "component", "scanqueue", "scan_id", run.ID, "error", err)
			}
		}
	}
}

func (s *Service) cancelRun(claimed *models.ScanRun) string {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	run, err := s.repo.CancelClaim(ctx, claimed.ID, claimed.StartedAt)
	if errors.Is(err, ErrScanRunNotFound) {
		return s.claimLost(ctx, claimed)
	}
	if err != nil {
		slog.Warn("scan queue: failed to mark canceled", "scan_id", claimed.ID, "error", err)
		return scanRunUnknown
	}
	s.publish(context.Background(), "scan.cancelled", run)
	return run.Status
}

// claimLost ends an attempt whose terminal write found the run no longer
// running under its claim: an admin canceled it, it was requeued as stale and
// perhaps claimed again, or its library was deleted. The run belongs to that
// cancel or claim, so nothing is published.
func (s *Service) claimLost(ctx context.Context, claimed *models.ScanRun) string {
	slog.InfoContext(ctx, "scan queue: leaving a run that is no longer this worker's claim",
		"scan_id", claimed.ID,
		"library_id", claimed.MediaFolderID,
	)
	run, err := s.repo.GetByID(ctx, claimed.ID)
	if err != nil {
		return scanRunUnknown
	}
	return claimOutcome(run, claimed)
}

// claimOutcome is an attempt's outcome from its run's current row: the run's
// status while it still carries the attempt's claim, for example after an
// admin cancel, and unknown once it was requeued or claimed again.
func claimOutcome(run, claimed *models.ScanRun) string {
	if run == nil || run.StartedAt == nil || claimed.StartedAt == nil || !run.StartedAt.Equal(*claimed.StartedAt) {
		return scanRunUnknown
	}
	return run.Status
}

// shuttingDown reports whether the process is stopping. Shutdown cancels every
// running scan through the app context, so a run that ends with an error
// after that was cut short, not stopped by a cancel or a failure of its own.
func (s *Service) shuttingDown() bool {
	return s.appCtx.Err() != nil
}

// requeueRun returns a run interrupted by shutdown to the queue, with its owed
// follow-up, so the next process (or another replica) scans it again. Ending it
// there would lose it for good: the stale-run requeue only revives
// running rows, and only a finished run enqueues its follow-up. If the write
// does not land before the process exits, the row stays running and the
// stale-run requeue recovers it instead.
func (s *Service) requeueRun(claimed *models.ScanRun) string {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	run, changed, err := s.repo.Requeue(ctx, claimed.ID, claimed.StartedAt)
	if err != nil {
		slog.Warn("scan queue: failed to requeue scan interrupted by shutdown", "scan_id", claimed.ID, "error", err)
		return scanRunUnknown
	}
	if changed {
		slog.Info("scan queue: requeued scan interrupted by shutdown", "scan_id", run.ID, "library_id", run.MediaFolderID)
		s.publish(context.Background(), "scan.accepted", run)
	}
	return claimOutcome(run, claimed)
}

func (s *Service) failRun(claimed *models.ScanRun, runErr error) string {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	sweep, _ := errors.AsType[*scanner.TrashError](runErr)
	run, followUp, err := s.repo.FailWithFollowUp(ctx, claimed.ID, claimed.StartedAt, errString(runErr), sweep)
	if errors.Is(err, ErrScanRunNotFound) {
		return s.claimLost(ctx, claimed)
	}
	if err != nil {
		slog.Warn("scan queue: failed to mark failed", "scan_id", claimed.ID, "error", err)
		return scanRunUnknown
	}
	s.publish(context.Background(), "scan.failed", run)
	s.publishFollowUp(run, followUp)
	if run == nil {
		return scanRunUnknown
	}
	return run.Status
}

// publishFollowUp announces the follow-up scan a finished run enqueued for a
// request that was coalesced into it while it was running.
func (s *Service) publishFollowUp(finished, followUp *models.ScanRun) {
	if followUp == nil {
		return
	}
	slog.Info("scan queue: enqueued follow-up scan for request coalesced into running scan",
		"scan_id", followUp.ID,
		"finished_scan_id", finished.ID,
		"library_id", followUp.MediaFolderID,
		"mode", followUp.Mode,
		"path", followUp.Path,
		"trigger", followUp.Trigger,
	)
	s.publish(context.Background(), "scan.accepted", followUp)
}

func (s *Service) completeRun(claimed *models.ScanRun, result *libraryingest.Result) string {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	run, followUp, err := s.repo.CompleteWithFollowUp(ctx, claimed.ID, claimed.StartedAt, scanResultFromIngest(result))
	if errors.Is(err, ErrScanRunNotFound) {
		return s.claimLost(ctx, claimed)
	}
	if err != nil {
		slog.Warn("scan queue: failed to mark completed", "scan_id", claimed.ID, "error", err)
		return scanRunUnknown
	}
	s.publish(context.Background(), "scan.completed", run)
	s.publishFollowUp(run, followUp)
	if run == nil {
		return scanRunUnknown
	}
	return run.Status
}

func (s *Service) publish(ctx context.Context, eventName string, run *models.ScanRun) {
	if s == nil || s.eventsHub == nil || run == nil {
		return
	}
	_ = s.eventsHub.PublishJSON(ctx, evt.ChannelScans, eventName, toEventRun(run), evt.PublishOptions{
		AdminOnly: true,
	})
}

func toEventRun(run *models.ScanRun) evt.ScanRun {
	if run == nil {
		return evt.ScanRun{}
	}
	out := evt.ScanRun{
		ID:           run.ID,
		LibraryID:    run.MediaFolderID,
		Mode:         run.Mode,
		Path:         run.Path,
		Trigger:      run.Trigger,
		Status:       run.Status,
		StartedAt:    run.StartedAt,
		CompletedAt:  run.CompletedAt,
		ErrorMessage: run.ErrorMessage,
	}
	if len(run.ResultPayload) > 0 && string(run.ResultPayload) != "{}" {
		var result evt.ScanRunResult
		if err := json.Unmarshal(run.ResultPayload, &result); err == nil {
			out.Result = &result
		}
	}
	return out
}

func scanResultFromIngest(result *libraryingest.Result) *evt.ScanRunResult {
	if result == nil {
		return nil
	}
	resp := &evt.ScanRunResult{
		MatchedFiles:           result.MatchedFiles,
		RetriedItems:           result.RetriedItems,
		StillUnmatchedWarnings: result.StillUnmatchedWarnings,
	}
	if result.ScanResult != nil {
		resp.New = result.ScanResult.New
		resp.Updated = result.ScanResult.Updated
		resp.Unchanged = result.ScanResult.Unchanged
		resp.Missing = result.ScanResult.Missing
		resp.MissingSkippedProtected = result.ScanResult.MissingSkippedProtected
		resp.FilesDeleted = result.ScanResult.FilesDeleted
		resp.MembershipsRemoved = result.ScanResult.MembershipsRemoved
		resp.ItemsDeleted = result.ScanResult.ItemsDeleted
		resp.Errors = result.ScanResult.Errors
	}
	return resp
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
