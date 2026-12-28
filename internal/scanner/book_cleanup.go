package scanner

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/librarykind"
	"github.com/Silo-Server/silo-server/internal/models"
)

// sweepMissingBooks keeps membership reconciliation and trash in the same
// transaction so they use the same observations from this walk. Trash removal
// runs in a savepoint: when it fails, the removals before it still commit and
// the returned TrashError counts them.
func (s *Scanner) sweepMissingBooks(ctx context.Context, folder *models.MediaFolder, scope *catalog.BookCleanupScope) (trashed, removedMemberships, deletedItems int, err error) {
	var orphanedImageDirs []string
	var trashErr error
	s.dropMissingBookInfo(ctx, folder.ID, scope)
	if s.emptyTrashAfterScan {
		s.finishDepartures(ctx, folder, departureCleanup{sweep: true})
	}
	err = catalog.RetryOnDeadlock(ctx, func() error {
		return pgx.BeginFunc(ctx, s.fileRepo.Pool(), func(tx pgx.Tx) error {
			if err := catalog.LockShownFormatTx(ctx, tx, folder.ID, scope.Format); err != nil {
				return err
			}
			var err error
			removedMemberships, deletedItems, orphanedImageDirs, err = s.libraryRepo.ReconcileBookCleanupTx(ctx, tx, folder.ID, scope)
			if err != nil {
				return fmt.Errorf("reconciling book memberships for folder %d: %w", folder.ID, err)
			}
			if s.emptyTrashAfterScan {
				trashErr = pgx.BeginFunc(ctx, tx, func(savepoint pgx.Tx) error {
					var err error
					trashed, err = deleteMissingFiles(ctx, savepoint, folder.ID, s.fileRemovalGrace, nil, time.Time{}, scope)
					return err
				})
			}
			return nil
		})
	})
	if errors.Is(err, catalog.ErrFormatNotShown) {
		return 0, 0, 0, nil
	}
	if err != nil {
		return 0, 0, 0, err
	}
	s.deleteOrphanedBookArtwork(ctx, orphanedImageDirs)
	if s.literaryWorkLinker != nil {
		if err := s.literaryWorkLinker.RefreshPending(ctx); err != nil {
			slog.WarnContext(ctx, "refreshing books after removing missing files failed", "component", "scanner", "folder_id", folder.ID, "error", err)
		}
		if scope.Full {
			if err := s.literaryWorkLinker.LinkMissing(ctx, folder.ID); err != nil {
				slog.WarnContext(ctx, "linking editions without a book failed", "component", "scanner", "folder_id", folder.ID, "error", err)
			}
		}
	}
	if trashErr != nil {
		return 0, removedMemberships, deletedItems, &TrashError{
			Err:                fmt.Errorf("emptying trash for folder %d: %w", folder.ID, trashErr),
			MembershipsRemoved: removedMemberships,
			ItemsDeleted:       deletedItems,
		}
	}
	return trashed, removedMemberships, deletedItems, nil
}

// formatShown returns catalog.ErrFormatNotShown when folder is a books library
// that does not show the format.
func (s *Scanner) formatShown(ctx context.Context, folder *models.MediaFolder, format string) error {
	if !librarykind.IsBooks(folder.Type) {
		return nil
	}
	return pgx.BeginFunc(ctx, s.fileRepo.Pool(), func(tx pgx.Tx) error {
		return catalog.LockShownFormatTx(ctx, tx, folder.ID, format)
	})
}

// markFileMissing is MarkMissingWrittenBefore for a scan of folder. In a books
// library it returns catalog.ErrFormatNotShown once the format is not shown.
func (s *Scanner) markFileMissing(ctx context.Context, folder *models.MediaFolder, format string, id int, path string, since, before time.Time) error {
	if !librarykind.IsBooks(folder.Type) {
		return s.fileRepo.MarkMissingWrittenBefore(ctx, folder.ID, id, path, since, before)
	}
	return pgx.BeginFunc(ctx, s.fileRepo.Pool(), func(tx pgx.Tx) error {
		if err := catalog.LockShownFormatTx(ctx, tx, folder.ID, format); err != nil {
			return err
		}
		return markMissing(ctx, tx, folder.ID, id, path, since, &before, false)
	})
}

func (s *Scanner) deleteOrphanedBookArtwork(ctx context.Context, imageDirs []string) {
	if s.artworkStore != nil {
		for _, dir := range imageDirs {
			_, _ = s.artworkStore.DeletePrefix(ctx, dir)
		}
	}
}

func (s *Scanner) sweepVanishedBookFile(ctx context.Context, folder *models.MediaFolder, path string, protectedRoots []string) error {
	_, _, _, err := s.sweepMissingBooks(ctx, folder, &catalog.BookCleanupScope{ExactPath: path, ProtectedRoots: protectedRoots, Format: bookFormatOf(path)})
	return err
}

// confirmVanishedAudiobookPath checks the requested path after the walk, so a
// returning file or a failed book cannot be selected by its earlier absence.
func (s *Scanner) confirmVanishedAudiobookPath(ctx context.Context, folder *models.MediaFolder, scope *catalog.BookCleanupScope) error {
	path := scope.ExactPath
	scope.ExactPath = ""
	if path == "" || scope.SeenPaths[path] {
		return nil
	}
	if pathWithinAnyRoot(path, scope.WalkFailureRoots) {
		// Under a working root, an entry the walk could not read leaves the
		// file alone. An offline root fails the scan (markVanishedFile).
		if offline, err := s.offlineRootsOf(ctx, folder, path); err != nil || len(offline) == 0 {
			return err
		}
	}
	outcome, err := s.markVanishedFileIfNeeded(ctx, folder, path)
	if err != nil {
		return err
	}
	if outcome == vanishedFileRestored {
		scope.SeenPaths[path] = true
	}
	if outcome == vanishedFileNeedsSweep {
		scope.ExactPath = path
	}
	return nil
}

// keepFailedAudiobookFiles stages exact catalog paths for a failed book,
// including files at its former aliases. A nested book has a different root.
func (s *Scanner) keepFailedAudiobookFiles(ctx context.Context, folder *models.MediaFolder, books []audiobookCandidate, keep map[string]bool) error {
	if len(books) == 0 {
		return nil
	}
	physicalRoots := make([]string, 0, len(books))
	var observedRoots []string
	failedRoots := make(map[string]bool, len(books))
	for _, book := range books {
		physicalRoots = append(physicalRoots, book.physical)
		observedRoots = append(observedRoots, book.aliases...)
		for _, alias := range book.aliases {
			failedRoots[alias] = true
		}
	}

	rows, err := s.fileRepo.Pool().Query(ctx, `
		SELECT mf.file_path, false
		FROM unnest($2::text[]) root(path)
		JOIN media_files mf ON mf.media_folder_id = $1 AND mf.canonical_root_path = root.path
		UNION ALL
		SELECT mf.file_path, false
		FROM unnest($3::text[]) root(path)
		JOIN media_files mf ON mf.media_folder_id = $1 AND mf.observed_root_path = root.path
		UNION ALL
		SELECT file_path, true
		FROM media_files
		WHERE media_folder_id = $1 AND canonical_root_path = '' AND observed_root_path = ''
	`, folder.ID, physicalRoots, observedRoots)
	if err != nil {
		return fmt.Errorf("finding files of failed audiobooks: %w", err)
	}
	defer rows.Close()
	libraryRoots := make(map[string]bool, len(folder.Paths))
	for _, path := range folder.Paths {
		libraryRoots[cleanAudiobookRoot(path)] = true
	}
	for rows.Next() {
		var path string
		var unbound bool
		if err := rows.Scan(&path, &unbound); err != nil {
			return fmt.Errorf("reading file of failed audiobook: %w", err)
		}
		if unbound && !legacyFileOfFailedAudiobook(path, failedRoots, libraryRoots) {
			continue
		}
		keep[path] = true
	}
	return rows.Err()
}

// Rows predating book-root bindings can be assigned only by the scanner's
// layout: a loose file, a direct part, or a part one disc folder deep.
func legacyFileOfFailedAudiobook(path string, failedRoots, libraryRoots map[string]bool) bool {
	if !SupportsAudioFile(path) {
		return false
	}
	parent := filepath.Dir(path)
	if failedRoots[path] || failedRoots[parent] {
		return true
	}
	return !libraryRoots[parent] && isAudiobookDiscDirName(filepath.Base(parent)) && failedRoots[filepath.Dir(parent)]
}

func (s *Scanner) reconcileRejectedAudiobook(ctx context.Context, folder *models.MediaFolder, folderPath, physical string, inventoryAt time.Time, rejection *noReadableAudiobookPartError, skipped *int64) (audiobookReconcileOutcome, error) {
	var retired []string
	err := pgx.BeginFunc(ctx, s.fileRepo.Pool(), func(tx pgx.Tx) error {
		if err := lockAudiobookInventoryTx(ctx, tx, folder.ID, physical, folderPath, nil, inventoryAt); err != nil {
			return err
		}
		var err error
		retired, err = retireUnreadableAudiobookFilesTx(ctx, tx, folder.ID, rejection.paths, inventoryAt)
		return err
	})
	if errors.Is(err, errAudiobookInventoryStale) {
		noteStaleAudiobookInventory(ctx, folder.ID, folderPath, skipped)
		return audiobookReconcileOutcome{stale: true}, nil
	}
	if err != nil {
		slog.WarnContext(ctx, "audiobook scan: could not retire unreadable files", "component", "scanner",
			"folder_id", folder.ID, "error", err)
		retired = nil
	}
	return audiobookReconcileOutcome{retired: retired, rejected: err == nil}, fmt.Errorf("parse audiobook folder %s: %w", folderPath, rejection)
}

// retireUnreadableAudiobookFilesTx returns both newly retired paths and
// re-rejected paths that were already missing. Their original grace still
// applies. The book's root lock and inventory check come first.
func retireUnreadableAudiobookFilesTx(ctx context.Context, tx pgx.Tx, folderID int, paths []string, inventoryAt time.Time) ([]string, error) {
	if len(paths) == 0 {
		return nil, nil
	}
	rows, err := tx.Query(ctx, `
		WITH retired AS (
			UPDATE media_files SET missing_since = NOW(), updated_at = NOW()
			WHERE media_folder_id = $1 AND file_path = ANY($2)
			  AND missing_since IS NULL AND updated_at < $3
			RETURNING file_path
		)
		SELECT file_path FROM retired
		UNION ALL
		SELECT file_path FROM media_files
		WHERE media_folder_id = $1 AND file_path = ANY($2)
		  AND missing_since IS NOT NULL AND updated_at < $3
	`, folderID, paths, inventoryAt)
	if err != nil {
		return nil, fmt.Errorf("retire unreadable audiobook parts: %w", err)
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// One physical recording has one playable set of parts. Retire the old alias, and
// the rows left where the book was moved from, in the same transaction as their
// replacement and return those paths to cleanup.
func retireAudiobookPresentationPaths(ctx context.Context, tx pgx.Tx, folderID int, contentID string, left []*models.MediaFile, root, physical string, rejected []string, inventoryAt time.Time) ([]string, error) {
	leftIDs := make([]int, len(left))
	for i, row := range left {
		leftIDs[i] = row.ID
	}
	rows, err := tx.Query(ctx, `
		UPDATE media_files SET missing_since = COALESCE(missing_since, NOW())
		WHERE media_folder_id = $1 AND content_id = $2
		  AND (canonical_root_path = $3 AND observed_root_path <> $4 OR id = ANY($5))
		RETURNING file_path
	`, folderID, contentID, physical, root, leftIDs)
	if err != nil {
		return nil, fmt.Errorf("retire alternate audiobook paths: %w", err)
	}
	aliases, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("read retired alternate audiobook paths: %w", err)
	}
	unreadable, err := retireUnreadableAudiobookFilesTx(ctx, tx, folderID, rejected, inventoryAt)
	return append(aliases, unreadable...), err
}

// retiredPathsOfUnchangedAudiobook is previouslyRetiredAudiobookPaths for a
// book the skip check accepted. The book is unchanged whether or not the
// lookup works, so a failure is logged and only leaves its retired rows for
// a later scan.
func (s *Scanner) retiredPathsOfUnchangedAudiobook(ctx context.Context, folderID int, contentID, root, physical string, rejected []string, inventoryAt time.Time) []string {
	retired, err := s.previouslyRetiredAudiobookPaths(ctx, folderID, contentID, root, physical, rejected, inventoryAt)
	if err != nil {
		slog.WarnContext(ctx, "audiobook scan: could not list retired files of an unchanged book", "component", "scanner",
			"folder_id", folderID, "path", root, "error", err)
	}
	return retired
}

// An unchanged book can still have retired rows that were inside the grace
// period when they were retired. Check the catalog before excluding them.
func (s *Scanner) previouslyRetiredAudiobookPaths(ctx context.Context, folderID int, contentID, root, physical string, rejected []string, inventoryAt time.Time) ([]string, error) {
	rows, err := s.fileRepo.Pool().Query(ctx, `
		SELECT file_path FROM media_files
		WHERE media_folder_id = $1 AND missing_since IS NOT NULL AND updated_at < $5
		  AND ((content_id = $2 AND canonical_root_path = $3 AND observed_root_path <> $4)
		       OR file_path = ANY($6))
	`, folderID, contentID, physical, root, inventoryAt, rejected)
	if err != nil {
		return nil, fmt.Errorf("finding previously retired audiobook paths: %w", err)
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

func (s *Scanner) reconcilePublishedAudiobookRelinks(ctx context.Context, folderID int, previousIDs []string) {
	_, _, imageDirs, err := s.libraryRepo.ReconcileFilelessBookRelinks(ctx, folderID, previousIDs)
	if err != nil {
		slog.WarnContext(ctx, "audiobook scan: could not reconcile relinked items", "component", "scanner",
			"folder_id", folderID, "error", err)
		return
	}
	s.deleteOrphanedBookArtwork(ctx, imageDirs)
}

// previousAudiobookFileLinks records the items the paths are leaving before
// the upsert rewrites those rows. Their old items may have no remaining rows
// for the missing-file sweep to discover.
func previousAudiobookFileLinks(ctx context.Context, tx pgx.Tx, folderID int, contentID string, paths []string) ([]string, error) {
	if scoped, _ := ctx.Value(scopedScanKey{}).(bool); !scoped {
		return nil, nil // a full scan's cleanup covers the whole library
	}
	rows, err := tx.Query(ctx, `
		SELECT content_id
		FROM media_files
		WHERE media_folder_id = $1 AND file_path = ANY($2) AND content_id <> $3
		ORDER BY id
		FOR NO KEY UPDATE
	`, folderID, paths, contentID)
	if err != nil {
		return nil, fmt.Errorf("reading previous audiobook file links: %w", err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("collecting previous audiobook file links: %w", err)
	}
	slices.Sort(ids)
	return slices.Compact(ids), nil
}
