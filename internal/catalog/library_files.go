package catalog

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/fspath"
	"github.com/Silo-Server/silo-server/internal/librarykind"
	"github.com/Silo-Server/silo-server/internal/rootcheck"
	"github.com/Silo-Server/silo-server/internal/scanignore"
)

// A path has just one media_files row, owned by the last library to scan
// it; shared_library_ids names the others that did. A membership alone may
// refer to another edition. Check the actual file's path against the member
// library's roots, including for extras, whose membership belongs to their
// parent.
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
		excluded, err := libraryExcludesFile(ctx, rules, c.path, c.root, c.kind)
		if _, found := destinations[c.id]; excluded || (err != nil && (found || !c.listed)) {
			continue
		}
		destinations[c.id] = c.folderID
		confirmed[c.id] = err == nil
	}
	return destinations, ctx.Err()
}

// libraryExcludesFile reports whether a scan of a kind library leaves out the
// file at path under root, the library's outermost root above it. An error
// means the ignore rules could not be read.
func libraryExcludesFile(ctx context.Context, rules scanignore.FileFilter, path, root, kind string) (bool, error) {
	root = filepath.Clean(root)
	if scanignore.SkippedFileName(path) || (librarykind.IsMovie(kind) && scanignore.MovieSupplementalPath(path, root)) {
		return true, nil
	}
	return rules.FileIgnored(ctx, path, root)
}

// itemLibrariesSQL selects the memberships that item $1 gains from a match in
// library $2: that library, and every library of the item's shared files. When
// two overlapping libraries scan a file before it is matched, only one of them
// matches it, and the other can take the file over meanwhile. Inserts go in
// content ID, then library ID order, so that a match and a scan's repair of the
// same title cannot deadlock.
const itemLibrariesSQL = `
		SELECT $1::text, $2::int
		UNION
		SELECT mf.content_id, lib.id
		FROM media_files mf
		JOIN media_folders lib ON lib.id = mf.media_folder_id OR lib.id = ANY(mf.shared_library_ids)
		WHERE mf.content_id = $1 AND mf.shared_library_ids <> '{}'
		  AND mf.missing_since IS NULL AND mf.extra_id IS NULL`

// overlappingLibrariesSQL selects library $1 and the libraries with a root above,
// below or equal to one of its roots.
const overlappingLibrariesSQL = `
			SELECT $1::int
			UNION
			SELECT other.media_folder_id
			FROM media_folder_paths own
			JOIN media_folder_paths other ON other.path NOT IN ('', '.')
			 AND (starts_with(rtrim(other.path, '/') || '/', rtrim(own.path, '/') || '/')
			   OR starts_with(rtrim(own.path, '/') || '/', rtrim(other.path, '/') || '/'))
			WHERE own.media_folder_id = $1 AND own.path NOT IN ('', '.')`

// DropExcludedSharedFiles ends a library's claim on files another library owns
// once none of its roots contains them, its rules leave them out, or they are
// gone from disk. Only the owner marks a file missing, so without the last one a
// deleted title would stay listed here. A full scan calls it after taking every
// file it admits, so few rows are left to check. Rules that cannot be read,
// files under protectedRoots, which the scan could not reach, and files absent
// under a root of the library that is offline or empty, as a dropped mount leaves
// it, prove nothing, and the claim stays. If they are really gone, it ends once
// their owner retires them.
func DropExcludedSharedFiles(ctx context.Context, pool *pgxpool.Pool, folderID int, protectedRoots []string) error {
	rows, err := pool.Query(ctx, `
		SELECT mf.id, mf.file_path, lib.type,
		       COALESCE((SELECT p.path FROM media_folder_paths p
				WHERE p.media_folder_id = lib.id AND p.path NOT IN ('', '.')
				  AND (mf.file_path = p.path OR starts_with(mf.file_path, rtrim(p.path, '/') || '/'))
				ORDER BY length(p.path) LIMIT 1), '')
		FROM media_files mf JOIN media_folders lib ON lib.id = $1
		WHERE mf.shared_library_ids <> '{}' AND mf.shared_library_ids && ARRAY[$1]::int[]`, folderID)
	if err != nil {
		return fmt.Errorf("listing shared files: %w", err)
	}
	files, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (fileLibrary, error) {
		var f fileLibrary
		err := row.Scan(&f.id, &f.path, &f.kind, &f.root)
		return f, err
	})
	if err != nil {
		return fmt.Errorf("listing shared files: %w", err)
	}
	gone := make(map[int]bool)
	for _, f := range files {
		if err := ctx.Err(); err != nil {
			return err
		}
		if f.root != "" && goneFromDisk(ctx, f.path, protectedRoots) {
			gone[f.id] = true
		}
	}
	// Probe after the files, so a mount that dropped in between counts.
	var suspect []string
	if len(gone) > 0 {
		if suspect, err = offlineOrEmptyRoots(ctx, pool, folderID); err != nil {
			return err
		}
	}
	rules := make(scanignore.FileFilter)
	var excluded []int
	var paths []string
	for _, f := range files {
		if err := ctx.Err(); err != nil {
			return err
		}
		if gone[f.id] && underAnyRoot(f.path, suspect) {
			continue
		}
		if f.root != "" && !gone[f.id] {
			if out, err := libraryExcludesFile(ctx, rules, f.path, f.root, f.kind); err != nil || !out {
				continue
			}
		}
		excluded = append(excluded, f.id)
		paths = append(paths, f.path)
	}
	for start := 0; start < len(excluded); start += folderChildDeleteBatch {
		end := min(start+folderChildDeleteBatch, len(excluded))
		if err := retryOnDeadlock(ctx, func() error {
			// A row that moved since was judged at its old path.
			_, err := pool.Exec(ctx, `UPDATE media_files mf
				SET shared_library_ids = array_remove(mf.shared_library_ids, $1::int)
				FROM unnest($2::bigint[], $3::text[]) checked(id, path)
				WHERE mf.id = checked.id AND mf.file_path = checked.path`, folderID, excluded[start:end], paths[start:end])
			return err
		}); err != nil {
			return fmt.Errorf("dropping excluded shared files: %w", err)
		}
	}
	return nil
}

// offlineOrEmptyRoots returns the library's roots that cannot be read or hold
// nothing.
func offlineOrEmptyRoots(ctx context.Context, pool *pgxpool.Pool, folderID int) ([]string, error) {
	rows, err := pool.Query(ctx, `SELECT path FROM media_folder_paths WHERE media_folder_id = $1 AND path NOT IN ('', '.')`, folderID)
	if err != nil {
		return nil, fmt.Errorf("listing library roots: %w", err)
	}
	roots, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("listing library roots: %w", err)
	}
	var suspect []string
	for i, probe := range rootcheck.ProbeRoots(ctx, roots) {
		if !probe.Reachable || probe.Empty {
			suspect = append(suspect, roots[i])
		}
	}
	return suspect, nil
}

func underAnyRoot(path string, roots []string) bool {
	return slices.ContainsFunc(roots, func(root string) bool {
		root = strings.TrimRight(root, "/")
		return path == root || strings.HasPrefix(path, root+"/")
	})
}

// goneFromDisk reports whether path, outside protectedRoots, no longer exists.
func goneFromDisk(ctx context.Context, path string, protectedRoots []string) bool {
	if underAnyRoot(path, protectedRoots) {
		return false
	}
	_, err := fspath.LstatContext(ctx, path)
	return errors.Is(err, fs.ErrNotExist)
}

var (
	errFileLibrariesChanged = errors.New("overlapping library paths changed during cleanup")
	errFileRowsBusy         = errors.New("overlapping library files were locked during cleanup")
)

// RemoveLibraryFiles transfers shared files in place and deletes the rest.
// guard further limits the source rows, e.g. to paths removed from a library.
// Its arguments start at $2 after folderID. Only actual deletes count.
func RemoveLibraryFiles(ctx context.Context, pool *pgxpool.Pool, folderID int, ids []int, guard string, args ...any) (int, error) {
	filter := "media_folder_id = $1" + guard + fmt.Sprintf(" AND id = ANY($%d)", len(args)+2)
	var deleted int
	for batch := range slices.Chunk(ids, folderChildDeleteBatch) {
		n, err := removeLibraryFileBatch(ctx, pool, folderID, batch, filter, args, false)
		if err != nil {
			return deleted, err
		}
		deleted += n
	}
	return deleted, nil
}

// HandOffSharedFiles gives the files that are still on disk to another library
// that lists their title and admits them. files maps the IDs that a scan of
// library folderID did not see to the paths it listed them at. The scan calls this
// before it retires them: a new ignore rule there says nothing about the
// libraries that share the file. Rows written at or after before, when set, and
// rows that moved to another path are left alone. A file nobody takes stays as it
// is. It returns the files the caller must not retire, because they could not be
// checked or handed over, with the reason.
func HandOffSharedFiles(ctx context.Context, pool *pgxpool.Pool, folderID int, files map[int]string, before *time.Time) ([]int, error) {
	const filter = `media_folder_id = $1 AND shared_library_ids <> '{}' AND missing_since IS NULL
		AND ($2::timestamptz IS NULL OR updated_at < $2)
		AND NOT (identity_json ?| ARRAY['pending_move', 'pending_departure'])
		AND (id, file_path) IN (SELECT * FROM unnest($3::bigint[], $4::text[])) AND id = ANY($5)`
	ids := slices.Sorted(maps.Keys(files))
	args := func(ids []int) []any {
		paths := make([]string, len(ids))
		for i, id := range ids {
			paths[i] = files[id]
		}
		return []any{before, ids, paths}
	}
	rows, err := pool.Query(ctx, "SELECT id FROM media_files WHERE "+filter+" ORDER BY id", append(append([]any{folderID}, args(ids)...), ids)...)
	if err != nil {
		return ids, fmt.Errorf("listing unseen shared files: %w", err)
	}
	shared, err := pgx.CollectRows(rows, pgx.RowTo[int])
	if err != nil {
		return ids, fmt.Errorf("listing unseen shared files: %w", err)
	}
	var present, unknown []int
	var unknownErr error
	for _, id := range shared {
		_, err := fspath.StatContext(ctx, files[id])
		if ctx.Err() != nil {
			return ids, ctx.Err()
		}
		switch {
		case err == nil:
			present = append(present, id)
		case !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR):
			unknown = append(unknown, id)
			unknownErr = fmt.Errorf("checking unseen shared files: %w", err)
		}
	}
	for batch := range slices.Chunk(present, folderChildDeleteBatch) {
		if _, err := removeLibraryFileBatch(ctx, pool, folderID, batch, filter, args(batch), true); err != nil {
			return append(unknown, present...), fmt.Errorf("handing off shared files: %w", err)
		}
	}
	return unknown, unknownErr
}

// removeLibraryFileBatch transfers the shared files of one batch and, unless
// keepRest is set, deletes the others.
func removeLibraryFileBatch(ctx context.Context, pool *pgxpool.Pool, folderID int, ids []int, filter string, args []any, keepRest bool) (int, error) {
	lockArgs := append([]any{folderID}, args...)
	lockArgs = append(lockArgs, ids)
	sourceRemains := len(args) != 0
	for changes := 0; changes < 3; {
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
				if err := transferSharedFiles(ctx, tx, folderID, locked, destinations, sourceRemains); err != nil || keepRest {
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
			shared_library_ids = array_remove(array_remove(mf.shared_library_ids, dest.folder_id::int), $1::int),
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
	// A scan has already reconciled the source library. Revisit only links
	// the transfer can have left stale. Folder deletion removes all its links.
	var series []string
	if sourceRemains {
		if len(items) > 0 {
			if _, err := deleteStaleFolderMemberships(ctx, tx, folderID, items, nil, reconcileMissingFiles); err != nil {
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
