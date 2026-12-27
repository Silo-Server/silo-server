package catalog

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/librarykind"
	"github.com/Silo-Server/silo-server/internal/scanignore"
)

// A path has just one media_files row, owned by the last library to scan
// it. A membership alone may refer to another edition. Check the actual
// file's path against the member library's roots, including for extras,
// whose membership belongs to their parent.
type fileLibrary struct {
	id       int
	path     string
	folderID int
	root     string
	kind     string
}

func fileLibraries(ctx context.Context, db rowQuerier, filter string, args []any, lock string) ([]fileLibrary, error) {
	query := `
		SELECT mf.id, mf.file_path, mil.media_folder_id, p.path, lib.type
		FROM (SELECT id, file_path, content_id, extra_id, media_folder_id
			  FROM media_files WHERE ` + filter + `) mf
		LEFT JOIN media_extras x ON x.content_id = mf.extra_id
		JOIN media_item_libraries mil ON mil.content_id = COALESCE(x.parent_id, mf.content_id)
		JOIN media_folders lib ON lib.id = mil.media_folder_id
		JOIN media_folder_paths p ON p.media_folder_id = mil.media_folder_id
		WHERE mil.media_folder_id <> mf.media_folder_id
		  AND p.path NOT IN ('', '.')
		  AND (mf.file_path = p.path OR starts_with(mf.file_path, rtrim(p.path, '/') || '/'))
		ORDER BY mf.id, lib.enabled DESC, mil.media_folder_id, length(p.path)` + lock
	rows, err := db.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	choices, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (fileLibrary, error) {
		var c fileLibrary
		err := row.Scan(&c.id, &c.path, &c.folderID, &c.root, &c.kind)
		return c, err
	})
	// Only the outermost matching root supplies ignore rules for each library.
	return slices.CompactFunc(choices, func(a, b fileLibrary) bool {
		return a.id == b.id && a.folderID == b.folderID
	}), err
}

type fileDestination struct {
	folderID   int
	unverified bool
}

// FileNeedsInventorySQL protects both the file (mf) and its title from
// folder-wide cleanup after a partial scan. A sighting replaces the evidence.
// Only a complete inventory begun after the hold can establish absence.
// Keep recognizing transfers held under the earlier pending_library_check key.
const FileNeedsInventorySQL = `(mf.identity_json ?| ARRAY['pending_move', 'pending_library_check'])`

// Read ignore rules without holding a connection or any row locks. Prefer
// the first confirmed destination over one whose rules could not be read.
func checkFileLibraries(ctx context.Context, choices []fileLibrary) (map[int]fileDestination, error) {
	rules := make(scanignore.FileFilter)
	destinations := make(map[int]fileDestination, len(choices))
	for _, c := range choices {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		dest, found := destinations[c.id]
		if found && !dest.unverified {
			continue
		}
		root := filepath.Clean(c.root)
		if scanignore.SkippedFileName(c.path) || (librarykind.IsMovie(c.kind) && scanignore.MovieSupplementalPath(c.path, root)) {
			continue
		}
		ignored, err := rules.FileIgnored(c.path, root)
		switch {
		case err != nil && !found:
			destinations[c.id] = fileDestination{folderID: c.folderID, unverified: true}
		case err == nil && !ignored:
			destinations[c.id] = fileDestination{folderID: c.folderID}
		}
	}
	return destinations, ctx.Err()
}

var errFileLibrariesChanged = errors.New("overlapping library paths changed during cleanup")

// RemoveLibraryFiles transfers shared files in place and deletes the rest.
// guard further limits the source rows, e.g. to paths removed from a library.
// Its arguments start at $2 after folderID. Only actual deletes count.
func RemoveLibraryFiles(ctx context.Context, pool *pgxpool.Pool, folderID int, ids []int, guard string, args ...any) (int, error) {
	filter := "media_folder_id = $1" + guard + fmt.Sprintf(" AND id = ANY($%d)", len(args)+2)
	var deleted int
	for batch := range slices.Chunk(ids, folderChildDeleteBatch) {
		n, err := removeLibraryFileBatch(ctx, pool, folderID, batch, filter, args)
		if err != nil {
			return deleted, err
		}
		deleted += n
	}
	return deleted, nil
}

func removeLibraryFileBatch(ctx context.Context, pool *pgxpool.Pool, folderID int, ids []int, filter string, args []any) (int, error) {
	lockArgs := append([]any{folderID}, args...)
	lockArgs = append(lockArgs, ids)
	sourceRemains := len(args) != 0
	for range 3 {
		var deleted int
		err := retryOnDeadlock(ctx, func() error {
			deleted = 0
			choices, err := fileLibraries(ctx, pool, filter, lockArgs, "")
			if err != nil {
				return err
			}
			destinations, err := checkFileLibraries(ctx, choices)
			if err != nil {
				return err
			}
			err = pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
				locked, current, err := lockLibraryFiles(ctx, tx, folderID, filter, lockArgs, sourceRemains, " NOWAIT")
				if err != nil || len(locked) == 0 {
					return err
				}
				// A scan may already have taken a file. For the rows we still
				// own, losing a destination is as significant as gaining one.
				choices = slices.DeleteFunc(choices, func(c fileLibrary) bool {
					_, held := slices.BinarySearch(locked, c.id)
					return !held
				})
				if !slices.Equal(choices, current) {
					return errFileLibrariesChanged
				}
				if err := transferSharedFiles(ctx, tx, folderID, locked, destinations, sourceRemains); err != nil {
					return err
				}
				return tx.QueryRow(ctx, `WITH deleted AS (
					DELETE FROM media_files WHERE media_folder_id = $1 AND id = ANY($2)
					RETURNING id, extra_id
				)`+ClearEmptiedExtraStillsCTE+`
				SELECT count(*) FROM deleted`, folderID, locked).Scan(&deleted)
			})
			if !isLockNotAvailable(err) {
				return err
			}
			// A path edit can replace a row while a locking read waits.
			// Wait without writing, then refresh both paths and ignore rules.
			return pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
				if _, _, err := lockLibraryFiles(ctx, tx, folderID, filter, lockArgs, sourceRemains, ""); err != nil {
					return err
				}
				return errFileLibrariesChanged
			})
		})
		if errors.Is(err, errFileLibrariesChanged) {
			continue
		}
		if err != nil {
			return 0, err
		}
		return deleted, nil
	}
	return 0, errFileLibrariesChanged
}

func lockLibraryFiles(ctx context.Context, tx pgx.Tx, folderID int, filter string, args []any, sourceRemains bool, waitClause string) ([]int, []fileLibrary, error) {
	if sourceRemains {
		if _, err := tx.Exec(ctx, `SELECT 1 FROM media_folder_paths WHERE media_folder_id = $1 FOR SHARE`+waitClause, folderID); err != nil {
			return nil, nil, err
		}
	}
	rows, err := tx.Query(ctx, "SELECT id FROM media_files WHERE "+filter+" ORDER BY id FOR UPDATE"+waitClause, args...)
	if err != nil {
		return nil, nil, err
	}
	locked, err := pgx.CollectRows(rows, pgx.RowTo[int])
	if err != nil || len(locked) == 0 {
		return nil, nil, err
	}
	current, err := fileLibraries(ctx, tx, "media_folder_id = $1 AND id = ANY($2)", []any{folderID, locked}, " FOR SHARE OF mil, p"+waitClause)
	return locked, current, err
}

func transferSharedFiles(ctx context.Context, tx pgx.Tx, folderID int, locked []int, destinations map[int]fileDestination, sourceRemains bool) error {
	var moved, owners []int
	var unverified []bool
	for _, id := range locked {
		if dest, ok := destinations[id]; ok {
			moved = append(moved, id)
			owners = append(owners, dest.folderID)
			unverified = append(unverified, dest.unverified)
		}
	}
	if len(moved) == 0 {
		return nil
	}

	// Advance the sighting so an older scan cannot retire the transferred
	// row. A departure belongs to the old library's group, but the provider
	// check follows the file. When rules are unreadable, use the move hold
	// so the previous scanner also keeps the hidden file on partial sweeps.
	var items, episodes []string
	if err := tx.QueryRow(ctx, `WITH moved AS (
		UPDATE media_files mf SET media_folder_id = dest.folder_id, updated_at = clock_timestamp(),
			identity_json = (mf.identity_json - 'pending_departure') ||
				CASE WHEN dest.unverified THEN '{"pending_move":true}'::jsonb ELSE '{}'::jsonb END,
			missing_since = COALESCE(mf.missing_since, CASE WHEN dest.unverified THEN clock_timestamp() END)
		FROM unnest($2::bigint[], $3::bigint[], $4::boolean[]) dest(id, folder_id, unverified)
		WHERE mf.media_folder_id = $1 AND mf.id = dest.id
		RETURNING mf.content_id, mf.episode_id
	)
	SELECT array_agg(DISTINCT content_id) FILTER (WHERE content_id IS NOT NULL),
	       array_agg(DISTINCT episode_id) FILTER (WHERE episode_id IS NOT NULL)
	FROM moved`, folderID, moved, owners, unverified).Scan(&items, &episodes); err != nil {
		return err
	}
	// A scan has already reconciled the source library. Revisit only links
	// the transfer can have left stale. Folder deletion removes all its links.
	var series []string
	if sourceRemains {
		if len(items) > 0 {
			if _, err := deleteStaleFolderMemberships(ctx, tx, folderID, items, nil, false); err != nil {
				return err
			}
		}
		if len(episodes) > 0 {
			_, stale, err := deleteStaleEpisodeMemberships(ctx, tx, folderID, episodes)
			if err != nil {
				return err
			}
			series = stale
		}
	}
	if len(episodes) == 0 {
		return nil
	}
	const files = "mf.id = ANY($1::bigint[])"
	var inserted []string
	if err := tx.QueryRow(ctx, restoreEpisodeMembershipSQL(files), moved).Scan(&inserted); err != nil {
		return err
	}
	spanned, err := InsertSpannedEpisodeMemberships(ctx, tx, files, moved)
	if err != nil {
		return err
	}
	return RecomputeSeriesEpisodeMembershipDenorms(ctx, tx, append(append(series, inserted...), spanned...))
}
