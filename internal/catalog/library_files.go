package catalog

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"time"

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
	// listed is false when the library lists the series but not every episode
	// the file serves.
	listed bool
}

func fileLibraries(ctx context.Context, db rowQuerier, filter string, args []any, lock string) ([]fileLibrary, error) {
	query := `
		SELECT src.id, src.file_path, mil.media_folder_id, p.path, lib.type,
		       src.episode_id IS NULL OR (EXISTS (
			SELECT 1 FROM episode_libraries el
			WHERE el.episode_id = src.episode_id AND el.media_folder_id = mil.media_folder_id
		       ) AND NOT EXISTS (
			SELECT 1 FROM (` + SpannedEpisodesSQL("mf.id = src.id") + `) spanned
			WHERE NOT EXISTS (
				SELECT 1 FROM episode_libraries el
				WHERE el.episode_id = spanned.content_id AND el.media_folder_id = mil.media_folder_id
			)
		       ))
		FROM (SELECT id, file_path, content_id, episode_id, extra_id, media_folder_id
			  FROM media_files WHERE ` + filter + `) src
		LEFT JOIN media_extras x ON x.content_id = src.extra_id
		JOIN media_item_libraries mil ON mil.content_id = COALESCE(x.parent_id, src.content_id)
		JOIN media_folders lib ON lib.id = mil.media_folder_id
		JOIN media_folder_paths p ON p.media_folder_id = mil.media_folder_id
		WHERE mil.media_folder_id <> src.media_folder_id
		  AND p.path NOT IN ('', '.')
		  AND (src.file_path = p.path OR starts_with(src.file_path, rtrim(p.path, '/') || '/'))
		ORDER BY src.id, lib.enabled DESC, mil.media_folder_id, length(p.path)` + lock
	rows, err := db.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	choices, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (fileLibrary, error) {
		var c fileLibrary
		err := row.Scan(&c.id, &c.path, &c.folderID, &c.root, &c.kind, &c.listed)
		return c, err
	})
	// Only the outermost matching root supplies ignore rules for each library.
	return slices.CompactFunc(choices, func(a, b fileLibrary) bool {
		return a.id == b.id && a.folderID == b.folderID
	}), err
}

// checkFileLibraries picks the library that takes over each file. It reads
// ignore rules without holding a connection or any row locks. The first
// library whose rules admit the file wins. Rules that cannot be read prove
// nothing, so the file then goes to the first such library, but never adds an
// episode there that the rules may exclude.
func checkFileLibraries(ctx context.Context, choices []fileLibrary) (map[int]int, error) {
	rules := make(scanignore.FileFilter)
	destinations := make(map[int]int, len(choices))
	confirmed := make(map[int]bool, len(choices))
	for _, c := range choices {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if confirmed[c.id] {
			continue
		}
		root := filepath.Clean(c.root)
		if scanignore.SkippedFileName(c.path) || (librarykind.IsMovie(c.kind) && scanignore.MovieSupplementalPath(c.path, root)) {
			continue
		}
		ignored, err := rules.FileIgnored(ctx, c.path, root)
		if _, found := destinations[c.id]; ignored || (err != nil && (found || !c.listed)) {
			continue
		}
		destinations[c.id] = c.folderID
		confirmed[c.id] = err == nil
	}
	return destinations, ctx.Err()
}

var (
	errFileLibrariesChanged = errors.New("overlapping library paths changed during cleanup")
	errFileRowsBusy         = errors.New("overlapping library files were locked during cleanup")
)

// LibraryFileRemoval counts newly missing files and actual deletes. A deleted
// missing file may be the last link to a title hidden in an earlier scan.
type LibraryFileRemoval struct {
	Deleted, Missing  int
	DeletedContentIDs []string
}

// RemoveLibraryFiles transfers shared files in place. A removed path gives
// linked files the usual removal grace. Deleting a whole library passes zero.
// guard further limits the source rows, e.g. to paths removed from a library.
// Its arguments start at $2 after folderID.
func RemoveLibraryFiles(ctx context.Context, pool *pgxpool.Pool, folderID int, ids []int, grace time.Duration, guard string, args ...any) (LibraryFileRemoval, error) {
	filter := "media_folder_id = $1" + guard + fmt.Sprintf(" AND id = ANY($%d)", len(args)+2)
	var cutoff *time.Time
	if grace > 0 {
		cutoff = new(time.Now().UTC().Add(-grace))
	}
	var total LibraryFileRemoval
	for batch := range slices.Chunk(ids, folderChildDeleteBatch) {
		result, err := removeLibraryFileBatch(ctx, pool, folderID, batch, cutoff, filter, args)
		if err != nil {
			return total, err
		}
		total.Deleted += result.Deleted
		total.Missing += result.Missing
		total.DeletedContentIDs = append(total.DeletedContentIDs, result.DeletedContentIDs...)
	}
	return total, nil
}

func removeLibraryFileBatch(ctx context.Context, pool *pgxpool.Pool, folderID int, ids []int, cutoff *time.Time, filter string, args []any) (LibraryFileRemoval, error) {
	lockArgs := append([]any{folderID}, args...)
	lockArgs = append(lockArgs, ids)
	sourceRemains := len(args) != 0
	for changes := 0; changes < 3; {
		var result LibraryFileRemoval
		err := retryOnDeadlock(ctx, func() error {
			result = LibraryFileRemoval{}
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
				// A replacement may still be waiting for its match. Keep the
				// missing row that holds its title and date added, without
				// restarting the clock on subsequent scans.
				return tx.QueryRow(ctx, `WITH held AS (
					UPDATE media_files SET missing_since = NOW(), updated_at = GREATEST(updated_at, NOW())
					WHERE media_folder_id = $1 AND id = ANY($2) AND $3::timestamptz IS NOT NULL
					  AND (content_id IS NOT NULL OR episode_id IS NOT NULL) AND missing_since IS NULL
					RETURNING id
				), deleted AS (
					DELETE FROM media_files WHERE media_folder_id = $1 AND id = ANY($2)
					  AND ($3 IS NULL OR (content_id IS NULL AND episode_id IS NULL) OR missing_since < $3)
					RETURNING id, extra_id, content_id, missing_since
				)`+ClearEmptiedExtraStillsCTE+`
				SELECT count(*), (SELECT count(*) FROM held), array_agg(DISTINCT content_id)
					FILTER (WHERE missing_since IS NOT NULL AND content_id IS NOT NULL)
				FROM deleted`, folderID, locked, cutoff).Scan(&result.Deleted, &result.Missing, &result.DeletedContentIDs)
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
				return errFileRowsBusy
			})
		})
		// A scan of the surviving library keeps writing these rows. Having
		// waited for it says nothing about the paths, so only a change found
		// under the locks counts toward giving up.
		if errors.Is(err, errFileRowsBusy) {
			continue
		}
		if errors.Is(err, errFileLibrariesChanged) {
			changes++
			continue
		}
		return result, err
	}
	return LibraryFileRemoval{}, errFileLibrariesChanged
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

func transferSharedFiles(ctx context.Context, tx pgx.Tx, folderID int, locked []int, destinations map[int]int, sourceRemains bool) error {
	var moved, owners []int
	for _, id := range locked {
		if owner, ok := destinations[id]; ok {
			moved = append(moved, id)
			owners = append(owners, owner)
		}
	}
	if len(moved) == 0 {
		return nil
	}

	// Advance the sighting so an older scan cannot retire the transferred
	// row. A departure belongs to the old library's group, but the provider
	// check follows the file.
	var items, episodes []string
	if err := tx.QueryRow(ctx, `WITH moved AS (
		UPDATE media_files mf SET media_folder_id = dest.folder_id, updated_at = clock_timestamp(),
			identity_json = mf.identity_json - 'pending_departure'
		FROM unnest($2::bigint[], $3::bigint[]) dest(id, folder_id)
		WHERE mf.media_folder_id = $1 AND mf.id = dest.id
		RETURNING mf.content_id, mf.episode_id
	)
	SELECT array_agg(DISTINCT content_id) FILTER (WHERE content_id IS NOT NULL),
	       array_agg(DISTINCT episode_id) FILTER (WHERE episode_id IS NOT NULL)
	FROM moved`, folderID, moved, owners).Scan(&items, &episodes); err != nil {
		return err
	}
	// Drop stale source links in the transfer transaction. Folder deletion
	// removes all its links.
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
