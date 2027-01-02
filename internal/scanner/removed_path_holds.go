package scanner

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/models"
)

// extraHoldType stands in for the base type of an extra, which never keeps the
// title a file had.
const extraHoldType = "extra"

// removedPathHoldSQL matches a missing file of another library that is held
// for a path that library no longer has, and whose movie or series is not what
// the library libraryID now takes the file for. baseType is the file's new
// base type or extraHoldType.
func removedPathHoldSQL(file, libraryID, baseType string) string {
	return `(` + file + `.media_folder_id <> ` + libraryID + ` AND ` + file + `.missing_since IS NOT NULL
		AND EXISTS (
			SELECT 1 FROM media_items held
			WHERE held.content_id = ` + file + `.content_id AND held.type IN ('movie', 'series')
			  AND ` + baseType + ` IN ('movie', 'series', '` + extraHoldType + `') AND held.type <> ` + baseType + `
		)
		AND NOT EXISTS (
			SELECT 1 FROM media_folder_paths p
			WHERE p.media_folder_id = ` + file + `.media_folder_id AND p.path NOT IN ('', '.')
			  AND (` + file + `.file_path = p.path OR starts_with(` + file + `.file_path, rtrim(p.path, '/') || '/'))
		))`
}

// releaseRemovedPathHolds ends the removal grace of files that another library
// holds for a removed path and that need another kind of title here. baseTypes
// gives the new base type of each scanned path. A file path has one row, so
// this scan would otherwise take over the old link and never match the file.
// Only paths without a row of this library in existing can be held. The upsert
// refuses a hold that appears after this check, and the next scan releases it.
//
// The holds expire before anything is deleted. Reconciliation finds a hidden
// title through its rows, so an interrupted release is finished by a later scan.
func (s *Scanner) releaseRemovedPathHolds(ctx context.Context, folder *models.MediaFolder, baseTypes map[string]string, existing map[string]*scanStateFile) error {
	var paths, types []string
	for path, baseType := range baseTypes {
		if row := existing[path]; row == nil || row.transferFrom != 0 {
			paths = append(paths, path)
			types = append(types, baseType)
		}
	}
	if len(paths) == 0 {
		return nil
	}
	rows, err := s.fileRepo.pool.Query(ctx, `
		SELECT mf.id, mf.media_folder_id, mf.content_id
		FROM unnest($2::text[], $3::text[]) AS scanned(path, base_type)
		JOIN media_files mf ON mf.file_path = scanned.path
		WHERE NOT (mf.identity_json ?| ARRAY['pending_move', 'pending_departure'])
		  AND `+removedPathHoldSQL("mf", "$1", "scanned.base_type"), folder.ID, paths, types)
	if err != nil {
		return fmt.Errorf("finding files held for removed paths: %w", err)
	}
	type hold struct {
		FileID, LibraryID int
		ContentID         string
	}
	holds, err := pgx.CollectRows(rows, pgx.RowToStructByPos[hold])
	if err != nil {
		return fmt.Errorf("reading files held for removed paths: %w", err)
	}
	fileIDs, contentIDs := make(map[int][]int), make(map[int][]string)
	for _, h := range holds {
		fileIDs[h.LibraryID] = append(fileIDs[h.LibraryID], h.FileID)
		contentIDs[h.LibraryID] = append(contentIDs[h.LibraryID], h.ContentID)
	}
	for libraryID, ids := range fileIDs {
		// A file that returns meanwhile is no longer missing and is left alone.
		if _, err := s.fileRepo.pool.Exec(ctx, `UPDATE media_files SET missing_since = 'epoch'
			WHERE media_folder_id = $1 AND id = ANY($2) AND missing_since IS NOT NULL`, libraryID, ids); err != nil {
			return fmt.Errorf("expiring files held for removed paths: %w", err)
		}
		_, _, imageDirs, err := s.libraryRepo.ReconcileItemMemberships(ctx, libraryID, contentIDs[libraryID], nil)
		if err != nil {
			return fmt.Errorf("reconciling titles held for removed paths: %w", err)
		}
		s.deleteOrphanedBookArtwork(ctx, imageDirs)
		if _, err := s.fileRepo.pool.Exec(ctx, `DELETE FROM media_files
			WHERE media_folder_id = $1 AND id = ANY($2) AND missing_since = 'epoch'`, libraryID, ids); err != nil {
			return fmt.Errorf("deleting files held for removed paths: %w", err)
		}
	}
	return nil
}

func assignedBaseTypes(assignments map[string]fileGroupAssignment, paths []string) map[string]string {
	types := make(map[string]string, len(paths))
	for _, path := range paths {
		types[path] = assignments[path].BaseType
	}
	return types
}
