package catalog

import (
	"context"
	"fmt"
	"iter"
	"maps"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/pathscope"
)

// BookCleanupScope describes the files a book scan can treat as absent.
// A full scan may also clean up rows left behind by removed library roots.
type BookCleanupScope struct {
	Full             bool
	Roots            []string
	ExactPath        string
	ProtectedRoots   []string
	WalkFailureRoots []string
	SeenPaths        map[string]bool
}

// KeepReadingPlacesCTE follows a "deleted" CTE that deletes media_files rows
// RETURNING id and media_folder_id. A reading place belongs to the book but
// cascades with the file it was saved in, so each place in a deleted file moves
// to another file its book keeps: one in an enabled library first (a library is
// disabled before it is deleted), then a present one before a missing one, then
// one in the same library, which the profile could open, then an EPUB, as readers
// choose by default. A location only resolves in the file it came from. The new one is
// the same fraction of the book, or empty (the beginning) for a place without
// progress or in a finished book. Progress and updated_at do not change.
//
// A file locked by another deletion, a rename or an admin's edit is skipped:
// waiting for it would deadlock two libraries deleted at once that keep the same
// books. With no other file free, the place goes with the deleted one. So does a
// place saved in that file, or moved to it, while this statement waits for its row.
var KeepReadingPlacesCTE = `,
	kept_places AS (
		UPDATE ebook_reader_progress place
		SET file_id = kept.id,
		    location = CASE WHEN place.progress > 0 AND place.progress < ` + EbookFinishedProgressThresholdSQL + `
		        THEN 'fraction:' || round(place.progress::numeric, 6)
		        ELSE '' END
		FROM (
			SELECT lost.user_id, lost.profile_id, lost.content_id, lost.file_id, other.id
			FROM deleted
			JOIN ebook_reader_progress lost ON lost.file_id = deleted.id
			CROSS JOIN LATERAL (
				SELECT mf.id
				FROM media_files mf
				WHERE mf.content_id = lost.content_id AND mf.base_type = 'ebook'
				  AND mf.id NOT IN (SELECT id FROM deleted)
				ORDER BY EXISTS (SELECT 1 FROM media_folders f WHERE f.id = mf.media_folder_id AND NOT f.enabled),
				         mf.missing_since IS NOT NULL, mf.media_folder_id <> deleted.media_folder_id,
				         lower(mf.container) <> 'epub', mf.id
				LIMIT 1
				FOR KEY SHARE SKIP LOCKED
			) other
		) kept
		WHERE place.user_id = kept.user_id AND place.profile_id = kept.profile_id
		  AND place.content_id = kept.content_id AND place.file_id = kept.file_id
	)`

// ReconcileBookCleanupTx stages the walk's observations and reconciles book
// memberships and orphans. Trash removal must use the same transaction when
// consulting the staged paths.
func (r *LibraryItemRepository) ReconcileBookCleanupTx(ctx context.Context, tx pgx.Tx, folderID int, scope *BookCleanupScope) (int, int, []string, error) {
	if len(scope.SeenPaths) > 0 {
		if _, err := tx.Exec(ctx, `CREATE TEMP TABLE book_scan_seen_paths (path text PRIMARY KEY) ON COMMIT DROP`); err != nil {
			return 0, 0, nil, fmt.Errorf("creating book scan observations: %w", err)
		}
		next, stop := iter.Pull(maps.Keys(scope.SeenPaths))
		defer stop()
		if _, err := tx.CopyFrom(ctx, pgx.Identifier{"pg_temp", "book_scan_seen_paths"}, []string{"path"}, pgx.CopyFromFunc(func() ([]any, error) {
			path, ok := next()
			if !ok {
				return nil, nil
			}
			return []any{path}, nil
		})); err != nil {
			return 0, 0, nil, fmt.Errorf("writing book scan observations: %w", err)
		}
	}
	return r.reconcileMembershipsTx(ctx, tx, folderID, nil, scope.ProtectedRoots, scope, reconcileMissingFiles)
}

// EligibleFilesSQL adds the scope for missing-file selection and trash. The
// caller supplies the missing_since check and aliases media_files as mf.
func (scope *BookCleanupScope) EligibleFilesSQL(firstArg int) (string, []any) {
	var sql string
	var args []any
	if !scope.Full {
		clauses, rootArgs := pathscope.RangeCoverageClauses("mf.file_path", scope.Roots, firstArg)
		args = rootArgs
		if scope.ExactPath != "" {
			clauses = append(clauses, fmt.Sprintf("mf.file_path = $%d", firstArg+len(args)))
			args = append(args, scope.ExactPath)
		}
		if len(clauses) == 0 {
			return " AND false", nil
		}
		sql += " AND (" + strings.Join(clauses, " OR ") + ")"
	}
	if clauses, rootArgs := pathscope.CoverageClauses("mf.file_path", scope.ProtectedRoots, firstArg+len(args)); len(clauses) > 0 {
		sql += " AND NOT (" + strings.Join(clauses, " OR ") + ")"
		args = append(args, rootArgs...)
	}
	if keep, keepArgs := scope.keepFilesSQL(firstArg + len(args)); keep != "" {
		sql += " AND NOT (" + keep + ")"
		args = append(args, keepArgs...)
	}
	return sql, args
}

// keepFilesSQL matches protected paths from the walk and from books that
// could not be reconciled, even when their rows are still marked missing.
func (scope *BookCleanupScope) keepFilesSQL(firstArg int) (string, []any) {
	clauses, args := pathscope.CoverageClauses("mf.file_path", scope.WalkFailureRoots, firstArg)
	if len(scope.SeenPaths) > 0 {
		clauses = append(clauses, `EXISTS (SELECT 1 FROM pg_temp.book_scan_seen_paths seen WHERE seen.path = mf.file_path)`)
	}
	return strings.Join(clauses, " OR "), args
}
