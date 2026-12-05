package scanner

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/models"
)

// MaxUnsupportedFileNames caps the file names kept for one directory and
// reason. A Blu-ray STREAM folder can hold hundreds of clips; the file count
// still counts them all.
const MaxUnsupportedFileNames = 100

// GroupUnsupportedFiles groups the files a scan skipped by directory and
// reason, the shape the admin list keeps them in. Groups are ordered by
// directory and reason, and each keeps its files' names in name order, up to
// MaxUnsupportedFileNames.
func GroupUnsupportedFiles(folderID int, files []UnsupportedFile) []models.UnsupportedMediaFileGroup {
	type groupKey struct{ dir, reason string }
	groups := make(map[groupKey]*models.UnsupportedMediaFileGroup)
	for _, file := range files {
		key := groupKey{dir: filepath.Dir(file.Path), reason: file.Reason}
		group := groups[key]
		if group == nil {
			group = &models.UnsupportedMediaFileGroup{
				MediaFolderID: folderID,
				DirectoryPath: key.dir,
				Reason:        key.reason,
			}
			groups[key] = group
		}
		group.FileCount++
		group.FileNames = append(group.FileNames, filepath.Base(file.Path))
	}
	out := make([]models.UnsupportedMediaFileGroup, 0, len(groups))
	for _, group := range groups {
		sort.Strings(group.FileNames)
		if len(group.FileNames) > MaxUnsupportedFileNames {
			group.FileNames = group.FileNames[:MaxUnsupportedFileNames]
		}
		out = append(out, *group)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].DirectoryPath != out[j].DirectoryPath {
			return out[i].DirectoryPath < out[j].DirectoryPath
		}
		return out[i].Reason < out[j].Reason
	})
	return out
}

// UnsupportedFileRepository keeps the files library scans skipped because of
// their type, for the admin list.
type UnsupportedFileRepository struct {
	pool *pgxpool.Pool
}

// NewUnsupportedFileRepository creates an UnsupportedFileRepository.
func NewUnsupportedFileRepository(pool *pgxpool.Pool) *UnsupportedFileRepository {
	return &UnsupportedFileRepository{pool: pool}
}

const unsupportedFileColumns = `media_folder_id, directory_path, reason, file_count, file_names, first_seen_at, last_seen_at`

// unsupportedFileBatchSize caps the statements one database batch carries
// when a scan records what it found, so a library with many skipped folders
// sends several bounded batches instead of one. A var, not a const, so DB
// tests can shrink it to cross a batch boundary.
var unsupportedFileBatchSize = 500

// lockUnsupportedFiles makes the writes of one library's skipped-file rows
// take turns for the rest of tx. Scans of the same library can run at once on
// different servers, and two Replace transactions that lock rows in different
// orders would otherwise deadlock and lose one scan's list.
func lockUnsupportedFiles(ctx context.Context, tx pgx.Tx, folderID int) error {
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('unsupported-media-files:' || $1::int::text, 0))`, folderID); err != nil {
		return fmt.Errorf("locking unsupported files for folder %d: %w", folderID, err)
	}
	return nil
}

// Replace records what a scan of the given scopes, started at startedAt, found
// in a library. Groups it found are inserted or refreshed; rows under a scope
// that it did not find are deleted, except at or under a protected path, whose
// contents the scan could not see, and rows another scan refreshed after this
// one started: a subtree scan can run alongside a library scan. A nil scopes
// covers the whole library.
//
// unreadableEntries are the protected paths that may be single files the walk
// could not read, which leaves the groups of the directory holding each one
// only partly seen. That directory's rows are kept too, though not the rest
// of its tree. A directory the walk could not read protects only its own
// tree. A group the scan found in a protected place is only inserted when
// new, so a partial count does not overwrite the stored one.
//
// A row's last_seen_at is the start of the scan that last wrote it, and a
// scan does not overwrite a row written by one that started later, so a long
// library scan finishing after a newer subtree scan keeps the newer count.
func (r *UnsupportedFileRepository) Replace(
	ctx context.Context,
	folderID int,
	scopes []string,
	protectedPaths []string,
	unreadableEntries []string,
	startedAt time.Time,
	groups []models.UnsupportedMediaFileGroup,
) error {
	if scopes != nil {
		scopes = cleanPaths(scopes)
		// A group outside the scopes, such as the folder holding a file the
		// scan was pointed at, was only partly seen; leave its stored row be.
		groups = slices.DeleteFunc(slices.Clone(groups), func(group models.UnsupportedMediaFileGroup) bool {
			return !pathWithinAnyRoot(group.DirectoryPath, scopes)
		})
	}
	protectedPaths = cleanPaths(protectedPaths)
	protectedParents := make([]string, 0, len(unreadableEntries))
	for _, path := range cleanPaths(unreadableEntries) {
		if parent := filepath.Dir(path); parent != path {
			protectedParents = append(protectedParents, parent)
		}
	}
	dirs := make([]string, 0, len(groups))
	reasons := make([]string, 0, len(groups))
	for _, group := range groups {
		dirs = append(dirs, group.DirectoryPath)
		reasons = append(reasons, group.Reason)
	}
	upserts := queueInBatches(groups, func(batch *pgx.Batch, group models.UnsupportedMediaFileGroup) {
		if groupDirProtected(group.DirectoryPath, protectedPaths, protectedParents) {
			batch.Queue(`
				INSERT INTO unsupported_media_files (
					media_folder_id, directory_path, reason, file_count, file_names, first_seen_at, last_seen_at
				)
				VALUES ($1, $2, $3, $4, $5, $6, $6)
				ON CONFLICT (media_folder_id, directory_path, reason) DO NOTHING
			`, folderID, group.DirectoryPath, group.Reason, group.FileCount, group.FileNames, startedAt)
			return
		}
		batch.Queue(`
			INSERT INTO unsupported_media_files (
				media_folder_id, directory_path, reason, file_count, file_names, first_seen_at, last_seen_at
			)
			VALUES ($1, $2, $3, $4, $5, $6, $6)
			ON CONFLICT (media_folder_id, directory_path, reason) DO UPDATE
			SET file_count = EXCLUDED.file_count,
				file_names = EXCLUDED.file_names,
				last_seen_at = EXCLUDED.last_seen_at
			WHERE unsupported_media_files.last_seen_at <= EXCLUDED.last_seen_at
		`, folderID, group.DirectoryPath, group.Reason, group.FileCount, group.FileNames, startedAt)
	})
	return pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		if err := lockUnsupportedFiles(ctx, tx, folderID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			DELETE FROM unsupported_media_files u
			WHERE u.media_folder_id = $1
			  AND ($2::text[] IS NULL OR EXISTS (
				SELECT 1 FROM unnest($2::text[]) AS scope(path)
				WHERE u.directory_path = scope.path OR strpos(u.directory_path, scope.path || '/') = 1
			  ))
			  AND NOT EXISTS (
				SELECT 1 FROM unnest($3::text[]) AS protected(path)
				WHERE u.directory_path = protected.path OR strpos(u.directory_path, protected.path || '/') = 1
			  )
			  AND NOT (u.directory_path = ANY($7::text[]))
			  AND NOT EXISTS (
				SELECT 1 FROM unnest($4::text[], $5::text[]) AS found(directory_path, reason)
				WHERE found.directory_path = u.directory_path AND found.reason = u.reason
			  )
			  AND u.last_seen_at < $6
		`, folderID, scopes, protectedPaths, dirs, reasons, startedAt, protectedParents); err != nil {
			return fmt.Errorf("deleting stale unsupported files for folder %d: %w", folderID, err)
		}
		if err := sendBatches(ctx, tx, upserts); err != nil {
			return fmt.Errorf("recording unsupported files for folder %d: %w", folderID, err)
		}
		return nil
	})
}

// AddNew records the groups a scan found that are not stored yet and leaves
// every stored row as it is. The empty-root guard stops a scan before cleanup,
// so that scan neither refreshes nor removes what earlier scans recorded, but
// the files it found still explain why the library looks empty.
func (r *UnsupportedFileRepository) AddNew(ctx context.Context, folderID int, startedAt time.Time, groups []models.UnsupportedMediaFileGroup) error {
	if len(groups) == 0 {
		return nil
	}
	inserts := queueInBatches(groups, func(batch *pgx.Batch, group models.UnsupportedMediaFileGroup) {
		batch.Queue(`
			INSERT INTO unsupported_media_files (
				media_folder_id, directory_path, reason, file_count, file_names, first_seen_at, last_seen_at
			)
			VALUES ($1, $2, $3, $4, $5, $6, $6)
			ON CONFLICT (media_folder_id, directory_path, reason) DO NOTHING
		`, folderID, group.DirectoryPath, group.Reason, group.FileCount, group.FileNames, startedAt)
	})
	// One transaction, as when this was a single batch: a failure adds nothing.
	if err := pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		if err := lockUnsupportedFiles(ctx, tx, folderID); err != nil {
			return err
		}
		return sendBatches(ctx, tx, inserts)
	}); err != nil {
		return fmt.Errorf("adding unsupported files for folder %d: %w", folderID, err)
	}
	return nil
}

// queueInBatches queues one statement per group, starting a new batch every
// unsupportedFileBatchSize statements.
func queueInBatches(groups []models.UnsupportedMediaFileGroup, queue func(*pgx.Batch, models.UnsupportedMediaFileGroup)) []*pgx.Batch {
	batches := make([]*pgx.Batch, 0, (len(groups)+unsupportedFileBatchSize-1)/unsupportedFileBatchSize)
	for i, group := range groups {
		if i%unsupportedFileBatchSize == 0 {
			batches = append(batches, &pgx.Batch{})
		}
		queue(batches[len(batches)-1], group)
	}
	return batches
}

// sendBatches sends the batches in order on tx, closing each before the next.
func sendBatches(ctx context.Context, tx pgx.Tx, batches []*pgx.Batch) error {
	for _, batch := range batches {
		if err := tx.SendBatch(ctx, batch).Close(); err != nil {
			return err
		}
	}
	return nil
}

// unsupportedFileSearchWhere is the search ListPage and Count share, so a
// page and its total always agree on which rows match. $2 holds the reasons
// whose code, label or message matches, from unsupportedReasonsMatching.
const unsupportedFileSearchWhere = `$1 = '' OR strpos(lower(directory_path), lower($1)) > 0
 OR EXISTS (SELECT 1 FROM unnest(file_names) AS name WHERE strpos(lower(name), lower($1)) > 0)
 OR reason = ANY($2::text[])
 OR media_folder_id IN (SELECT id FROM media_folders WHERE strpos(lower(name), lower($1)) > 0)`

// ListPage answers a page of rows matching the search, newest first by when
// each was first found. Every library scan refreshes last_seen_at, so that
// order would put whatever the last scan touched first.
func (r *UnsupportedFileRepository) ListPage(ctx context.Context, search string, limit, offset int) ([]models.UnsupportedMediaFileGroup, error) {
	rows, err := r.pool.Query(ctx, `SELECT `+unsupportedFileColumns+` FROM unsupported_media_files
 WHERE `+unsupportedFileSearchWhere+`
 ORDER BY first_seen_at DESC, media_folder_id ASC, directory_path ASC, reason ASC LIMIT $3 OFFSET $4`, search, unsupportedReasonsMatching(search), limit, max(offset, 0))
	if err != nil {
		return nil, fmt.Errorf("listing unsupported file page: %w", err)
	}
	defer rows.Close()
	groups := make([]models.UnsupportedMediaFileGroup, 0)
	for rows.Next() {
		var group models.UnsupportedMediaFileGroup
		if err := rows.Scan(
			&group.MediaFolderID,
			&group.DirectoryPath,
			&group.Reason,
			&group.FileCount,
			&group.FileNames,
			&group.FirstSeenAt,
			&group.LastSeenAt,
		); err != nil {
			return nil, fmt.Errorf("scanning unsupported file row: %w", err)
		}
		groups = append(groups, group)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating unsupported file rows: %w", err)
	}
	return groups, nil
}

// Count answers how many rows match the search across every page.
func (r *UnsupportedFileRepository) Count(ctx context.Context, search string) (int, error) {
	var total int
	if err := r.pool.QueryRow(ctx, `SELECT COUNT(*) FROM unsupported_media_files WHERE `+unsupportedFileSearchWhere, search, unsupportedReasonsMatching(search)).Scan(&total); err != nil {
		return 0, fmt.Errorf("counting unsupported files: %w", err)
	}
	return total, nil
}

// groupDirProtected reports whether Replace keeps the stored rows of dir: dir
// is at or under a protected path, or is the directory holding an unreadable
// entry.
func groupDirProtected(dir string, protectedPaths, protectedParents []string) bool {
	for _, path := range protectedPaths {
		if dir == path || strings.HasPrefix(dir, path+string(filepath.Separator)) {
			return true
		}
	}
	return slices.Contains(protectedParents, dir)
}

func cleanPaths(paths []string) []string {
	out := make([]string, 0, len(paths))
	for _, path := range paths {
		out = append(out, filepath.Clean(path))
	}
	return out
}
