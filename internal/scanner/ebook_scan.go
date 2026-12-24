package scanner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/fspath"
	"github.com/Silo-Server/silo-server/internal/idgen"
	"github.com/Silo-Server/silo-server/internal/imageutil"
	"github.com/Silo-Server/silo-server/internal/librarykind"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/rootcheck"
	"github.com/Silo-Server/silo-server/internal/titleutil"
)

type ebookSQLExecutor interface {
	Exec(ctx context.Context, sql string, arguments ...any) (pgconn.CommandTag, error)
}

type filesystemMediaItemReader interface {
	GetByIDs(ctx context.Context, ids []string) ([]*models.MediaItem, error)
}

func ebookScanWorkers() int {
	if v := os.Getenv("SILO_EBOOK_SCAN_WORKERS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return n
		}
	}
	return audiobookScanWorkers()
}

// ScanEbookFolder scans every root of an ebook library. The returned
// ScanResult counts files, as it does for other libraries: New are the files
// this scan added, Updated the indexed files it rewrote, Unchanged the files it
// skipped, and Missing the files it newly marked missing. Library ingest reads
// it to decide whether the scan changed the catalog.
func (s *Scanner) ScanEbookFolder(ctx context.Context, folder *models.MediaFolder) (*ScanResult, error) {
	if s == nil || folder == nil {
		return nil, errors.New("ScanEbookFolder: nil scanner or folder")
	}
	return s.scanEbookPaths(ctx, folder, folder.Paths, true)
}

// ebookRootScan captures the walk outcome for one configured library root.
type ebookRootScan struct {
	root         string
	files        []string
	fileOnly     bool     // explicit single-file scan; index it but never reconcile a subtree
	rootErr      error    // root stat failed, or the root is not a directory
	walkFailures []string // logical paths within the subtree the walk could not read or resolve
}

// failed reports whether the walk under this root is known to be incomplete.
// Files found under a failed root are still indexed, but the root is excluded
// from missing-file reconciliation: a transient mount/permission problem (or
// a mid-walk subtree error) must not cascade into marking — and, with
// empty_trash_after_scan, deleting — everything under it.
func (r *ebookRootScan) failed() bool {
	return r.rootErr != nil || len(r.walkFailures) > 0
}

// collectEbookRootScans walks every configured root with the shared
// logical-tree walker (so symlinked roots and symlinked subdirectories
// resolve and scan exactly like the video pipeline) and records per-root walk
// failures. The only error returned is context cancellation.
func collectEbookRootScans(ctx context.Context, folderID int, roots, libraryRoots []string) ([]ebookRootScan, error) {
	scans := make([]ebookRootScan, 0, len(roots))
	visitedPhysicalDirs := make(map[string]struct{})
	for _, root := range roots {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		cleanRoot := filepath.Clean(strings.TrimSpace(root))
		if cleanRoot == "" || cleanRoot == "." {
			continue
		}
		scan := ebookRootScan{root: cleanRoot}
		info, statErr := fspath.Stat(cleanRoot)
		switch {
		case statErr != nil:
			// Unmounted/missing/permission-broken root: failed, not empty.
			scan.rootErr = fmt.Errorf("stat root: %w", statErr)
		case !info.IsDir():
			if info.Mode().IsRegular() && SupportsEbookFile(cleanRoot) {
				scan.fileOnly = true
			} else {
				scan.rootErr = fmt.Errorf("root is not a directory after symlink resolution")
			}
		}
		var rules []ignoreRules
		var ignored bool
		if scan.rootErr == nil && !scan.fileOnly {
			rules, ignored, scan.rootErr = scanRootIgnoreRules(cleanRoot, libraryRoots)
		}
		if scan.rootErr == nil && !ignored {
			if err := walkLogicalTree(ctx, cleanRoot, cleanRoot, walkModeEbook, visitedPhysicalDirs, rules, &scan.files, &scan.walkFailures, nil, fspath.ReadDirBatched); err != nil {
				return nil, err
			}
		}
		if scan.failed() {
			slog.WarnContext(ctx, "ebook scan: root walk incomplete; root excluded from missing-file reconciliation", "component", "scanner",
				"folder_id", folderID,
				"root", cleanRoot,
				"walk_failures", len(scan.walkFailures),
				"error", scan.rootErr,
			)
		}
		scans = append(scans, scan)
	}
	return scans, nil
}

// splitEbookReconcileRoots partitions walked roots into the set that may take
// part in missing-file reconciliation and reports whether any reconcilable
// root saw at least one ebook on disk.
func splitEbookReconcileRoots(scans []ebookRootScan) (reconcileRoots []string, sawFiles bool) {
	reconcileRoots = make([]string, 0, len(scans))
	for i := range scans {
		scan := &scans[i]
		if scan.failed() || scan.fileOnly {
			continue
		}
		if len(scan.files) > 0 {
			sawFiles = true
		}
		reconcileRoots = append(reconcileRoots, scan.root)
	}
	return reconcileRoots, sawFiles
}

// scanEbookPaths scans roots of an ebook library and returns what it changed,
// as ScanEbookFolder describes.
func (s *Scanner) scanEbookPaths(ctx context.Context, folder *models.MediaFolder, roots []string, fullScan bool) (*ScanResult, error) {
	if s == nil || folder == nil {
		return nil, errors.New("scanEbookPaths: nil scanner or folder")
	}
	walk, err := s.walkEbooks(ctx, folder, roots, fullScan, nil)
	if err != nil {
		return nil, err
	}
	result := &ScanResult{}
	if err := s.finishEbookScan(ctx, folder, walk, fullScan, result); err != nil {
		return nil, err
	}
	return result, nil
}

// ebookWalk is what an ebook scan knows once it has walked its roots.
type ebookWalk struct {
	scans       []ebookRootScan
	warning     catalog.ScanWarning // the library's warning before the walk
	inventoryAt time.Time           // the database time before the walk
	maybeMoved  map[string]bool     // companion PDFs that may be moved ebooks
}

// candidates lists every file the walk found, including files under roots
// whose walk partially failed: indexing is additive and safe, and only the
// destructive reconciliation is restricted to cleanly walked roots.
func (w *ebookWalk) candidates() []string {
	var files []string
	for i := range w.scans {
		files = append(files, w.scans[i].files...)
	}
	return files
}

// walkEbooks walks roots for ebooks. audiobooks is the audiobook walk of the
// same scan, or nil when only ebooks are scanned.
func (s *Scanner) walkEbooks(ctx context.Context, folder *models.MediaFolder, roots []string, fullScan bool, audiobooks *audiobookWalk) (*ebookWalk, error) {
	warning, err := s.scanWarningBeforeWalk(ctx, folder.ID, fullScan)
	if err != nil {
		return nil, err
	}
	inventoryAt, err := s.scanInventoryTime(ctx)
	if err != nil {
		return nil, fmt.Errorf("ebook scan: %w", err)
	}
	// A deleted book folder is an empty scope, as for audiobooks: its files are
	// reconciled instead of protected.
	present := make([]string, 0, len(roots))
	var vanished []ebookRootScan
	for _, root := range roots {
		if scopeRootVanished(filepath.Clean(root), folder.Paths) {
			vanished = append(vanished, ebookRootScan{root: filepath.Clean(root)})
			continue
		}
		present = append(present, root)
	}
	scans, err := collectEbookRootScans(ctx, folder.ID, present, folder.Paths)
	if err != nil {
		return nil, err
	}
	walk := &ebookWalk{warning: warning, inventoryAt: inventoryAt}
	if folder.HasAudiobooks() {
		if walk.maybeMoved, err = s.dropCompanionPDFs(ctx, folder, scans, audiobooks); err != nil {
			return nil, err
		}
	}
	walk.scans = append(scans, vanished...)
	if audiobooks != nil {
		// The audiobook walk listed the folders this one reused, so rows
		// written since it began may name files neither walk saw.
		walk.inventoryAt = audiobooks.inventoryAt
	}
	return walk, nil
}

// finishEbookScan indexes the walked files and reconciles the ones that are
// gone, adding its counts to result.
//
//nolint:funlen // the body of the former scanEbookPaths, already over the limit
func (s *Scanner) finishEbookScan(ctx context.Context, folder *models.MediaFolder, walk *ebookWalk, fullScan bool, result *ScanResult) error {
	ctx = withScopedScan(ctx, fullScan)
	scans, warning, inventoryAt := walk.scans, walk.warning, walk.inventoryAt
	candidates := walk.candidates()

	if len(candidates) == 0 {
		return s.reconcileEbookScan(ctx, folder, scans, inventoryAt, nil, fullScan, warning, result)
	}

	workers := ebookScanWorkers()
	slog.InfoContext(ctx, "ebook scan: starting", "component", "scanner",
		"folder_id", folder.ID,
		"candidates", len(candidates),
		"workers", workers,
	)
	reportEbookScanProgress(ctx, folder.ID, len(candidates), 0, 0, 0)

	ch := make(chan ebookScanCandidate, workers*2)
	groupLocks := newEbookGroupLocks()
	var (
		wg        sync.WaitGroup
		processed int64
		failed    int64
		skipped   int64
		cancelMu  sync.Mutex
		failures  scanFailures
		cancelErr error
		files     bookFileCounts
	)
	start := time.Now()
	defer files.addTo(result, &skipped)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for candidate := range ch {
				path := candidate.path
				if ctx.Err() != nil {
					return
				}
				if err := s.reconcileEbookFileWithSkipState(ctx, folder, candidate, &skipped, &files, groupLocks); err != nil {
					if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
						cancelMu.Lock()
						if cancelErr == nil {
							cancelErr = err
						}
						cancelMu.Unlock()
						return
					}
					atomic.AddInt64(&failed, 1)
					failures.addf("%s: %w", path, err)
					slog.WarnContext(ctx, "ebook scan: file failed", "component", "scanner",
						"folder_id", folder.ID,
						"path", path,
						"error", err,
					)
				}
				n := atomic.AddInt64(&processed, 1)
				if n%500 == 0 || n == int64(len(candidates)) {
					failedCount := atomic.LoadInt64(&failed)
					skippedCount := atomic.LoadInt64(&skipped)
					slog.InfoContext(ctx, "ebook scan: progress", "component", "scanner",
						"folder_id", folder.ID,
						"processed", n,
						"failed", failedCount,
						"skipped", skippedCount,
						"total", len(candidates),
						"elapsed_sec", int(time.Since(start).Seconds()),
					)
					reportEbookScanProgress(ctx, folder.ID, len(candidates), int(n), int(failedCount), int(skippedCount))
				}
			}
		}()
	}

	for start := 0; start < len(candidates); start += ebookSkipBatchSize {
		batch := candidates[start:min(start+ebookSkipBatchSize, len(candidates))]
		var skipState ebookSkipState
		if s.fileRepo != nil && s.itemRepo != nil {
			var err error
			skipState, err = s.fileRepo.loadEbookSkipState(ctx, folder.ID, batch)
			if err != nil {
				slog.WarnContext(ctx, "ebook scan: skip preload failed, using per-file checks", "component", "scanner",
					"folder_id", folder.ID, "error", err)
			}
		}
		for _, p := range batch {
			select {
			case ch <- ebookScanCandidate{path: p, skipState: skipState, companion: walk.maybeMoved[p]}:
			case <-ctx.Done():
				close(ch)
				wg.Wait()
				return ctx.Err()
			}
		}
	}
	close(ch)
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return err
	}
	if cancelErr != nil {
		return cancelErr
	}

	slog.InfoContext(ctx, "ebook scan: completed", "component", "scanner",
		"folder_id", folder.ID,
		"processed", atomic.LoadInt64(&processed),
		"failed", atomic.LoadInt64(&failed),
		"skipped", atomic.LoadInt64(&skipped),
		"elapsed_sec", int(time.Since(start).Seconds()),
	)
	if processedCount := atomic.LoadInt64(&processed); processedCount > 0 {
		failedCount := atomic.LoadInt64(&failed)
		skippedCount := atomic.LoadInt64(&skipped)
		if failedCount > 0 && skippedCount == 0 && failedCount == processedCount {
			return fmt.Errorf("ebook scan failed for every attempted folder_id=%d: %w", folder.ID, failures.join())
		}
	}

	seenPaths := make(map[string]bool, len(candidates))
	for _, p := range candidates {
		seenPaths[p] = true
	}
	return s.reconcileEbookScan(ctx, folder, scans, inventoryAt, seenPaths, fullScan, warning, result)
}

// ebookCleanupGuardRepo is the slice of catalog.FolderRepository the
// empty-root cleanup guard needs.
type ebookCleanupGuardRepo interface {
	ConsumeEmptyCleanupAllowance(ctx context.Context, id int) (bool, error)
	SetScanWarning(ctx context.Context, id int, code, message string, warnedAt time.Time) error
}

// ebookEmptyCleanupAllowed mirrors the video pipeline's empty-root guard: a
// scan that saw zero ebooks while the DB still has rows under the scanned
// roots may only reconcile (and therefore delete) when the operator has
// explicitly confirmed the cleanup. Subtree scans never consume the
// folder-level allowance; the next full scan converges them.
func ebookEmptyCleanupAllowed(ctx context.Context, repo ebookCleanupGuardRepo, folderID int, fullScan bool) (bool, error) {
	if !fullScan || repo == nil {
		return false, nil
	}
	allowed, err := repo.ConsumeEmptyCleanupAllowance(ctx, folderID)
	if err != nil {
		return false, fmt.Errorf("checking empty cleanup confirmation for folder %d: %w", folderID, err)
	}
	if !allowed {
		if err := repo.SetScanWarning(ctx, folderID,
			"empty_root",
			"Scan found 0 media files; cleanup was skipped until deletion is confirmed.",
			time.Now().UTC(),
		); err != nil {
			return false, fmt.Errorf("recording empty-root warning for folder %d: %w", folderID, err)
		}
	}
	return allowed, nil
}

// emptyCleanupDecision determines whether an audio/ebook scan may clean roots
// that contain catalog rows but produced no files. A completely empty scan is
// blocked until confirmation; in a mixed multi-root scan only literally empty
// roots need confirmation, while healthy roots continue reconciling normally.
func (s *Scanner) emptyCleanupDecision(
	ctx context.Context,
	folder *models.MediaFolder,
	roots []string,
	seenPaths map[string]bool,
	fullScan bool,
	mediaKind string,
) (confirmed, blockAll bool, err error) {
	if shared := sharedBookScanFrom(ctx); shared != nil {
		shared.once.Do(func() {
			alone := context.WithValue(ctx, sharedBookScanKey{}, nil)
			shared.confirmed, shared.blocked, shared.err = s.emptyCleanupDecision(alone, folder, shared.roots, shared.seen, fullScan, "book")
		})
		return shared.confirmed, shared.blocked, shared.err
	}
	if s.fileRepo == nil || len(roots) == 0 {
		return false, false, nil
	}
	wholeScanEmpty := len(seenPaths) == 0
	probes := rootcheck.ProbeRoots(ctx, roots)
	needsConfirmation := false
	for i, root := range roots {
		if !wholeScanEmpty {
			seenUnderRoot := false
			for path := range seenPaths {
				if pathWithinAnyRoot(path, []string{root}) {
					seenUnderRoot = true
					break
				}
			}
			if seenUnderRoot || !probes[i].Reachable || !probes[i].Empty {
				continue
			}
		} else if !probes[i].Reachable {
			continue
		}
		existing, listErr := s.fileRepo.GetByFolderAndPathPrefix(ctx, folder.ID, root)
		if listErr != nil {
			return false, false, fmt.Errorf("listing existing %s files for %q: %w", mediaKind, root, listErr)
		}
		if mediaKind == librarykind.FormatAudiobook || mediaKind == librarykind.FormatEbook {
			existing = slices.DeleteFunc(existing, func(file *models.MediaFile) bool {
				return isOtherBookFormatFile(folder, mediaKind, file.FilePath)
			})
		}
		if len(existing) > 0 {
			needsConfirmation = true
			break
		}
	}
	if !needsConfirmation {
		return false, false, nil
	}
	var guard ebookCleanupGuardRepo
	if s.folderRepo != nil {
		guard = s.folderRepo
	}
	allowed := false
	if wholeScanEmpty {
		var allowErr error
		allowed, allowErr = ebookEmptyCleanupAllowed(ctx, guard, folder.ID, fullScan)
		if allowErr != nil {
			return false, false, allowErr
		}
	} else if fullScan && guard != nil {
		var allowErr error
		allowed, allowErr = guard.ConsumeEmptyCleanupAllowance(ctx, folder.ID)
		if allowErr != nil {
			return false, false, fmt.Errorf("checking partial-root cleanup confirmation for folder %d: %w", folder.ID, allowErr)
		}
		if !allowed {
			if warnErr := guard.SetScanWarning(ctx, folder.ID,
				"dead_root",
				"One or more roots are reachable but empty while the library still has cataloged files; cleanup was skipped until deletion is confirmed.",
				time.Now().UTC(),
			); warnErr != nil {
				return false, false, fmt.Errorf("recording partial-root warning for folder %d: %w", folder.ID, warnErr)
			}
		}
	}
	if !allowed {
		slog.WarnContext(ctx, mediaKind+" scan: empty roots still have cataloged files; cleanup requires confirmation",
			"component", "scanner", "folder_id", folder.ID, "full_scan", fullScan)
	}
	return allowed, wholeScanEmpty && !allowed, nil
}

// reconcileEbookScan applies the post-walk safety policy and then performs
// missing-file reconciliation for the roots that walked cleanly. inventoryAt is
// the database time the scan took before walking (scanInventoryTime).
func (s *Scanner) reconcileEbookScan(ctx context.Context, folder *models.MediaFolder, scans []ebookRootScan, inventoryAt time.Time, seenPaths map[string]bool, fullScan bool, warning catalog.ScanWarning, result *ScanResult) error {
	if folder != nil {
		defer s.reconcileMissingEbookEnrichment(ctx, folder.ID)
	}
	walkFailures := 0
	var protectedRoots []string
	for _, scan := range scans {
		walkFailures += len(scan.walkFailures)
		if scan.rootErr != nil {
			walkFailures++
		}
		if scan.failed() {
			protectedRoots = append(protectedRoots, scan.root)
		}
	}
	// Set this before cleanup so stronger empty/dead-root warnings take
	// precedence. A partial inventory must never clear its warning below.
	if err := s.setPartialWalkWarning(ctx, folder.ID, walkFailures, !fullScan); err != nil {
		return err
	}
	reconcileRoots, _ := splitEbookReconcileRoots(scans)
	if len(reconcileRoots) == 0 {
		allFailed := len(scans) > 0
		for i := range scans {
			if !scans[i].failed() {
				allFailed = false
				break
			}
		}
		if allFailed {
			slog.WarnContext(ctx, "ebook scan: every root walk failed; skipping missing-file reconciliation", "component", "scanner",
				"folder_id", folder.ID,
			)
		}
		return nil
	}
	if s.fileRepo == nil || s.libraryRepo == nil {
		return nil
	}

	confirmedCleanup, blockAll, err := s.emptyCleanupDecision(
		ctx, folder, reconcileRoots, seenPaths, fullScan, "ebook",
	)
	if err != nil {
		return err
	}
	if blockAll {
		return s.setPartialWalkWarning(ctx, folder.ID, walkFailures, true)
	}

	if err := s.reconcileMissingEbookFiles(ctx, folder, reconcileRoots, inventoryAt, seenPaths, protectedRoots, confirmedCleanup, fullScan, result); err != nil {
		return err
	}
	if walkFailures > 0 {
		return s.setPartialWalkWarning(ctx, folder.ID, walkFailures, true)
	}
	if fullScan && s.folderRepo != nil {
		// The cleanup either ran with files present or was explicitly
		// confirmed; any prior empty-root warning is stale now.
		if err := s.folderRepo.UpdateScanWarningIfUnchanged(ctx, folder.ID, warning, catalog.ScanWarning{}); err != nil {
			return fmt.Errorf("clearing scan warning for folder %d: %w", folder.ID, err)
		}
	}
	return nil
}

// reconcileMissingEbookFiles mirrors the video/audio scan cleanup: DB files
// under the scanned roots that were not seen on disk are marked missing,
// except rows written since inventoryAt, which belong to a scan that walked
// later. The folder trash is optionally emptied, and library memberships are
// reconciled so items with no remaining files are removed (renames therefore
// converge on the newly indexed path instead of leaving a stale duplicate item).
// It adds the files it newly marked missing and the rows its sweep removed to
// result.
func (s *Scanner) reconcileMissingEbookFiles(ctx context.Context, folder *models.MediaFolder, roots []string, inventoryAt time.Time, seenPaths map[string]bool, protectedRoots []string, confirmedCleanup, fullScan bool, result *ScanResult) error {
	if s.fileRepo == nil || s.libraryRepo == nil || len(roots) == 0 {
		return nil
	}

	// Protect unreachable and suspect-empty configured roots before marking,
	// as the audiobook and movie/series pipelines do, so a lost mount cannot
	// remove its books through membership reconciliation.
	protectedRoots, err := s.sweepProtectedRoots(ctx, folder, confirmedCleanup, protectedRoots)
	if err != nil {
		return err
	}

	now := time.Now().UTC()
	missing := 0
	for _, root := range roots {
		existing, err := s.fileRepo.ListScanPresenceWrittenBefore(ctx, folder.ID, root, inventoryAt)
		if err != nil {
			return fmt.Errorf("listing existing ebook files for %q: %w", root, err)
		}
		for _, mf := range existing {
			if seenPaths[mf.FilePath] || pathWithinAnyRoot(mf.FilePath, protectedRoots) ||
				isOtherBookFormatFile(folder, librarykind.FormatEbook, mf.FilePath) {
				continue
			}
			if mf.MissingSince == nil {
				err := s.markFileMissing(ctx, folder, librarykind.FormatEbook, mf.ID, mf.FilePath, now, inventoryAt)
				if errors.Is(err, catalog.ErrFormatNotShown) {
					return nil
				}
				if errors.Is(err, ErrFileNotFound) {
					// Another scan wrote, relinked, or deleted the row since it
					// was listed. It is no longer this scan's to mark.
					continue
				}
				if err != nil {
					slog.ErrorContext(ctx, "ebook scan: failed to mark file missing", "component", "scanner",
						"folder_id", folder.ID,
						"path", mf.FilePath,
						"error", err,
					)
					continue
				}
				result.Missing++
			}
			missing++
		}
	}

	var trashed, removedMemberships, deletedItems int
	if librarykind.IsBooks(folder.Type) {
		trashed, removedMemberships, deletedItems, err = s.sweepMissingBooks(ctx, folder, &catalog.BookCleanupScope{
			Full: fullScan, Roots: roots, SeenPaths: seenPaths, ProtectedRoots: protectedRoots,
			Format: librarykind.FormatEbook,
		})
	} else {
		trashed, removedMemberships, deletedItems, err = s.sweepMissingWithProtectedRoots(ctx, folder, protectedRoots)
	}
	result.FilesDeleted += trashed
	result.MembershipsRemoved += removedMemberships
	result.ItemsDeleted += deletedItems
	if trashed > 0 {
		slog.InfoContext(ctx, "ebook scan: emptied trash", "component", "scanner", "folder_id", folder.ID, "deleted", trashed)
	}
	if err != nil {
		return err
	}
	if missing > 0 || removedMemberships > 0 || deletedItems > 0 {
		slog.InfoContext(ctx, "ebook scan: reconciled missing files", "component", "scanner",
			"folder_id", folder.ID, "missing", missing,
			"memberships_removed", removedMemberships, "items_deleted", deletedItems)
	}
	return nil
}

func reportEbookScanProgress(ctx context.Context, folderID int, total, processed, failed, skipped int) {
	reportProgress(ctx, ProgressUpdate{
		Phase:           "ebook_scan",
		Message:         fmt.Sprintf("Scanning ebooks in folder %d", folderID),
		CurrentScope:    strconv.Itoa(folderID),
		TotalFiles:      total,
		FilesDiscovered: total,
		FilesProcessed:  processed,
		Errors:          failed,
		Unchanged:       skipped,
	})
}

// reconcileEbookFileWithSkipState indexes one ebook file, or skips it when it
// is unchanged. A non-nil files counts the file when its row is written.
func (s *Scanner) reconcileEbookFileWithSkipState(ctx context.Context, folder *models.MediaFolder, candidate ebookScanCandidate, skipped *int64, files *bookFileCounts, groupLocks *ebookGroupLocks) error {
	filePath, skipState := candidate.path, candidate.skipState
	info, err := fspath.Stat(filePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("stat ebook file %s: %w", filePath, err)
	}
	size := info.Size()
	modifiedAt := normalizeFileModifiedAt(info.ModTime())
	if sidecarPath := ebookOPFSidecarPath(filePath); sidecarPath != "" {
		if sidecarInfo, statErr := fspath.Stat(sidecarPath); statErr == nil {
			sidecarModifiedAt := normalizeFileModifiedAt(sidecarInfo.ModTime())
			if sidecarModifiedAt.After(modifiedAt) {
				modifiedAt = sidecarModifiedAt
			}
		}
	}

	var isUnchanged bool
	var skipErr error
	if skipState != nil {
		_, isUnchanged = unchangedEbookFile(skipState[filePath], filePath, size, modifiedAt)
	} else {
		_, isUnchanged, skipErr = s.ebookFileShouldSkip(ctx, folder, filePath, size, modifiedAt)
	}
	if skipErr != nil {
		slog.WarnContext(ctx, "ebook scan: skip-check failed, falling through", "component", "scanner",
			"folder_id", folder.ID,
			"path", filePath,
			"error", skipErr,
		)
	} else if isUnchanged && s.confirmUnchangedFiles(ctx, folder.ID, []string{filePath}) {
		// New or changed books (in either format), and metadata enrichment,
		// perform linking. Unchanged unlinked books need no candidate search.
		atomic.AddInt64(skipped, 1)
		return nil
	}

	parsed, err := parseEbookFile(filePath)
	if err != nil {
		return fmt.Errorf("parse ebook file %s: %w", filePath, err)
	}
	if parsed.Title == "" {
		parsed.Title = ebookDisplayTitleFromPath(filePath)
	}
	if len(parsed.Authors) == 0 {
		if author := ebookAuthorFromPath(filePath); author != "" {
			parsed.Authors = []string{author}
			// A path-derived title carries the same " - Author" suffix; drop it
			// so the title, group key, and enrichment query stay clean. Compare
			// normalized so case/spacing variants (e.g. "a. f.  carter") match
			// the recovered author and don't leave a duplicated suffix.
			if idx := strings.LastIndex(parsed.Title, " - "); idx >= 0 {
				suffixAuthor := strings.TrimSpace(parsed.Title[idx+len(" - "):])
				if normalizeEbookIdentityPart(suffixAuthor) == normalizeEbookIdentityPart(author) {
					parsed.Title = strings.TrimSpace(parsed.Title[:idx])
				}
			}
		}
	}

	err = pgx.BeginFunc(ctx, s.fileRepo.Pool(), func(tx pgx.Tx) error {
		return catalog.LockShownFormatTx(ctx, tx, folder.ID, librarykind.FormatEbook)
	})
	if errors.Is(err, catalog.ErrFormatNotShown) {
		return nil
	}
	if err != nil {
		return err
	}

	groupKey := ebookContentGroupKey(&parsed, filePath)
	group := groupLocks.mutex(groupKey)
	group.Lock()
	defer group.Unlock()

	var probes *ebookMoveProbes
	if groupLocks == nil {
		probes = new(ebookMoveProbes)
	} else {
		probes = &groupLocks.moveProbes
	}
	file := buildEbookMediaFile(folder, "", filePath, size, modifiedAt, &parsed, groupKey)
	contentID, ambiguous, err := s.relinkMovedEbook(ctx, folder, file, group, probes)
	if err != nil {
		return fmt.Errorf("relink moved ebook: %w", err)
	}
	moved := contentID != ""
	if candidate.companion && !moved && !ambiguous {
		return nil
	}
	var curated bool
	if moved {
		files.wrote(false)
		curated, err = updateExistingEbookMediaItem(ctx, s.itemRepo, s.itemRepo, contentID, &parsed)
	} else {
		itemKey := groupKey
		if ambiguous {
			// A sibling format must not pick one of the ambiguous items.
			itemKey = ""
		}
		contentID, curated, err = s.upsertEbookMediaItem(ctx, folder.ID, filePath, &parsed, itemKey)
	}
	if err != nil {
		return fmt.Errorf("upsert ebook item: %w", err)
	}
	if !moved { // relinkMovedEbook wrote the row of a moved file
		if err := s.upsertEbookMediaFile(ctx, folder, contentID, filePath, size, modifiedAt, &parsed, groupKey, files); err != nil {
			return fmt.Errorf("upsert ebook file: %w", err)
		}
	}
	if err := applyEbookLocalCover(ctx, s.itemRepo, s.imageCacher, contentID, filePath, &parsed); err != nil {
		slog.WarnContext(ctx, "ebook scan: local cover upload failed", "component", "scanner",
			"folder_id", folder.ID,
			"content_id", contentID,
			"path", filePath,
			"error", err,
		)
	}
	if err := s.upsertEbookPeople(ctx, contentID, &parsed, curated); err != nil {
		return fmt.Errorf("upsert ebook people: %w", err)
	}
	if err := s.upsertEbookSeries(ctx, contentID, &parsed, curated); err != nil {
		return fmt.Errorf("upsert ebook series: %w", err)
	}
	if !moved {
		if err := insertEbookLibraryMembership(ctx, s.fileRepo.Pool(), contentID, folder.ID); err != nil {
			return fmt.Errorf("upsert ebook library membership: %w", err)
		}
	}
	if parsed.ISBN != "" {
		if err := insertEbookISBNProviderID(ctx, s.fileRepo.Pool(), contentID, parsed.ISBN); err != nil {
			return fmt.Errorf("upsert ebook ISBN provider id: %w", err)
		}
	}
	if err := s.enqueueEbookEnrichment(ctx, contentID); err != nil {
		return fmt.Errorf("enqueue ebook enrichment: %w", err)
	}
	s.autoLinkLiteraryWork(ctx, contentID)
	slog.InfoContext(ctx, "ebook scan: indexed", "component", "scanner",
		"folder_id", folder.ID,
		"content_id", contentID,
		"title", parsed.Title,
		"authors", parsed.Authors,
		"path", filePath,
	)
	return nil
}

const ebookEnrichmentPriority = 100
const ebookEnrichmentReconcileLimit = 500

func (s *Scanner) enqueueEbookEnrichment(ctx context.Context, contentID string) error {
	if s == nil || s.ebookEnrichmentQueue == nil || strings.TrimSpace(contentID) == "" {
		return nil
	}
	if err := s.ebookEnrichmentQueue.Enqueue(ctx, contentID, ebookEnrichmentPriority); err != nil {
		slog.WarnContext(ctx, "ebook scan: metadata enrichment enqueue failed",
			"component", "scanner",
			"content_id", contentID,
			"error", err,
		)
	}
	return nil
}

func (s *Scanner) reconcileMissingEbookEnrichment(ctx context.Context, folderID int) {
	if s == nil || s.ebookEnrichmentQueue == nil || folderID <= 0 {
		return
	}
	reconciled, inspected, wrapped, err := s.ebookEnrichmentQueue.ReconcileMissing(
		ctx,
		folderID,
		ebookEnrichmentPriority,
		ebookEnrichmentReconcileLimit,
	)
	if err != nil {
		slog.WarnContext(ctx, "ebook scan: metadata enrichment reconciliation failed",
			"component", "scanner",
			"folder_id", folderID,
			"limit", ebookEnrichmentReconcileLimit,
			"error", err,
		)
		return
	}
	if reconciled > 0 {
		slog.InfoContext(ctx, "ebook scan: repaired missing metadata enrichment jobs",
			"component", "scanner",
			"folder_id", folderID,
			"reconciled", reconciled,
		)
	}
	slog.DebugContext(ctx, "ebook scan: metadata enrichment reconciliation window complete",
		"component", "scanner",
		"folder_id", folderID,
		"inspected", inspected,
		"reconciled", reconciled,
		"wrapped", wrapped,
	)
}

func (s *Scanner) autoLinkLiteraryWork(ctx context.Context, contentID string) {
	if s == nil || s.literaryWorkLinker == nil || strings.TrimSpace(contentID) == "" {
		return
	}
	workID, linked, err := s.literaryWorkLinker.AutoLinkContent(ctx, contentID)
	if err != nil {
		slog.WarnContext(ctx, "literary work auto-link failed", "component", "scanner", "content_id", contentID, "error", err)
		return
	}
	if linked {
		slog.InfoContext(ctx, "literary work auto-linked", "component", "scanner", "content_id", contentID, "work_id", workID)
	}
}

func (s *Scanner) ebookFileShouldSkip(ctx context.Context, folder *models.MediaFolder, filePath string, size int64, modifiedAt time.Time) (string, bool, error) {
	if s.fileRepo == nil || s.itemRepo == nil {
		return "", false, nil
	}
	state, err := s.fileRepo.loadEbookSkipState(ctx, folder.ID, []string{filePath})
	if err != nil {
		return "", false, err
	}
	contentID, unchanged := unchangedEbookFile(state[filePath], filePath, size, modifiedAt)
	return contentID, unchanged, nil
}

// upsertEbookMediaItem resolves or creates the media item for the file and
// reports whether the item's metadata is curated (provider-matched), in which
// case dependent writes (people, series) must be fill-empty only.
func (s *Scanner) upsertEbookMediaItem(ctx context.Context, folderID int, filePath string, book *parsedEbook, groupKey string) (string, bool, error) {
	if s.itemRepo == nil {
		return "", false, fmt.Errorf("itemRepo not configured on Scanner")
	}
	if s.fileRepo == nil {
		return "", false, fmt.Errorf("fileRepo not configured on Scanner")
	}

	existingID, err := s.fileRepo.FindContentIDByRootPath(ctx, folderID, filePath, "ebook")
	if err != nil {
		return "", false, fmt.Errorf("find ebook by root path: %w", err)
	}
	if existingID != "" {
		curated, err := updateExistingEbookMediaItem(ctx, s.itemRepo, s.itemRepo, existingID, book)
		if err != nil {
			return "", false, err
		}
		return existingID, curated, nil
	}
	if existing := s.findEbookByFilePath(ctx, filePath); existing != nil {
		if ebookItemHasCuratedMetadata(existing) {
			return existing.ContentID, true, nil
		}
		applyEbookToMediaItem(existing, book)
		if err := s.itemRepo.Upsert(ctx, existing); err != nil {
			return "", false, err
		}
		return existing.ContentID, false, nil
	}
	if existing := s.findEbookByContentGroupKey(ctx, folderID, groupKey, book.Format, filePath); existing != nil {
		// The sibling file joins the group either way, but curated metadata
		// on a provider-matched item must not be clobbered by whatever this
		// file happens to embed.
		if ebookItemHasCuratedMetadata(existing) {
			return existing.ContentID, true, nil
		}
		applyEbookToMediaItem(existing, book)
		if err := s.itemRepo.Upsert(ctx, existing); err != nil {
			return "", false, err
		}
		return existing.ContentID, false, nil
	}
	contentID, err := resolveEbookMediaItem(ctx, s.fileRepo, s.itemRepo, folderID, filePath, book)
	if err != nil {
		return "", false, err
	}
	return contentID, false, nil
}

func resolveEbookMediaItem(
	ctx context.Context,
	rootFinder filesystemRootContentFinder,
	itemWriter filesystemMediaItemWriter,
	folderID int,
	filePath string,
	book *parsedEbook,
) (string, error) {
	if rootFinder == nil {
		return "", fmt.Errorf("root content finder not configured")
	}
	if itemWriter == nil {
		return "", fmt.Errorf("media item writer not configured")
	}
	existingID, err := rootFinder.FindContentIDByRootPath(ctx, folderID, filePath, "ebook")
	if err != nil {
		return "", fmt.Errorf("find ebook by root path: %w", err)
	}
	if existingID != "" {
		return existingID, nil
	}

	cleanTitle := strings.TrimSpace(book.Title)
	if cleanTitle == "" {
		cleanTitle = ebookDisplayTitleFromPath(filePath)
	}
	return createEbookMediaItem(ctx, itemWriter, book, cleanTitle)
}

func createEbookMediaItem(ctx context.Context, itemWriter filesystemMediaItemWriter, book *parsedEbook, cleanTitle string) (string, error) {
	id, err := idgen.NextID()
	if err != nil {
		return "", fmt.Errorf("generate content_id: %w", err)
	}
	item := &models.MediaItem{
		ContentID: id,
		Type:      "ebook",
		// Explicit "pending" (the item upsert writes the literal status, so the
		// DB default never applies): enrichment promotes it to "matched", which
		// arms ebookItemHasCuratedMetadata against file-metadata clobbering.
		Status:    "pending",
		Title:     cleanTitle,
		SortTitle: titleutil.DeriveDefaultSortTitle(cleanTitle),
		Year:      book.Year,
	}
	applyEbookToMediaItem(item, book)
	if err := itemWriter.Upsert(ctx, item); err != nil {
		return "", err
	}
	return id, nil
}

// updateExistingEbookMediaItem refreshes a known item from file metadata and
// reports whether the item's metadata is curated (and was therefore left
// untouched).
func updateExistingEbookMediaItem(ctx context.Context, itemReader filesystemMediaItemReader, itemWriter filesystemMediaItemWriter, contentID string, book *parsedEbook) (bool, error) {
	if itemReader == nil {
		return false, fmt.Errorf("media item reader not configured")
	}
	if itemWriter == nil {
		return false, fmt.Errorf("media item writer not configured")
	}
	items, err := itemReader.GetByIDs(ctx, []string{contentID})
	if err != nil {
		return false, fmt.Errorf("get ebook media item %s: %w", contentID, err)
	}
	if len(items) == 0 || items[0] == nil {
		return false, fmt.Errorf("ebook media item %s not found", contentID)
	}
	item := items[0]
	if ebookItemHasCuratedMetadata(item) {
		// A matched item's metadata was curated by a provider or a person;
		// re-parsing the file (mtime change, group-key version bump) must not
		// clobber it with embedded file metadata.
		return true, nil
	}
	applyEbookToMediaItem(item, book)
	return false, itemWriter.Upsert(ctx, item)
}

// ebookItemHasCuratedMetadata reports whether the item's metadata is owned by
// a provider match (or manual curation) and therefore must not be overwritten
// by metadata embedded in scanned files.
func ebookItemHasCuratedMetadata(item *models.MediaItem) bool {
	return item != nil && strings.EqualFold(strings.TrimSpace(item.Status), "matched")
}

// applyEbookToMediaItem copies file metadata onto the item, leaving each field
// an admin locked as it is, even when it is empty.
func applyEbookToMediaItem(item *models.MediaItem, book *parsedEbook) {
	item.Type = "ebook"
	locked := func(field int) bool { return slices.Contains(item.LockedFields, field) }
	if !locked(lockedFieldName) {
		if title := strings.TrimSpace(book.Title); title != "" {
			item.Title = title
		}
		if item.SortTitle == "" {
			item.SortTitle = titleutil.DeriveDefaultSortTitle(item.Title)
		}
	}
	if !locked(lockedFieldReleaseDates) {
		if book.Year > 0 {
			item.Year = book.Year
		}
		if !book.PublishedAt.IsZero() && item.ReleaseDate == nil {
			rd := book.PublishedAt.UTC().Format("2006-01-02")
			item.ReleaseDate = &rd
		}
	}
	if book.Description != "" && !locked(lockedFieldOverview) && (item.Overview == "" || looksLikeHTML(item.Overview)) {
		item.Overview = book.Description
	}
	if book.Publisher != "" && !locked(lockedFieldStudios) {
		item.Studios = mergeUniqueStrings(item.Studios, []string{book.Publisher})
	}
	if len(book.Genres) > 0 && !locked(lockedFieldGenres) {
		item.Genres = mergeUniqueStrings(item.Genres, book.Genres)
	}
	if book.Language != "" && item.OriginalLanguage == "" {
		item.OriginalLanguage = book.Language
	}
}

func (s *Scanner) findEbookByFilePath(ctx context.Context, filePath string) *models.MediaItem {
	if s.fileRepo == nil {
		return nil
	}
	var existingID string
	err := s.fileRepo.Pool().QueryRow(ctx, `
		SELECT mf.content_id
		FROM media_files mf
		JOIN media_items mi ON mi.content_id = mf.content_id
		WHERE mf.file_path = $1
		  AND mi.type = 'ebook'
		LIMIT 1
	`, filePath).Scan(&existingID)
	if err != nil || existingID == "" {
		return nil
	}
	items, err := s.itemRepo.GetByIDs(ctx, []string{existingID})
	if err != nil || len(items) == 0 {
		return nil
	}
	return items[0]
}

// findEbookByContentGroupKey locates an existing item that a sibling format of
// the same book should join. Grouping merges *different* formats only: an item
// that already owns another file of the same format is excluded, so two
// distinct books whose sparse metadata collides on the same key (e.g. every
// volume carrying the series name as its title) stay separate items instead of
// silently merging.
func (s *Scanner) findEbookByContentGroupKey(ctx context.Context, folderID int, groupKey string, format string, filePath string) *models.MediaItem {
	if s.fileRepo == nil || s.itemRepo == nil || strings.TrimSpace(groupKey) == "" {
		return nil
	}
	var existingID string
	err := s.fileRepo.Pool().QueryRow(ctx, `
		SELECT mf.content_id
		FROM media_files mf
		JOIN media_items mi ON mi.content_id = mf.content_id
		WHERE mf.media_folder_id = $1
		  AND mf.group_key_version = $2
		  AND mf.content_group_key = $3
		  AND mf.missing_since IS NULL
		  AND mi.type = 'ebook'
		  AND NOT EXISTS (
			SELECT 1 FROM media_files dup
			WHERE dup.content_id = mf.content_id
			  AND dup.missing_since IS NULL
			  AND lower(dup.container) = lower($4)
			  AND dup.file_path <> $5
		  )
		ORDER BY CASE WHEN lower(trim(mi.status)) = 'matched' THEN 0 ELSE 1 END,
		         mf.id ASC
		LIMIT 1
	`, folderID, ebookGroupKeyVersion, groupKey, format, filePath).Scan(&existingID)
	if err != nil || existingID == "" {
		return nil
	}
	items, err := s.itemRepo.GetByIDs(ctx, []string{existingID})
	if err != nil || len(items) == 0 {
		return nil
	}
	return items[0]
}

// ebookGroupKeyVersion versions the ebookContentGroupKey scheme. Bump it
// whenever the key shape changes so rows keyed under an older scheme are
// reprocessed and re-keyed (see ebookFileShouldSkip) instead of silently never
// matching sibling-format lookups again.
const ebookGroupKeyVersion = 2

// upsertEbookMediaFile writes the book's file row and counts it in files, as
// added when the write inserted it. The upsert runs in a statement of its own
// and leaves created_at alone on a row it updates, so only an inserted row
// carries the same created_at and updated_at.
func (s *Scanner) upsertEbookMediaFile(ctx context.Context, folder *models.MediaFolder, contentID string, filePath string, size int64, modifiedAt time.Time, book *parsedEbook, groupKey string, files *bookFileCounts) error {
	mf := buildEbookMediaFile(folder, contentID, filePath, size, modifiedAt, book, groupKey)
	stored, err := s.fileRepo.Upsert(ctx, mf)
	if err != nil {
		return fmt.Errorf("upsert media file %s: %w", filePath, err)
	}
	files.wrote(stored != nil && stored.CreatedAt.Equal(stored.UpdatedAt))
	return nil
}

// bookFileCounts counts the files an ebook or manga scan wrote, in
// ScanResult's units: added files had no row before the write, updated files
// had one. Workers update it concurrently; a nil receiver counts nothing.
type bookFileCounts struct {
	added, updated atomic.Int64
}

// wrote records one written file, added when its row is new.
func (c *bookFileCounts) wrote(added bool) {
	if c == nil {
		return
	}
	if added {
		c.added.Add(1)
	} else {
		c.updated.Add(1)
	}
}

// addTo adds the written files, and the skipped count as unchanged files, to
// result.
func (c *bookFileCounts) addTo(result *ScanResult, skipped *int64) {
	result.New += int(c.added.Load())
	result.Updated += int(c.updated.Load())
	result.Unchanged += int(atomic.LoadInt64(skipped))
}

func buildEbookMediaFile(folder *models.MediaFolder, contentID string, filePath string, size int64, modifiedAt time.Time, book *parsedEbook, groupKey string) models.MediaFile {
	return models.MediaFile{
		ContentID:          contentID,
		MediaFolderID:      folder.ID,
		CanonicalRootPath:  filePath,
		ObservedRootPath:   filePath,
		ContentGroupKey:    groupKey,
		GroupKeyVersion:    ebookGroupKeyVersion,
		BaseTitle:          book.Title,
		BaseYear:           book.Year,
		BaseType:           "ebook",
		IdentityConfidence: ebookIdentityConfidence(book),
		FilePath:           filePath,
		FileSize:           size,
		FileModifiedAt:     &modifiedAt,
		Container:          book.Format,
		Duration:           book.PageCount,
		ProbeSource:        "local",
	}
}

func ebookContentGroupKey(book *parsedEbook, filePath string) string {
	if book != nil {
		if isbn := normalizeEbookISBN(book.ISBN); isbn != "" {
			return "ebook:isbn:" + isbn
		}
	}

	title := ""
	authors := []string(nil)
	if book != nil {
		title = strings.TrimSpace(book.Title)
		authors = book.Authors
	}
	if title == "" {
		title = ebookDisplayTitleFromPath(filePath)
	}
	normalizedTitle := normalizeEbookIdentityPart(title)
	if normalizedTitle == "" {
		cleanPath := strings.TrimSpace(filepath.Clean(filePath))
		if cleanPath == "." {
			return ""
		}
		return "ebook:path:" + cleanPath
	}

	normalizedAuthors := make([]string, 0, len(authors))
	seenAuthors := make(map[string]struct{}, len(authors))
	for _, author := range authors {
		normalized := normalizeEbookIdentityPart(author)
		if normalized == "" {
			continue
		}
		if _, ok := seenAuthors[normalized]; ok {
			continue
		}
		seenAuthors[normalized] = struct{}{}
		normalizedAuthors = append(normalizedAuthors, normalized)
	}
	sort.Strings(normalizedAuthors)
	if len(normalizedAuthors) > 0 {
		return "ebook:title_author:" + normalizedTitle + "|" + strings.Join(normalizedAuthors, ",")
	}

	dir := strings.TrimSpace(filepath.Clean(filepath.Dir(filePath)))
	if dir == "." {
		dir = ""
	}
	return "ebook:title:" + normalizedTitle + "|dir:" + normalizeEbookIdentityPart(dir)
}

func ebookTitleFromPath(filePath string) string {
	base := filepath.Base(filePath)
	if base == "." || base == string(filepath.Separator) {
		return ""
	}
	// ".fb2.zip" is a double extension that filepath.Ext (and the
	// normalized ".fbz" format token) would leave half-stripped.
	if strings.HasSuffix(strings.ToLower(base), ".fb2.zip") {
		return base[:len(base)-len(".fb2.zip")]
	}
	return strings.TrimSuffix(base, filepath.Ext(base))
}

// ebookDisplayTitleFromPath is ebookTitleFromPath as text for people: a
// non-UTF-8 file name reads through fspath.Display, so the title and the
// group key built from it never hold reserved code points.
func ebookDisplayTitleFromPath(filePath string) string {
	return fspath.Display(ebookTitleFromPath(filePath))
}

// ebookAuthorFromPath recovers an author for libraries that shelve books as
// ".../<Author>/<Title>/<Title> - <Author>.ext" but embed no author in the file
// (common for PDF/MOBI/AZW3). It returns a value only when two independent path
// signals agree: the grandparent directory name and the filename's trailing
// " - X" segment. Authorless layouts — magazines, language courses, flat dumps —
// satisfy neither or only one signal, so they never get a junk author that would
// poison the enrichment search.
func ebookAuthorFromPath(filePath string) string {
	base := ebookDisplayTitleFromPath(filePath)
	idx := strings.LastIndex(base, " - ")
	if idx < 0 {
		return ""
	}
	fromName := strings.TrimSpace(base[idx+len(" - "):])
	if fromName == "" {
		return ""
	}
	grandparent := strings.TrimSpace(fspath.Display(filepath.Base(filepath.Dir(filepath.Dir(filePath)))))
	switch grandparent {
	case "", ".", string(filepath.Separator):
		return ""
	}
	if normalizeEbookIdentityPart(fromName) != normalizeEbookIdentityPart(grandparent) {
		return ""
	}
	// Position alone cannot tell author from title: some libraries shelve
	// books as "<Title>/<Author>/<Author> - <Title>" (inverted) which also
	// satisfies the grandparent==suffix check and would assign the title as
	// the author. Require the candidate to look like a person name; series and
	// title folders ("De legenden van de Alfen") fail this and are rejected.
	if !looksLikePersonName(grandparent) {
		return ""
	}
	// Return the directory form, which carries canonical casing ("A. F. Carter"
	// rather than a lowercased filename suffix).
	return grandparent
}

// looksLikePersonName reports whether value is shaped like an author name. A
// "Last, First" comma form is accepted outright; otherwise every token must be
// capitalized or a known name particle (van, de, von, ...). Title/series
// strings contain lowercase content words and so are rejected.
func looksLikePersonName(value string) bool {
	value = strings.TrimSpace(value)
	if value == "" {
		return false
	}
	if strings.ContainsAny(value, "0123456789") {
		return false
	}
	if strings.Contains(value, ",") {
		return true
	}
	particles := map[string]struct{}{
		"van": {}, "von": {}, "de": {}, "der": {}, "den": {}, "het": {}, "di": {},
		"da": {}, "del": {}, "della": {}, "la": {}, "le": {}, "el": {}, "du": {},
		"dos": {}, "das": {}, "bin": {}, "al": {}, "ter": {}, "te": {}, "ten": {},
		"op": {}, "'t": {},
	}
	hasUpper := false
	for _, token := range strings.Fields(value) {
		r := []rune(token)[0]
		if unicode.IsUpper(r) {
			hasUpper = true
			continue
		}
		if _, ok := particles[strings.ToLower(token)]; ok {
			continue
		}
		return false
	}
	return hasUpper
}

// normalizeEbookIdentityPart folds value for identity comparison. value may
// be an fspath-encoded path part; it is read through fspath.Display first so
// escaped bytes count as letters instead of being dropped.
func normalizeEbookIdentityPart(value string) string {
	value = strings.ToLower(strings.TrimSpace(fspath.Display(value)))
	var b strings.Builder
	previousSpace := false
	for _, r := range value {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
			previousSpace = false
			continue
		}
		if unicode.IsSpace(r) || r == '&' || r == '-' || r == '_' || r == ':' || r == '/' || r == '\\' || r == ',' || r == '.' {
			if b.Len() > 0 && !previousSpace {
				b.WriteByte(' ')
				previousSpace = true
			}
		}
	}
	return strings.TrimSpace(b.String())
}

type ebookGroupLocks struct {
	mu         sync.Mutex
	locks      map[string]*sync.Mutex
	moveProbes ebookMoveProbes
}

func newEbookGroupLocks() *ebookGroupLocks {
	return &ebookGroupLocks{locks: make(map[string]*sync.Mutex)}
}

func (l *ebookGroupLocks) lock(key string) func() {
	group := l.mutex(key)
	group.Lock()
	return group.Unlock
}

func (l *ebookGroupLocks) mutex(key string) *sync.Mutex {
	if l == nil || strings.TrimSpace(key) == "" {
		return new(sync.Mutex)
	}
	l.mu.Lock()
	groupLock := l.locks[key]
	if groupLock == nil {
		groupLock = &sync.Mutex{}
		l.locks[key] = groupLock
	}
	l.mu.Unlock()

	return groupLock
}

// localEbookPosterPrefix mirrors the storage layout produced by
// imagecache.CacheEbookCover ("local/ebooks/{contentID}/poster/..."); it marks
// posters this pipeline owns and is therefore allowed to refresh.
const localEbookPosterPrefix = "local/ebooks/"

type ebookCoverMetadataStore interface {
	GetPoster(ctx context.Context, contentID string) (posterPath string, posterThumbhash string, err error)
	SetLocalPoster(ctx context.Context, contentID, posterPath, thumbhash, localPrefix string) (bool, error)
}

// applyEbookLocalCover records the best locally available cover for the file:
// a sidecar image that belongs to this book wins over the embedded cover, and
// exactly one cover is applied per reconcile. A sidecar discovery error does
// not block the embedded fallback.
func applyEbookLocalCover(ctx context.Context, store ebookCoverMetadataStore, cacher ebookCoverCacher, contentID string, ebookFilePath string, book *parsedEbook) error {
	if store == nil || cacher == nil || contentID == "" {
		return nil
	}
	var data []byte
	var sidecarErr error
	if ebookFilePath != "" {
		cover, _, err := findSidecarBookCover(ebookFilePath)
		if err != nil {
			sidecarErr = err
		} else if cover != nil {
			data = cover.Bytes
		}
	}
	if len(data) == 0 && book != nil && book.Cover != nil {
		data = book.Cover.Bytes
	}
	if len(data) == 0 {
		return sidecarErr
	}
	return errors.Join(sidecarErr, cacheEbookCoverBytes(ctx, store, cacher, contentID, data))
}

func cacheEbookCoverBytes(ctx context.Context, store ebookCoverMetadataStore, cacher ebookCoverCacher, contentID string, data []byte) error {
	if len(data) == 0 {
		return nil
	}
	existingPath, existingThumbhash, err := store.GetPoster(ctx, contentID)
	if err != nil {
		return fmt.Errorf("get ebook poster for cover: %w", err)
	}
	existingPath = strings.TrimSpace(existingPath)
	if existingPath != "" {
		// Provider or manually applied artwork always wins over scan covers.
		if !strings.HasPrefix(existingPath, localEbookPosterPrefix) {
			return nil
		}
		// Re-extracted bytes of an unchanged cover hash identically; skip
		// the variant regeneration and upload churn. A replaced cover hashes
		// differently and falls through to refresh the stale poster.
		if thumbhash, err := imageutil.Thumbhash(data); err == nil && thumbhash == existingThumbhash {
			return nil
		}
	}
	posterPath, thumbhash, err := cacher.CacheEbookCover(ctx, data, contentID)
	if err != nil {
		return err
	}
	if _, err := store.SetLocalPoster(ctx, contentID, posterPath, thumbhash, localEbookPosterPrefix); err != nil {
		return fmt.Errorf("set ebook local poster: %w", err)
	}
	return nil
}

var sidecarCoverNames = []string{"cover", "folder", "front", "poster", "thumbnail"}
var sidecarCoverExtensions = []string{".jpg", ".jpeg", ".png", ".webp", ".avif", ".gif", ".bmp"}

// findSidecarBookCover looks for cover art next to the ebook file. An image
// named after the book file always belongs to it; the generic artwork names
// (cover.jpg, folder.png, ...) are trusted only when this is the directory's
// sole ebook, so one cover.jpg in a flat multi-book folder is not applied to
// every book in it.
func findSidecarBookCover(ebookFilePath string) (*parsedEbookCover, string, error) {
	if ebookFilePath == "" {
		return nil, "", nil
	}
	entries, err := fspath.ReadDir(filepath.Dir(ebookFilePath))
	if err != nil {
		return nil, "", err
	}
	byName := make(map[string]string, len(entries))
	ebookCount := 0
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		if SupportsEbookFile(entry.Name()) {
			ebookCount++
		}
		byName[strings.ToLower(entry.Name())] = filepath.Join(filepath.Dir(ebookFilePath), entry.Name())
	}

	var candidates []string
	if base := strings.ToLower(ebookTitleFromPath(ebookFilePath)); base != "" {
		for _, ext := range sidecarCoverExtensions {
			candidates = append(candidates, base+ext)
		}
	}
	if ebookCount <= 1 {
		for _, name := range sidecarCoverNames {
			for _, ext := range sidecarCoverExtensions {
				candidates = append(candidates, name+ext)
			}
		}
	}
	for _, candidate := range candidates {
		path := byName[candidate]
		if path == "" {
			continue
		}
		data, err := readSidecarCover(path)
		if err != nil {
			return nil, path, err
		}
		return &parsedEbookCover{
			ContentType: ebookImageContentType(path),
			Bytes:       data,
		}, path, nil
	}
	return nil, "", nil
}

func readSidecarCover(path string) ([]byte, error) {
	file, err := fspath.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if info.Size() > maxEPUBMetadataEntrySize {
		return nil, fmt.Errorf("sidecar cover too large: %s", path)
	}
	data, err := io.ReadAll(io.LimitReader(file, maxEPUBMetadataEntrySize+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxEPUBMetadataEntrySize {
		return nil, fmt.Errorf("sidecar cover too large: %s", path)
	}
	if len(data) == 0 {
		return nil, fmt.Errorf("sidecar cover empty: %s", path)
	}
	return data, nil
}

func insertEbookLibraryMembership(ctx context.Context, exec ebookSQLExecutor, contentID string, folderID int) error {
	_, err := exec.Exec(ctx, `
		INSERT INTO media_item_libraries (content_id, media_folder_id, first_seen_at)
		VALUES ($1, $2, NOW())
		ON CONFLICT (content_id, media_folder_id) DO NOTHING
	`, contentID, folderID)
	return err
}

func insertEbookISBNProviderID(ctx context.Context, exec ebookSQLExecutor, contentID string, isbn string) error {
	_, err := exec.Exec(ctx, `
		INSERT INTO media_item_provider_ids (content_id, provider, provider_id, item_type)
		VALUES ($1, 'isbn', $2, 'ebook')
		ON CONFLICT (content_id, provider) DO UPDATE SET
			provider_id = EXCLUDED.provider_id,
			updated_at = NOW()
		WHERE media_item_provider_ids.provider_id IS DISTINCT FROM EXCLUDED.provider_id
	`, contentID, isbn)
	// A different item may already own this ISBN under the (provider, provider_id)
	// unique constraint; duplicate copies must not fail the scan.
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		return nil
	}
	return err
}

type ebookCredit struct {
	Name string
	Kind models.PersonKind
}

func ebookPeopleCreditsEqual(existing []models.ItemPerson, desired []ebookCredit) bool {
	existingAuthors := make([]models.ItemPerson, 0, len(existing))
	for _, p := range existing {
		if p.Kind == models.PersonKindNarrator {
			return false
		}
		if p.Kind == models.PersonKindAuthor {
			existingAuthors = append(existingAuthors, p)
		}
	}
	if len(existingAuthors) != len(desired) {
		return false
	}
	type key struct {
		name string
		kind models.PersonKind
	}
	have := make(map[key]struct{}, len(existingAuthors))
	for _, p := range existingAuthors {
		have[key{strings.ToLower(strings.TrimSpace(p.Person.Name)), p.Kind}] = struct{}{}
	}
	for _, d := range desired {
		k := key{strings.ToLower(strings.TrimSpace(d.Name)), d.Kind}
		if _, ok := have[k]; !ok {
			return false
		}
	}
	return true
}

type ebookResolvedAuthor struct {
	ID   int64
	Name string
}

func mergeEbookPeople(existing []models.ItemPerson, authors []ebookResolvedAuthor) []models.ItemPerson {
	people := make([]models.ItemPerson, 0, len(existing)+len(authors))
	for _, p := range existing {
		if p.Kind == models.PersonKindAuthor || p.Kind == models.PersonKindNarrator {
			continue
		}
		p.SortOrder = len(people)
		people = append(people, p)
	}
	for _, author := range authors {
		people = append(people, models.ItemPerson{
			Person:    models.Person{ID: author.ID, Name: author.Name},
			Kind:      models.PersonKindAuthor,
			SortOrder: len(people),
		})
	}
	return people
}

// ebookPeopleWriteAllowed reports whether file-embedded authors may be written
// for the item. Curated (provider-matched) items are fill-empty only: file
// metadata may supply authors when the item has none, but must never replace
// provider-enriched author credits.
func ebookPeopleWriteAllowed(curated bool, existing []models.ItemPerson) bool {
	if !curated {
		return true
	}
	for _, p := range existing {
		if p.Kind == models.PersonKindAuthor {
			return false
		}
	}
	return true
}

func (s *Scanner) upsertEbookPeople(ctx context.Context, contentID string, book *parsedEbook, curated bool) error {
	if s.personRepo == nil {
		return fmt.Errorf("personRepo not configured on Scanner")
	}
	if s.itemRepo == nil {
		return fmt.Errorf("itemRepo not configured on Scanner")
	}

	var desired []ebookCredit
	for _, author := range book.Authors {
		if name := strings.TrimSpace(author); name != "" {
			desired = append(desired, ebookCredit{Name: name, Kind: models.PersonKindAuthor})
		}
	}
	if len(desired) == 0 {
		return nil
	}

	existing, err := s.itemRepo.GetPeople(ctx, contentID)
	if err != nil {
		return fmt.Errorf("get ebook people: %w", err)
	}
	if !ebookPeopleWriteAllowed(curated, existing) {
		return nil
	}
	if ebookPeopleCreditsEqual(existing, desired) {
		return nil
	}
	var locked []int
	if err := s.fileRepo.Pool().QueryRow(ctx,
		`SELECT COALESCE(locked_fields, '{}'::integer[]) FROM media_items WHERE content_id = $1`,
		contentID).Scan(&locked); err != nil {
		return fmt.Errorf("read ebook field locks: %w", err)
	}
	// The ebook enricher holds authors under either the crew or the cast lock,
	// so a rescan does too.
	if slices.Contains(locked, lockedFieldCrew) || slices.Contains(locked, lockedFieldCast) {
		return nil
	}

	authors := make([]ebookResolvedAuthor, 0, len(desired))
	for _, c := range desired {
		personID, err := s.personRepo.FindOrCreate(ctx, models.Person{Name: c.Name})
		if err != nil {
			return fmt.Errorf("find-or-create person %q: %w", c.Name, err)
		}
		authors = append(authors, ebookResolvedAuthor{ID: personID, Name: c.Name})
	}
	return s.itemRepo.ReplacePeople(ctx, contentID, mergeEbookPeople(existing, authors))
}

func (s *Scanner) upsertEbookSeries(ctx context.Context, contentID string, book *parsedEbook, curated bool) error {
	if s == nil {
		return fmt.Errorf("Scanner not configured")
	}
	if s.fileRepo == nil {
		return fmt.Errorf("fileRepo not configured on Scanner")
	}

	var currentName *string
	var currentIdx *float64
	err := s.fileRepo.Pool().QueryRow(ctx, `
		SELECT series_name, series_index FROM ebook_series WHERE content_id = $1
	`, contentID).Scan(&currentName, &currentIdx)

	plan, err := planEbookSeriesWrite(book, currentName, currentIdx, err, curated)
	if err != nil {
		return err
	}

	switch plan.Kind {
	case ebookSeriesWriteNone:
		return nil
	case ebookSeriesWriteDelete:
		if _, delErr := s.fileRepo.Pool().Exec(ctx,
			`DELETE FROM ebook_series WHERE content_id = $1`, contentID); delErr != nil {
			return fmt.Errorf("delete ebook_series row: %w", delErr)
		}
		return nil
	case ebookSeriesWriteUpsert:
		var idx any
		if plan.Index != nil {
			idx = *plan.Index
		}
		if _, err := s.fileRepo.Pool().Exec(ctx, `
		INSERT INTO ebook_series (content_id, series_name, series_index, updated_at)
		VALUES ($1, $2, $3, NOW())
		ON CONFLICT (content_id) DO UPDATE SET
			series_name  = EXCLUDED.series_name,
			series_index = EXCLUDED.series_index,
			updated_at   = NOW()
	`, contentID, plan.Name, idx); err != nil {
			return fmt.Errorf("upsert ebook_series row: %w", err)
		}
		return nil
	default:
		return fmt.Errorf("unknown ebook_series write kind: %d", plan.Kind)
	}
}

func ebookSeriesDesired(book *parsedEbook) (string, *float64) {
	if book == nil {
		return "", nil
	}
	return strings.TrimSpace(book.Series), parseSeriesIndex(book.SeriesIndex)
}

type ebookSeriesWriteKind int

const (
	ebookSeriesWriteNone ebookSeriesWriteKind = iota
	ebookSeriesWriteDelete
	ebookSeriesWriteUpsert
)

type ebookSeriesWritePlan struct {
	Kind  ebookSeriesWriteKind
	Name  string
	Index *float64
}

// planEbookSeriesWrite decides how the ebook_series row should change for
// file-embedded series metadata. fillOnly applies to curated
// (provider-matched) items: the file may supply a series when the item has
// none, but must never replace or delete an existing (provider-enriched) row.
func planEbookSeriesWrite(book *parsedEbook, currentName *string, currentIdx *float64, queryErr error, fillOnly bool) (ebookSeriesWritePlan, error) {
	if queryErr != nil {
		if !errors.Is(queryErr, pgx.ErrNoRows) {
			return ebookSeriesWritePlan{}, fmt.Errorf("query ebook_series: %w", queryErr)
		}
		currentName = nil
		currentIdx = nil
	}

	desiredName, desiredIdx := ebookSeriesDesired(book)
	if desiredName == "" {
		if currentName == nil || fillOnly {
			return ebookSeriesWritePlan{Kind: ebookSeriesWriteNone}, nil
		}
		return ebookSeriesWritePlan{Kind: ebookSeriesWriteDelete}, nil
	}

	if currentName != nil {
		if fillOnly {
			return ebookSeriesWritePlan{Kind: ebookSeriesWriteNone}, nil
		}
		if *currentName == desiredName && floatPtrEqual(currentIdx, desiredIdx) {
			return ebookSeriesWritePlan{Kind: ebookSeriesWriteNone}, nil
		}
	}

	return ebookSeriesWritePlan{
		Kind:  ebookSeriesWriteUpsert,
		Name:  desiredName,
		Index: desiredIdx,
	}, nil
}

func ebookIdentityConfidence(book *parsedEbook) string {
	if book == nil {
		return "low"
	}

	score := 0
	if book.Title != "" {
		score++
	}
	if len(book.Authors) > 0 {
		score++
	}
	if book.Year > 0 {
		score++
	}
	if book.ISBN != "" {
		score++
	}

	switch {
	case score >= 4:
		return "high"
	case score > 0:
		return "medium"
	default:
		return "low"
	}
}
