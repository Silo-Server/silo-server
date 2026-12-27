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

func fileLibraries(ctx context.Context, db rowQuerier, filter string, args []any, lock bool) ([]fileLibrary, error) {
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
		ORDER BY mf.id, lib.enabled DESC, mil.media_folder_id, length(p.path)`
	if lock {
		query += " FOR SHARE OF mil, p"
	}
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

// Check ignore rules outside the transaction.
func checkFileLibraries(ctx context.Context, choices []fileLibrary) (map[fileLibrary]bool, error) {
	rules := make(scanignore.FileFilter)
	allowed := make(map[fileLibrary]bool, len(choices))
	for _, c := range choices {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		root := filepath.Clean(c.root)
		if scanignore.SkippedFileName(c.path) || (librarykind.IsMovie(c.kind) && scanignore.MovieSupplementalPath(c.path, root)) {
			allowed[c] = false
			continue
		}
		ignored, err := rules.FileIgnored(c.path, root)
		// An unavailable mount cannot prove the surviving library excludes
		// this path. Keep the row until a successful scan can decide.
		allowed[c] = err != nil || !ignored
	}
	return allowed, ctx.Err()
}

// Use only rows still locked by this cleanup. A concurrent scan that took
// a file has already preserved it. Only a newly eligible destination needs
// a fresh check of the filesystem.
func chooseFileLibraries(current []fileLibrary, allowed map[fileLibrary]bool) (moved, owners []int, err error) {
	for _, c := range current {
		if len(moved) > 0 && moved[len(moved)-1] == c.id {
			continue
		}
		keep, checked := allowed[c]
		if !checked {
			return nil, nil, errFileLibrariesChanged
		}
		if keep {
			moved = append(moved, c.id)
			owners = append(owners, c.folderID)
		}
	}
	return moved, owners, nil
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
	for range 3 {
		// Read ignore files without holding a connection or any row locks.
		choices, err := fileLibraries(ctx, pool, filter, lockArgs, false)
		if err != nil {
			return 0, err
		}
		allowed, err := checkFileLibraries(ctx, choices)
		if err != nil {
			return 0, err
		}

		var deleted int
		err = retryOnDeadlock(ctx, func() error {
			deleted = 0
			return pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
				// Library edits replace the path rows. Hold the scan's source
				// paths until both the transfer and the delete have committed.
				if len(args) != 0 {
					if _, err := tx.Exec(ctx, `SELECT 1 FROM media_folder_paths WHERE media_folder_id = $1 FOR SHARE`, folderID); err != nil {
						return err
					}
				}
				// A concurrent scan can take ownership or move the file. Lock
				// only rows still in scope, then read their current links in a
				// fresh snapshot after any wait for the file locks.
				rows, err := tx.Query(ctx, "SELECT id FROM media_files WHERE "+filter+" ORDER BY id FOR UPDATE", lockArgs...)
				if err != nil {
					return err
				}
				locked, err := pgx.CollectRows(rows, pgx.RowTo[int])
				if err != nil || len(locked) == 0 {
					return err
				}
				current, err := fileLibraries(ctx, tx, "media_folder_id = $1 AND id = ANY($2)", []any{folderID, locked}, true)
				if err != nil {
					return err
				}
				moved, owners, err := chooseFileLibraries(current, allowed)
				if err != nil {
					return err
				}
				if err := transferSharedFiles(ctx, tx, folderID, moved, owners, len(args) != 0); err != nil {
					return err
				}
				return tx.QueryRow(ctx, `WITH deleted AS (
					DELETE FROM media_files WHERE media_folder_id = $1 AND id = ANY($2)
					RETURNING id, extra_id
				)`+ClearEmptiedExtraStillsCTE+`
				SELECT count(*) FROM deleted`, folderID, locked).Scan(&deleted)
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

func transferSharedFiles(ctx context.Context, tx pgx.Tx, folderID int, moved, owners []int, sourceRemains bool) error {
	if len(moved) == 0 {
		return nil
	}

	// Advance the sighting so an older scan's missing pass cannot retire
	// the row under its new owner.
	var items, episodes []string
	if err := tx.QueryRow(ctx, `WITH moved AS (
		UPDATE media_files mf SET media_folder_id = dest.folder_id, updated_at = clock_timestamp()
		FROM unnest($2::bigint[], $3::bigint[]) dest(id, folder_id)
		WHERE mf.media_folder_id = $1 AND mf.id = dest.id
		RETURNING mf.content_id, mf.episode_id
	)
	SELECT array_agg(DISTINCT content_id) FILTER (WHERE content_id IS NOT NULL),
	       array_agg(DISTINCT episode_id) FILTER (WHERE episode_id IS NOT NULL)
	FROM moved`, folderID, moved, owners).Scan(&items, &episodes); err != nil {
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
