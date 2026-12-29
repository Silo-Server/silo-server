package scanner

import (
	"context"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/librarykind"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/pathscope"
)

// releaseRemovedPathHolds ends the removal grace of files under scope that a
// library of another kind still holds for a path it no longer has. A file path
// has one row, so this scan would otherwise take over a link to a title of the
// wrong kind, such as a movie in a series library, and never match the file.
//
// The holds expire before anything is deleted. Reconciliation finds a hidden
// title through its rows, so an interrupted release is finished by a later scan.
func (s *Scanner) releaseRemovedPathHolds(ctx context.Context, folder *models.MediaFolder, scope []string) error {
	if len(scope) == 0 {
		return nil
	}
	clauses, args := pathscope.RangeCoverageClauses("mf.file_path", scope, 2)
	rows, err := s.fileRepo.pool.Query(ctx, `
		SELECT mf.id, mf.media_folder_id, COALESCE(mf.content_id, ''), lib.type
		FROM media_folders lib
		JOIN media_files mf ON mf.media_folder_id = lib.id AND mf.missing_since IS NOT NULL
		WHERE lib.id <> $1 AND (`+strings.Join(clauses, " OR ")+`)
		  AND NOT (mf.identity_json ?| ARRAY['pending_move', 'pending_departure'])
		  AND NOT EXISTS (
			SELECT 1 FROM media_folder_paths p
			WHERE p.media_folder_id = lib.id AND p.path NOT IN ('', '.')
			  AND (mf.file_path = p.path OR starts_with(mf.file_path, rtrim(p.path, '/') || '/'))
		  )`, append([]any{folder.ID}, args...)...)
	if err != nil {
		return fmt.Errorf("finding files held for removed paths: %w", err)
	}
	type hold struct {
		FileID, LibraryID      int
		ContentID, LibraryType string
	}
	holds, err := pgx.CollectRows(rows, pgx.RowToStructByPos[hold])
	if err != nil {
		return fmt.Errorf("reading files held for removed paths: %w", err)
	}
	kinds := librarykind.Of(folder.Type)
	fileIDs, contentIDs := make(map[int][]int), make(map[int][]string)
	for _, h := range holds {
		if librarykind.Of(h.LibraryType) != kinds {
			fileIDs[h.LibraryID] = append(fileIDs[h.LibraryID], h.FileID)
			contentIDs[h.LibraryID] = append(contentIDs[h.LibraryID], h.ContentID)
		}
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
