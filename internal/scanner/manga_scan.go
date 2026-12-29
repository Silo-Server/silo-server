package scanner

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/fspath"
	"github.com/Silo-Server/silo-server/internal/idgen"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/titleutil"
)

// ScanMangaFolder scans a manga library. It is a fork of ScanEbookFolder: the
// chapter files are kept as readable type='ebook' items exactly as the ebook
// pipeline does, while each file additionally find-or-creates a single
// type='manga' series item per series folder and links the chapter to it.
// The returned ScanResult counts chapter files as ScanEbookFolder's does, and
// the series it removed as deleted items.
func (s *Scanner) ScanMangaFolder(ctx context.Context, folder *models.MediaFolder) (*ScanResult, error) {
	if s == nil || folder == nil {
		return nil, errors.New("ScanMangaFolder: nil scanner or folder")
	}
	return s.scanMangaPaths(ctx, folder, folder.Paths, true)
}

// scanMangaPaths mirrors scanEbookPaths exactly (root collection, worker pool,
// missing-file reconciliation) but dispatches each file to reconcileMangaFile.
func (s *Scanner) scanMangaPaths(ctx context.Context, folder *models.MediaFolder, roots []string, fullScan bool) (*ScanResult, error) {
	if s == nil || folder == nil {
		return nil, errors.New("scanMangaPaths: nil scanner or folder")
	}
	result := &ScanResult{}
	if err := s.scanMangaPathsInto(ctx, folder, roots, fullScan, result); err != nil {
		return nil, err
	}
	return result, nil
}

// scanMangaPathsInto runs the scan for scanMangaPaths, adding its counts to
// result.
//
//nolint:funlen // scanMangaPaths' body, already over the limit, moved behind the function that returns the result
func (s *Scanner) scanMangaPathsInto(ctx context.Context, folder *models.MediaFolder, roots []string, fullScan bool, result *ScanResult) error {
	ctx = withScopedScan(ctx, fullScan)
	warning, err := s.scanWarningBeforeWalk(ctx, folder.ID, fullScan)
	if err != nil {
		return err
	}
	inventoryAt, err := s.scanInventoryTime(ctx)
	if err != nil {
		return fmt.Errorf("manga scan: %w", err)
	}
	scans, err := collectEbookRootScans(ctx, folder.ID, roots, folder.Paths)
	if err != nil {
		return err
	}
	// Every discovered file is indexed, including files under roots whose walk
	// partially failed: indexing is additive and safe, only the destructive
	// reconciliation below is restricted to cleanly walked roots.
	var candidates []string
	for i := range scans {
		candidates = append(candidates, scans[i].files...)
	}

	if len(candidates) == 0 {
		return s.reconcileMangaScan(ctx, folder, scans, inventoryAt, nil, fullScan, warning, result)
	}

	workers := ebookScanWorkers()
	slog.InfoContext(ctx, "manga scan: starting", "component", "scanner",
		"folder_id", folder.ID,
		"candidates", len(candidates),
		"workers", workers,
	)
	reportEbookScanProgress(ctx, folder.ID, len(candidates), 0, 0, 0)

	ch := make(chan mangaCandidate, workers*2)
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
	// index reports whether the scan can go on.
	index := func(candidate mangaCandidate) bool {
		if err := s.reconcileMangaFile(ctx, folder, candidate, &skipped, &files, groupLocks); err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				cancelMu.Lock()
				if cancelErr == nil {
					cancelErr = err
				}
				cancelMu.Unlock()
				return false
			}
			atomic.AddInt64(&failed, 1)
			failures.addf("%s: %w", candidate.path, err)
			slog.WarnContext(ctx, "manga scan: file failed", "component", "scanner",
				"folder_id", folder.ID,
				"path", candidate.path,
				"error", err,
			)
		}
		return true
	}
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for candidate := range ch {
				if ctx.Err() != nil || !index(candidate) {
					return
				}
				n := atomic.AddInt64(&processed, 1)
				if n%500 == 0 || n == int64(len(candidates)) {
					failedCount := atomic.LoadInt64(&failed)
					skippedCount := atomic.LoadInt64(&skipped)
					slog.InfoContext(ctx, "manga scan: progress", "component", "scanner",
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

	skips := make([]mangaSkip, len(candidates))
	next := 0
	for batch := range slices.Chunk(candidates, ebookSkipBatchSize) {
		skipState := s.loadMangaSkipState(ctx, folder.ID, batch)
		for _, p := range batch {
			candidate := mangaCandidate{path: p, skipState: skipState, skip: &skips[next]}
			next++
			select {
			case ch <- candidate:
			case <-ctx.Done():
				close(ch)
				wg.Wait()
				return ctx.Err()
			}
		}
	}
	close(ch)
	wg.Wait()
	// A batch's state is old by the time its files are checked. Check the
	// skipped chapters against the catalog again, and index one that an
	// overlapping scan rewrote, marked missing or cut off from its series.
	skips = slices.DeleteFunc(skips, func(skip mangaSkip) bool { return skip.path == "" })
	stopped := func() bool { return ctx.Err() != nil || cancelErr != nil }
	for batch := range slices.Chunk(skips, ebookSkipBatchSize) {
		if stopped() {
			break
		}
		paths := make([]string, len(batch))
		for i, skip := range batch {
			paths[i] = skip.path
		}
		skipState := s.loadMangaSkipState(ctx, folder.ID, paths)
		for _, skip := range batch {
			if stopped() {
				break
			}
			if !unchangedMangaFile(skipState[skip.path], skip) {
				atomic.AddInt64(&skipped, -1)
				index(mangaCandidate{path: skip.path})
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if cancelErr != nil {
		return cancelErr
	}

	slog.InfoContext(ctx, "manga scan: completed", "component", "scanner",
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
			return fmt.Errorf("manga scan failed for every attempted folder_id=%d: %w", folder.ID, failures.join())
		}
	}

	seenPaths := make(map[string]bool, len(candidates))
	for _, p := range candidates {
		seenPaths[p] = true
	}
	return s.reconcileMangaScan(ctx, folder, scans, inventoryAt, seenPaths, fullScan, warning, result)
}

// reconcileMangaScan runs the shared ebook missing-file reconciliation (which
// removes vanished chapters) and then deletes any type='manga' series left with
// no chapters. Series items are file-less parents reconciled by chapter count,
// not file presence — catalog.ReconcileFolderMembership deliberately skips them.
func (s *Scanner) reconcileMangaScan(ctx context.Context, folder *models.MediaFolder, scans []ebookRootScan, inventoryAt time.Time, seenPaths map[string]bool, fullScan bool, warning catalog.ScanWarning, result *ScanResult) error {
	if err := s.reconcileEbookScan(ctx, folder, scans, inventoryAt, seenPaths, fullScan, warning, result); err != nil {
		return err
	}
	deleted, err := s.deleteOrphanedMangaSeries(ctx, folder.ID)
	result.ItemsDeleted += deleted
	return err
}

// deleteOrphanedMangaSeries removes type='manga' series items in the folder that
// have no remaining linked chapters (e.g. once every chapter was deleted as
// missing). The cascade clears the now-empty library membership. It returns
// the number of series it deleted.
func (s *Scanner) deleteOrphanedMangaSeries(ctx context.Context, folderID int) (int, error) {
	if s == nil || s.fileRepo == nil {
		return 0, nil
	}
	tx, err := s.fileRepo.Pool().Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("begin orphaned manga series delete tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	rows, err := tx.Query(ctx, `
		DELETE FROM media_items mi
		WHERE mi.type = 'manga'
		  AND EXISTS (
			SELECT 1 FROM media_item_libraries mil
			WHERE mil.content_id = mi.content_id AND mil.media_folder_id = $1
		  )
		  AND NOT EXISTS (
			SELECT 1 FROM manga_chapters mc WHERE mc.series_content_id = mi.content_id
		  )
		RETURNING mi.content_id
	`, folderID)
	if err != nil {
		return 0, fmt.Errorf("deleting orphaned manga series for folder %d: %w", folderID, err)
	}
	defer rows.Close()
	var deletedIDs []string
	for rows.Next() {
		var contentID string
		if err := rows.Scan(&contentID); err != nil {
			return 0, fmt.Errorf("scanning deleted manga series id: %w", err)
		}
		deletedIDs = append(deletedIDs, contentID)
	}
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("iterating deleted manga series ids: %w", err)
	}
	if err := catalog.EnqueueSearchIndexDeletes(ctx, tx, deletedIDs); err != nil {
		return 0, fmt.Errorf("enqueueing catalog search manga series delete: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("commit orphaned manga series delete tx: %w", err)
	}
	if len(deletedIDs) > 0 {
		slog.InfoContext(ctx, "manga scan: removed orphaned series", "component", "scanner", "folder_id", folderID, "deleted", len(deletedIDs))
	}
	return len(deletedIDs), nil
}

// mangaCandidate is a chapter file to check. A nil skipState has it check the
// file's rows itself. A non-nil skip records the file when it is skipped.
type mangaCandidate struct {
	path      string
	skipState ebookSkipState
	skip      *mangaSkip
}

// mangaSkip is a chapter file as it was on disk when a scan compared it with its
// row.
type mangaSkip struct {
	path       string
	size       int64
	modifiedAt time.Time
}

// loadMangaSkipState returns nil when the state can't be read, which leaves each
// file to the per-file check.
func (s *Scanner) loadMangaSkipState(ctx context.Context, folderID int, paths []string) ebookSkipState {
	if s.fileRepo == nil || s.itemRepo == nil {
		return nil
	}
	state, err := s.fileRepo.loadEbookSkipState(ctx, folderID, paths)
	if err != nil {
		slog.WarnContext(ctx, "manga scan: skip check failed, falling through", "component", "scanner",
			"folder_id", folderID, "files", len(paths), "error", err)
		return nil
	}
	return state
}

// reconcileMangaFile indexes one .cbz/.cbr chapter file: it keeps the file as a
// readable type='ebook' chapter item (exactly as reconcileEbookFile does), then
// find-or-creates the single type='manga' series item for the chapter's series
// folder and links the chapter to it with its parsed index/volume.
// A non-nil files counts the chapter file when its row is written.
func (s *Scanner) reconcileMangaFile(ctx context.Context, folder *models.MediaFolder, candidate mangaCandidate, skipped *int64, files *bookFileCounts, groupLocks *ebookGroupLocks) error {
	filePath := candidate.path
	info, err := fspath.Stat(filePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("stat manga file %s: %w", filePath, err)
	}
	size := info.Size()
	modifiedAt := normalizeFileModifiedAt(info.ModTime())

	skipState := candidate.skipState
	if skipState == nil {
		skipState = s.loadMangaSkipState(ctx, folder.ID, []string{filePath})
	}
	onDisk := mangaSkip{path: filePath, size: size, modifiedAt: modifiedAt}
	if unchangedMangaFile(skipState[filePath], onDisk) && s.confirmUnchangedFiles(ctx, folder.ID, []string{filePath}) {
		atomic.AddInt64(skipped, 1)
		if candidate.skip != nil {
			*candidate.skip = onDisk
		}
		return nil
	}

	parsed, err := parseEbookFile(filePath)
	if err != nil {
		return fmt.Errorf("parse manga file %s: %w", filePath, err)
	}
	// A chapter reads only an OPF file named after it. Its folder holds a
	// series, which metadata.opf and metadata.json do not describe.
	own := filepath.Join(filepath.Dir(filePath), ebookTitleFromPath(filePath)+".opf")
	ownInfo, err := readBookInfoFile(own)
	ownRejected := errors.Is(err, errBookInfoRejected)
	switch {
	case isBookInfoUnreadable(err):
		return fmt.Errorf("read info file %s: %w", own, err)
	case ownRejected:
		slog.WarnContext(ctx, "manga scan: info file ignored", "component", "scanner", "path", own, "error", err)
		// A listed chapter may show what the file said before it broke, so it stays as
		// it is until the file is repaired. A new one is listed without it.
		var listed bool
		if err := s.fileRepo.Pool().QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM media_files WHERE file_path = $1 AND content_id <> '' AND missing_since IS NULL)`,
			filePath).Scan(&listed); err != nil {
			return fmt.Errorf("find manga chapter: %w", err)
		}
		if listed {
			return nil
		}
	}
	parsed.applyInfo(ownInfo)
	if parsed.Title == "" {
		parsed.Title = ebookDisplayTitleFromPath(filePath)
	}

	seriesName := mangaSeriesFromPath(filePath)
	if seriesName == "" {
		seriesName = ebookDisplayTitleFromPath(filePath)
	}
	stem := fspath.Display(strings.TrimSuffix(filepath.Base(filePath), filepath.Ext(filePath)))
	vol, idx, has := mangaIndexForFile(stem, seriesName)

	// 1. Keep the file as a readable type='ebook' chapter item, exactly as the
	//    ebook pipeline does (cover + page count + media file + membership).
	chapterGroupKey := ebookContentGroupKey(&parsed, filePath)
	authors, err := s.resolveBookPeople(ctx, parsed.credits())
	if err != nil {
		return fmt.Errorf("resolve manga chapter authors: %w", err)
	}
	chapterID, err := func() (string, error) {
		unlock := groupLocks.lock(chapterGroupKey)
		defer unlock()

		file := buildEbookMediaFile(folder, filePath, size, modifiedAt, &parsed, chapterGroupKey)
		if ownRejected {
			// The skip check knows only the chapter's file, so without its time each
			// scan reads the chapter again, until the info file is repaired.
			file.FileModifiedAt = nil
		}
		var added bool
		if err := catalog.RetryOnDeadlock(ctx, func() error {
			return pgx.BeginFunc(ctx, s.fileRepo.Pool(), func(tx pgx.Tx) (err error) {
				if err := lockBookInfoTx(ctx, tx, folder.ID, filePath); err != nil {
					return err
				}
				if err := tx.QueryRow(ctx, `
					SELECT mf.content_id FROM media_files mf JOIN media_items mi ON mi.content_id = mf.content_id
					WHERE mf.file_path = $1 AND mi.type = 'ebook'
				`, filePath).Scan(&file.ContentID); errors.Is(err, pgx.ErrNoRows) {
					file.ContentID, err = findEbookByContentGroupKey(ctx, tx, &file, &parsed)
					if err != nil {
						return err
					}
				} else if err != nil {
					return fmt.Errorf("find manga chapter: %w", err)
				}
				if err := lockBookFilesTx(ctx, tx, file.ContentID, filePath); err != nil {
					return err
				}
				_, added, err = s.writeEbookTx(ctx, tx, &file, &parsed, authors)
				return err
			})
		}); err != nil {
			return "", fmt.Errorf("write manga chapter: %w", err)
		}
		files.wrote(added)
		if err := applyEbookLocalCover(ctx, s.itemRepo, s.imageCacher, file.ContentID, filePath, &parsed); err != nil {
			slog.WarnContext(ctx, "manga scan: local cover upload failed", "component", "scanner",
				"folder_id", folder.ID,
				"content_id", file.ContentID,
				"path", filePath,
				"error", err,
			)
		}
		return file.ContentID, nil
	}()
	if err != nil {
		return err
	}

	// 2. Find-or-create the single type='manga' series item for this folder and
	//    link the chapter to it.
	seriesID, err := s.findOrCreateMangaSeries(ctx, folder.ID, seriesName, groupLocks)
	if err != nil {
		return fmt.Errorf("find-or-create manga series: %w", err)
	}
	if seriesID != "" {
		// The series item carries no media file of its own, so it must be given a
		// library membership explicitly (the chapter path gets this via its file
		// reconcile). Without it the library-scoped catalog browse, which joins
		// media_item_libraries, would never surface the series card. The insert is
		// ON CONFLICT DO NOTHING, so re-scans never duplicate the membership.
		//
		// The membership and the chapter link commit together. Every manga scan
		// ends by deleting the folder's series that have a membership and no
		// chapters (deleteOrphanedMangaSeries); committed apart, another scan's
		// delete could remove a series this scan just created between the two
		// writes. An existing series that loses its last chapter to a concurrent
		// scan can still be deleted under this link; the skip check above
		// restores it on the chapter's next scan.
		idxPtr, volOut := mangaChapterWrite(vol, idx, has)
		if err := pgx.BeginFunc(ctx, s.fileRepo.Pool(), func(tx pgx.Tx) error {
			if err := insertEbookLibraryMembership(ctx, tx, seriesID, folder.ID); err != nil {
				return fmt.Errorf("upsert manga series library membership: %w", err)
			}
			if err := upsertMangaChapter(ctx, tx, chapterID, seriesID, idxPtr, volOut); err != nil {
				return fmt.Errorf("link manga chapter to series: %w", err)
			}
			return nil
		}); err != nil {
			return err
		}
	}

	slog.DebugContext(ctx, "manga scan: indexed", "component", "scanner",
		"folder_id", folder.ID,
		"chapter_id", chapterID,
		"series_id", seriesID,
		"series", seriesName,
		"path", filePath,
	)
	return nil
}

// mangaSeriesProvider is the provider namespace under which a manga series
// item's content-group key is recorded in media_item_provider_ids. The table's
// UNIQUE (provider, provider_id, item_type) constraint guarantees exactly one
// type='manga' series item per group key, which is what makes re-scans
// idempotent across processes.
const mangaSeriesProvider = "manga_series"

// findOrCreateMangaSeries resolves the single type='manga' series item for the
// given series name in the folder, creating it on first sight. It is idempotent:
// re-scanning any chapter of the same series resolves to the same series
// content_id. The group-key lock serializes creation across this process's
// worker goroutines; the SELECT-after-conflicting-INSERT recovers the winner's
// content_id if another process raced us.
func (s *Scanner) findOrCreateMangaSeries(ctx context.Context, folderID int, seriesName string, groupLocks *ebookGroupLocks) (string, error) {
	if s.itemRepo == nil {
		return "", fmt.Errorf("itemRepo not configured on Scanner")
	}
	if s.fileRepo == nil {
		return "", fmt.Errorf("fileRepo not configured on Scanner")
	}
	groupKey := mangaSeriesGroupKey(folderID, seriesName)
	if groupKey == "" {
		return "", nil
	}

	unlock := groupLocks.lock(groupKey)
	defer unlock()

	if existing, err := s.lookupMangaSeries(ctx, groupKey); err != nil {
		return "", err
	} else if existing != "" {
		return existing, nil
	}

	id, err := idgen.NextID()
	if err != nil {
		return "", fmt.Errorf("generate manga series content_id: %w", err)
	}
	title := strings.TrimSpace(seriesName)
	item := &models.MediaItem{
		ContentID: id,
		Type:      "manga",
		// Explicit "pending" mirrors the ebook chapter path: enrichment promotes
		// it to "matched". This is the "needs metadata" status.
		Status:    "pending",
		Title:     title,
		SortTitle: titleutil.DeriveDefaultSortTitle(title),
	}
	if err := s.itemRepo.Upsert(ctx, item); err != nil {
		return "", fmt.Errorf("create manga series item: %w", err)
	}

	tag, err := s.fileRepo.Pool().Exec(ctx, `
		INSERT INTO media_item_provider_ids (content_id, provider, provider_id, item_type)
		VALUES ($1, $2, $3, 'manga')
		ON CONFLICT (provider, provider_id, item_type) DO NOTHING
	`, id, mangaSeriesProvider, groupKey)
	if err != nil {
		return "", fmt.Errorf("record manga series key: %w", err)
	}
	if tag.RowsAffected() == 0 {
		// Another process created the series first; our freshly minted item is a
		// dangling orphan. Delete it and adopt the winner so no duplicate series
		// survives.
		winner, lookupErr := s.lookupMangaSeries(ctx, groupKey)
		if lookupErr != nil {
			return "", lookupErr
		}
		if winner != "" && winner != id {
			tx, txErr := s.fileRepo.Pool().Begin(ctx)
			if txErr != nil {
				return "", fmt.Errorf("begin duplicate manga series delete tx: %w", txErr)
			}
			_, delErr := tx.Exec(ctx, `DELETE FROM media_items WHERE content_id = $1`, id)
			if delErr != nil {
				_ = tx.Rollback(ctx)
				slog.WarnContext(ctx, "manga scan: failed to delete duplicate series item", "component", "scanner",
					"folder_id", folderID,
					"content_id", id,
					"error", delErr,
				)
			} else if eventErr := catalog.EnqueueSearchIndexDelete(ctx, tx, id); eventErr != nil {
				_ = tx.Rollback(ctx)
				return "", fmt.Errorf("enqueue catalog search duplicate manga series delete: %w", eventErr)
			} else if commitErr := tx.Commit(ctx); commitErr != nil {
				return "", fmt.Errorf("commit duplicate manga series delete tx: %w", commitErr)
			}
			return winner, nil
		}
	}
	return id, nil
}

// unchangedMangaFile reports whether the chapter file is unchanged since its
// last scan and still linked to a series that has a library membership. A scan
// that stopped, or lost its series to a concurrent scan's orphan delete, after
// writing the file row must not leave the chapter skipped without a series. Any
// library counts: a chapter item shared by two manga libraries over one path has
// one link, and requiring this folder's series would relink it on every scan of
// either library.
func unchangedMangaFile(files []ebookSkipFile, onDisk mangaSkip) bool {
	// unchangedEbookFile only reports unchanged for exactly one file row.
	return unchangedEbookFile(files, onDisk.path, onDisk.size, onDisk.modifiedAt) && files[0].mangaSeriesLinked
}

// lookupMangaSeries returns the content_id of the type='manga' series item
// already recorded for the group key, or "" if none exists.
func (s *Scanner) lookupMangaSeries(ctx context.Context, groupKey string) (string, error) {
	var id string
	err := s.fileRepo.Pool().QueryRow(ctx, `
		SELECT content_id
		FROM media_item_provider_ids
		WHERE provider = $1 AND provider_id = $2 AND item_type = 'manga'
		LIMIT 1
	`, mangaSeriesProvider, groupKey).Scan(&id)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", nil
		}
		return "", fmt.Errorf("lookup manga series by key: %w", err)
	}
	return id, nil
}
