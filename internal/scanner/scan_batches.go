package scanner

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/Silo-Server/silo-server/internal/fspath"
	"github.com/Silo-Server/silo-server/internal/librarykind"
	"github.com/Silo-Server/silo-server/internal/models"
)

// defaultFullScanBatchSize is how many files of a library root a full scan
// holds per-file state for at a time: their scan-state rows, item statuses and
// root and group assignments. A root's memory use then follows the batch, not
// the root's size. Workers may still be finishing one batch while the next is
// loaded, so up to two batches are held at once.
const defaultFullScanBatchSize = 5000

func (s *Scanner) fullScanBatchSize() int {
	if s.scanBatchSize > 0 {
		return s.scanBatchSize
	}
	return defaultFullScanBatchSize
}

// scanBatch is the per-file state of one batch of a scope's primary files.
type scanBatch struct {
	existingByPath   map[string]*scanStateFile
	contentStatuses  map[string]string
	rootAssignments  map[string]fileRootAssignment
	groupAssignments map[string]fileGroupAssignment
}

type scanJob struct {
	path  string
	batch *scanBatch
}

// scopeRun is the state one scope's file processing shares across batches: the
// root and group tallies that span the whole scope, and the counters.
type scopeRun struct {
	conflicts      scanWriteConflicts
	folder         *models.MediaFolder
	scope          string
	totalFiles     int
	roots          *scanRootInference
	groups         *scanGroupInference
	groupOverrides map[string]models.MediaGroupOverride
	subtitleCache  *externalSubtitleDirCache

	newCount, updatedCount, unchangedCount, noVideoCount, retiredCount, errorCount, processedCount atomic.Int64
}

// newScopeRun loads the scope's overrides and starts its inference.
func (s *Scanner) newScopeRun(
	ctx context.Context,
	folder *models.MediaFolder,
	reconcileRoots []string,
	totalFiles int,
) (*scopeRun, error) {
	identityOverrides, err := s.loadIdentityOverrides(ctx, folder.ID)
	if err != nil {
		return nil, fmt.Errorf("loading identity overrides: %w", err)
	}
	groupOverrides, err := s.loadGroupOverrides(ctx, folder.ID)
	if err != nil {
		return nil, fmt.Errorf("loading group overrides: %w", err)
	}
	subtitleCache := newExternalSubtitleDirCache(folder.Type)
	subtitleCache.walk = scanWalkListings(ctx)
	return &scopeRun{
		folder:         folder,
		scope:          firstScope(reconcileRoots),
		totalFiles:     totalFiles,
		roots:          newScanRootInference(folder.Type, folder.Paths...),
		groups:         newScanGroupInference(folder.Type, folder.ID, identityOverrides),
		groupOverrides: groupOverrides,
		subtitleCache:  subtitleCache,
	}, nil
}

// inference returns the scope's roots and group snapshots, covering every batch
// loaded so far.
func (run *scopeRun) inference() ([]RootObservation, groupInferenceResult) {
	groupInference := run.groups.result()
	applyGroupOverrides(&groupInference, run.groupOverrides)
	return run.roots.observations(), groupInference
}

func (run *scopeRun) progress(phase, message string) ProgressUpdate {
	return ProgressUpdate{
		Phase:           phase,
		Message:         message,
		CurrentScope:    run.scope,
		TotalFiles:      run.totalFiles,
		FilesDiscovered: run.totalFiles,
		FilesProcessed:  int(run.processedCount.Load()),
		New:             int(run.newCount.Load()),
		Updated:         int(run.updatedCount.Load()),
		Unchanged:       int(run.unchangedCount.Load()),
		Errors:          int(run.errorCount.Load()),
	}
}

// processPrimaryPaths runs the scope's primary files through processFile, in
// walk order and a batch at a time. Each batch's scan state is read just
// before its files are processed and dropped once they are done.
func (s *Scanner) processPrimaryPaths(ctx context.Context, run *scopeRun, primaryPaths []string) error {
	ctx, stopWrites := s.batchScanWrites(ctx)
	defer stopWrites()
	ctx, flushQueues := s.batchMetadataQueues(ctx, run.folder, run.scope)
	var wg sync.WaitGroup
	jobs := make(chan scanJob, s.workerCount())
	for range s.workerCount() {
		wg.Go(func() {
			for job := range jobs {
				if ctx.Err() != nil {
					continue
				}
				s.processScanJob(ctx, run, job)
			}
		})
	}
	stopProgress := run.logProgress(ctx)
	stopStatistics := s.refreshImportStatistics(ctx, run)

	var loadErr error
	for paths := range slices.Chunk(primaryPaths, s.fullScanBatchSize()) {
		if ctx.Err() != nil {
			break
		}
		// Files already known to hold no video take no part in inference.
		paths, knownNoVideo, retiredNoVideo, err := s.dropNoVideoPaths(ctx, run.folder, paths)
		var batch *scanBatch
		if err == nil {
			run.noVideoCount.Add(int64(knownNoVideo))
			run.retiredCount.Add(int64(retiredNoVideo))
			run.processedCount.Add(int64(knownNoVideo))
			batch, err = s.loadScanBatch(ctx, run, paths)
		}
		if err != nil {
			// A read the cancellation cut short is that cancellation, which
			// the caller reports; it is not a failed scan.
			if ctx.Err() == nil {
				loadErr = err
			}
			break
		}
		for _, path := range paths {
			jobs <- scanJob{path: path, batch: batch}
		}
	}
	close(jobs)
	wg.Wait()
	stopProgress()
	// Queue the scope's titles before the last statistics refresh, so the
	// matcher never waits for it and the refresh counts their rows.
	flushErr := flushQueues()
	stopStatistics()
	return errors.Join(loadErr, flushErr)
}

// batchMetadataQueues has the scope's workers queue series and new films in
// batches instead of one at a time. The caller must call flush once they are
// done, also after a cancellation.
func (s *Scanner) batchMetadataQueues(ctx context.Context, folder *models.MediaFolder, scope string) (_ context.Context, flush func() error) {
	ctx, flushSeries := s.batchSeriesQueue(ctx, folder, scope)
	ctx, flushMovies := s.batchMovieQueue(ctx, folder)
	return ctx, func() error {
		flushMovies()
		return flushSeries()
	}
}

// movieQueueInterval is how long new films gather before they are queued
// together. The matcher polls every two seconds during a scan. A killed server
// can leave the films stored since the last batch without a queue row. They get
// one when a server starts or at the end of the library's next scan.
const movieQueueInterval = 100 * time.Millisecond

type movieQueueBatchKey struct{}

// movieQueueBatch gathers the films a scan has stored but not queued yet.
type movieQueueBatch struct {
	producer MetadataQueueProducer
	folderID int
	added    chan struct{} // holds one signal after films were added
	mu       sync.Mutex
	pending  []int
}

func (b *movieQueueBatch) add(fileID int) {
	b.mu.Lock()
	b.pending = append(b.pending, fileID)
	b.mu.Unlock()
	select {
	case b.added <- struct{}{}:
	default:
	}
}

// queue hands over the pending films. When that fails they stay pending until
// the next film or the flush. The queue sync at the end of a scan picks up what
// could not be queued before.
func (b *movieQueueBatch) queue(ctx context.Context) {
	b.mu.Lock()
	fileIDs := slices.Clone(b.pending)
	b.mu.Unlock()
	if len(fileIDs) == 0 {
		return
	}
	if err := b.producer.EnqueueMovieFiles(ctx, fileIDs); err != nil {
		if ctx.Err() == nil {
			slog.WarnContext(ctx, "scanner: queueing new films failed", "component", "scanner",
				"folder_id", b.folderID, "films", len(fileIDs), "error", err)
		}
		return
	}
	b.mu.Lock()
	b.pending = b.pending[len(fileIDs):]
	b.mu.Unlock()
}

// batchMovieQueue queues the first new film at once, so a scan of a single one
// waits for nothing, and later ones every movieQueueInterval.
func (s *Scanner) batchMovieQueue(ctx context.Context, folder *models.MediaFolder) (_ context.Context, flush func()) {
	if s.metadataQueue == nil || !librarykind.IsMovie(folder.Type) {
		return ctx, func() {}
	}
	batch := &movieQueueBatch{producer: s.metadataQueue, folderID: folder.ID, added: make(chan struct{}, 1)}
	scanning, stop := context.WithCancel(ctx)
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		for {
			select {
			case <-scanning.Done():
				return
			case <-batch.added:
			}
			batch.queue(ctx)
			select {
			case <-scanning.Done():
				return
			case <-time.After(movieQueueInterval):
			}
		}
	}()
	return context.WithValue(ctx, movieQueueBatchKey{}, batch), func() {
		stop()
		<-stopped
		// As for series, a canceled scan still queues the films it stored.
		queueCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		batch.queue(queueCtx)
	}
}

type seriesQueueBatchKey struct{}

// batchSeriesQueue lets one scope sync its series queue from the rows the
// workers committed. Each series fingerprint then sees the whole inventory
// for the scope, with a single queue write per root even for season packs.
func (s *Scanner) batchSeriesQueue(ctx context.Context, folder *models.MediaFolder, scope string) (context.Context, func() error) {
	if s.seriesQueueSyncer == nil || !librarykind.IsTV(folder.Type) || scope == "" {
		return ctx, func() error { return nil }
	}
	dirty := new(atomic.Bool)
	return context.WithValue(ctx, seriesQueueBatchKey{}, dirty), func() error {
		if !dirty.Load() {
			return nil
		}
		// A canceled scan can still have committed file rows. Publish their
		// work so it can be picked up without another filesystem event.
		queueCtx := ctx
		if ctx.Err() != nil {
			var cancel context.CancelFunc
			queueCtx, cancel = context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
		}
		if err := s.seriesQueueSyncer.SyncInScope(queueCtx, folder.ID, scope); err != nil {
			return fmt.Errorf("syncing queued series roots in scope %q: %w", scope, err)
		}
		return nil
	}
}

type scanWritesKey struct{}

type scanFileWrite struct {
	path string
	args []any
	done chan scanWriteResult
}

type scanWriteResult struct {
	file *models.MediaFile
	err  error
}

// batchScanWrites combines writes that are ready together while scanner
// workers probe other files. It never waits for a batch to fill.
func (s *Scanner) batchScanWrites(ctx context.Context) (context.Context, func()) {
	limit := min(s.workerCount(), 32)
	if limit < 2 {
		return ctx, func() {}
	}
	requests := make(chan scanFileWrite, limit)
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		batch := make([]scanFileWrite, 0, limit)
		queries := make(map[int]string)
		for first := range requests {
			batch = append(batch[:0], first)
			for len(batch) < limit && len(requests) > 0 {
				batch = append(batch, <-requests)
			}
			slices.SortFunc(batch, func(a, b scanFileWrite) int { return strings.Compare(a.path, b.path) })
			s.writeScanBatch(ctx, batch, queries)
			clear(batch)
		}
	}()
	return context.WithValue(ctx, scanWritesKey{}, requests), func() {
		close(requests)
		<-stopped
	}
}

func (s *Scanner) writeScanBatch(ctx context.Context, batch []scanFileWrite, queries map[int]string) {
	fields := len(batch[0].args)
	query := queries[len(batch)]
	if query == "" {
		query = scanFileUpsertSQL(len(batch), fields)
		queries[len(batch)] = query
	}
	args := make([]any, 0, len(batch)*fields)
	for _, request := range batch {
		args = append(args, request.args...)
	}
	files, err := s.fileRepo.upsertScannedFiles(ctx, query, args)
	if _, rejected := errors.AsType[*pgconn.PgError](err); len(batch) > 1 && rejected && ctx.Err() == nil {
		// Postgres rejected the entire statement. Retry one file at a time
		// so a stale row or duplicate path cannot discard unrelated files.
		for _, request := range batch {
			s.writeScanBatch(ctx, []scanFileWrite{request}, queries)
		}
		return
	}
	for _, request := range batch {
		request.done <- scannedWriteResult(files, request.path, err)
	}
}

func scannedWriteResult(files map[string]*models.MediaFile, path string, err error) scanWriteResult {
	file := files[path]
	if err == nil && file == nil {
		err = errScanIdentityChanged
	}
	return scanWriteResult{file: file, err: err}
}

func (s *Scanner) upsertScannedFile(ctx context.Context, file models.MediaFile, previous *scanStateFile) (*models.MediaFile, error) {
	args, err := fileUpsertArgs(ctx, file)
	if err != nil {
		return nil, err
	}
	// An insert with no previous row must not replace a concurrent import.
	if previous == nil {
		previous = &scanStateFile{}
	}
	args = append(args, previous.ownerFolderID(file.MediaFolderID), previous.ID, previous.GroupKeyVersion, previous.ContentGroupKey, previous.IdentityJSON)
	requests, ok := ctx.Value(scanWritesKey{}).(chan scanFileWrite)
	if !ok {
		files, err := s.fileRepo.upsertScannedFiles(ctx, scanFileUpsertSQL(1, len(args)), args)
		result := scannedWriteResult(files, file.FilePath, err)
		return result.file, result.err
	}
	request := scanFileWrite{path: file.FilePath, args: args, done: make(chan scanWriteResult, 1)}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case requests <- request:
		result := <-request.done
		return result.file, result.err
	}
}

// loadScanBatch infers the roots and groups of one batch of files, adding them
// to the scope's tallies, and reads the batch's cataloged scan state.
func (s *Scanner) loadScanBatch(ctx context.Context, run *scopeRun, paths []string) (*scanBatch, error) {
	rootAssignments := run.roots.add(paths)
	groupAssignments := run.groups.add(paths, rootAssignments)

	existing, err := s.fileRepo.GetScanStateByFolderAndPaths(ctx, run.folder.ID, paths)
	if err != nil {
		return nil, fmt.Errorf("getting existing files for folder %d path %q: %w", run.folder.ID, run.scope, err)
	}
	existingByPath := make(map[string]*scanStateFile, len(existing))
	for _, f := range existing {
		existingByPath[f.FilePath] = f
	}
	contentStatuses, err := s.itemRepo.GetStatusByIDs(ctx, collectScanStateContentIDs(existing))
	if err != nil {
		return nil, fmt.Errorf("loading item statuses for folder %d path %q: %w", run.folder.ID, run.scope, err)
	}
	return &scanBatch{
		existingByPath:   existingByPath,
		contentStatuses:  contentStatuses,
		rootAssignments:  rootAssignments,
		groupAssignments: groupAssignments,
	}, nil
}

func (s *Scanner) processScanJob(ctx context.Context, run *scopeRun, job scanJob) {
	path, batch := job.path, job.batch
	action, updateReasons, processErr := s.processFileWithRetry(ctx, path, run.folder, batch.existingByPath, batch.contentStatuses, batch.rootAssignments[path], batch.groupAssignments[path], run.subtitleCache, "")
	if processErr != nil {
		slog.ErrorContext(ctx, "scanner: file processing failed", "component", "scanner", "path", path, "error", processErr)
		run.conflicts.record(processErr, batch.groupAssignments[path])
		run.errorCount.Add(1)
		return
	}
	switch action {
	case actionNew:
		run.newCount.Add(1)
		slog.DebugContext(ctx, "scanner: new file added", "component", "scanner", "path", path)
	case actionUpdated:
		run.updatedCount.Add(1)
		slog.DebugContext(ctx, "scanner: file updated", "component", "scanner", "path", path, "reasons", updateReasons)
	case actionUnchanged:
		run.unchangedCount.Add(1)
	case actionNoVideoRetired:
		run.retiredCount.Add(1)
		run.noVideoCount.Add(1)
	case actionNoVideo:
		run.noVideoCount.Add(1)
	}
	run.processedCount.Add(1)
}

// logProgress reports the scope's processing progress on an interval until the
// returned function is called.
func (run *scopeRun) logProgress(ctx context.Context) (stop func()) {
	return reportProgressEvery(ctx, scanProgressLogInterval, func() ProgressUpdate {
		update := run.progress("processing", "Processing discovered files")
		slog.InfoContext(ctx, "scanner: processing progress", "component", "scanner",
			"folder_id", run.folder.ID,
			"scope", run.scope,
			"processed", update.FilesProcessed,
			"total", update.TotalFiles,
			"new", update.New,
			"updated", update.Updated,
			"unchanged", update.Unchanged,
			"no_video", run.noVideoCount.Load(),
			"errors", update.Errors,
		)
		return update
	})
}

// processScopeExtras ingests a scope's extras and adds the outcome to result.
// A canceled scan leaves them alone.
func (s *Scanner) processScopeExtras(
	ctx context.Context,
	folder *models.MediaFolder,
	extras []extraCandidate,
	result *ScanResult,
	deferred *deferredAttachment,
) error {
	if scanCanceled(ctx) {
		return nil
	}
	existingByPath, err := s.loadExtraScanState(ctx, folder.ID, extras)
	if err != nil {
		// A read the cancellation cut short is that cancellation, which the
		// caller reports; it is not a failed scan.
		return errUnlessCanceled(ctx, err)
	}
	if scanCanceled(ctx) {
		return nil
	}
	stats := s.processExtraFiles(ctx, folder, extras, existingByPath, result.Sidecars, deferred)
	stats.addTo(result)
	return nil
}

// scanCanceled reports whether the scan's context has been canceled.
func scanCanceled(ctx context.Context) bool {
	return ctx.Err() != nil
}

// errUnlessCanceled returns err, or nil when the scan was canceled: an error
// the cancellation caused is reported by the caller as that cancellation.
func errUnlessCanceled(ctx context.Context, err error) error {
	if scanCanceled(ctx) {
		return nil
	}
	return err
}

// loadExtraScanState reads the cataloged scan state of a scope's extras.
// Extras are processed together after the primary files, because binding one
// to its parent looks at the scope's other extras, so their rows are held
// together too; a library has far fewer of them than primary files.
func (s *Scanner) loadExtraScanState(ctx context.Context, folderID int, extras []extraCandidate) (map[string]*scanStateFile, error) {
	existingByPath := make(map[string]*scanStateFile)
	if s.extraRepo == nil {
		return existingByPath, nil
	}
	paths := make([]string, 0, len(extras))
	for _, candidate := range extras {
		paths = append(paths, candidate.Path)
	}
	for chunk := range slices.Chunk(paths, s.fullScanBatchSize()) {
		existing, err := s.fileRepo.GetScanStateByFolderAndPaths(ctx, folderID, chunk)
		if err != nil {
			return nil, fmt.Errorf("getting existing extras for folder %d: %w", folderID, err)
		}
		for _, f := range existing {
			existingByPath[f.FilePath] = f
		}
	}
	return existingByPath, nil
}

func (stats extrasScanStats) log(ctx context.Context, folderID int) {
	if stats.New+stats.Updated+len(stats.Deferred)+stats.Errors > 0 {
		slog.InfoContext(ctx, "scanner: processed extras", "component", "scanner",
			"folder_id", folderID,
			"new", stats.New,
			"updated", stats.Updated,
			"unchanged", stats.Unchanged,
			"deferred", len(stats.Deferred),
			"errors", stats.Errors,
		)
	}
}

func (s *Scanner) prepareExtraFile(ctx context.Context, lookup extraParentLookup, info os.FileInfo, extraID string, existing *scanStateFile) *models.MediaFile {
	modified := normalizeFileModifiedAt(info.ModTime())
	file := &models.MediaFile{
		MediaFolderID: lookup.folderID, FilePath: lookup.candidate.Path, FileSize: info.Size(),
		FileModifiedAt: &modified, ExtraID: extraID,
	}
	s.probeExtraFile(ctx, file, existing)
	return file
}

func (s *Scanner) reloadExtraFile(ctx context.Context, lookup extraParentLookup, parentID string) (*models.MediaFile, error) {
	state, err := s.loadExtraScanState(ctx, lookup.folderID, []extraCandidate{lookup.candidate})
	if err != nil {
		return nil, err
	}
	path := lookup.candidate.Path
	info, err := fspath.Stat(path)
	if err != nil {
		return nil, err
	}
	return s.prepareExtraFile(ctx, lookup, info, extraContentID(path, parentID, state[path]), state[path]), nil
}

// unclaimedExtras counts the unresolved paths no other pending movie job
// carries. A sibling or second version still matching attaches the rest when
// it finishes, so they must not park this movie's job. A job whose file is
// gone or became an extra will be dropped without attaching, and one beneath
// a skipped series root will never run, so neither carries anything. Two
// jobs that have both matched can finish at once, so only the one with the
// lower file ID leaves the path to the other and one retries.
func (s *Scanner) unclaimedExtras(ctx context.Context, batch models.MovieExtraBatch, deferred []extraCandidate) (int, error) {
	if len(deferred) == 0 {
		return 0, nil
	}
	paths := make([]string, len(deferred))
	for i, extra := range deferred {
		paths[i] = extra.Path
	}
	var claimed int
	err := s.fileRepo.pool.QueryRow(ctx, `
		SELECT count(DISTINCT path)
		FROM movie_match_queue q
		JOIN media_files mf ON mf.id = q.media_file_id AND mf.missing_since IS NULL AND mf.extra_id IS NULL
		LEFT JOIN media_items mi ON mi.content_id = mf.content_id
		CROSS JOIN unnest(q.deferred_extra_paths) AS path
		WHERE q.media_folder_id = $1 AND q.media_file_id <> $2 AND q.state = 'pending'
		  AND `+notUnderSkippedSeries+`
		  AND (q.media_file_id > $2 OR NULLIF(mf.content_id, '') IS NULL
		       OR lower(trim(COALESCE(mi.status, ''))) IN ('pending', 'unmatched', 'ambiguous'))
		  AND path = ANY($3::text[])`, batch.FolderID, batch.FileID, paths).Scan(&claimed)
	if err != nil {
		return 0, fmt.Errorf("checking other movie jobs for extras: %w", err)
	}
	return len(paths) - claimed, nil
}
