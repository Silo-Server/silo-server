package metadata

import (
	"context"
	"fmt"
	"path/filepath"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/pathscope"
)

const (
	// skippedReasonSeriesInMovieLibrary marks roots holding TV episodes dropped
	// into a strict movie library. The movie match queue durably excludes files
	// beneath such roots (see movieQueueFileBaseEligibleCond); deleting the row
	// makes the files eligible for matching again.
	skippedReasonSeriesInMovieLibrary = models.SkippedRootSeriesInMovieLibrary
	// skippedReasonMissingFolderIDs marks roots whose folder names carry no
	// provider IDs. Recorded for diagnostics only; matching still proceeds.
	skippedReasonMissingFolderIDs = "missing_folder_ids"
)

// SkippedRootRepository persists media roots that were skipped during scans.
type SkippedRootRepository struct {
	pool *pgxpool.Pool
}

// NewSkippedRootRepository creates a new SkippedRootRepository.
func NewSkippedRootRepository(pool *pgxpool.Pool) *SkippedRootRepository {
	return &SkippedRootRepository{pool: pool}
}

const skippedRootColumns = `media_folder_id, root_path, reason, sample_file_path, file_count, first_seen_at, last_seen_at`

func scanSkippedRoots(rows pgx.Rows) ([]*models.SkippedMediaRoot, error) {
	var roots []*models.SkippedMediaRoot
	for rows.Next() {
		var root models.SkippedMediaRoot
		if err := rows.Scan(
			&root.MediaFolderID,
			&root.RootPath,
			&root.Reason,
			&root.SampleFilePath,
			&root.FileCount,
			&root.FirstSeenAt,
			&root.LastSeenAt,
		); err != nil {
			return nil, fmt.Errorf("scanning skipped media root row: %w", err)
		}
		roots = append(roots, &root)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating skipped media root rows: %w", err)
	}
	if roots == nil {
		roots = []*models.SkippedMediaRoot{}
	}
	return roots, nil
}

// Upsert inserts or updates a skipped media root keyed by folder and root path.
func (r *SkippedRootRepository) Upsert(ctx context.Context, root models.SkippedMediaRoot) error {
	query := `
		INSERT INTO skipped_media_roots (
			media_folder_id, root_path, reason, sample_file_path, file_count, first_seen_at, last_seen_at
		)
		VALUES ($1, $2, $3, $4, $5, NOW(), NOW())
		ON CONFLICT (media_folder_id, root_path) DO UPDATE
		SET reason = EXCLUDED.reason,
			sample_file_path = EXCLUDED.sample_file_path,
			file_count = EXCLUDED.file_count,
			last_seen_at = NOW()
	`
	_, err := r.pool.Exec(ctx, query,
		root.MediaFolderID,
		root.RootPath,
		root.Reason,
		root.SampleFilePath,
		root.FileCount,
	)
	if err != nil {
		return fmt.Errorf("upserting skipped media root: %w", err)
	}
	return nil
}

// UpsertObservedFile records a skipped media root observed through a single
// file, deriving file_count from the media_files currently present beneath the
// root. Unlike Upsert, repeated per-file calls stay accurate and idempotent: a
// 34-episode pack converges on file_count=34 instead of overwriting it with
// each caller's partial count.
func (r *SkippedRootRepository) UpsertObservedFile(ctx context.Context, folderID int, rootPath, reason, sampleFilePath string) error {
	cleanRoot := filepath.Clean(rootPath)
	lower, upper := pathscope.DescendantRange(cleanRoot)
	query := `
		INSERT INTO skipped_media_roots (
			media_folder_id, root_path, reason, sample_file_path, file_count, first_seen_at, last_seen_at
		)
		VALUES ($1, $2, $3, $4,
			GREATEST(1, (
				SELECT COUNT(*)
				FROM media_files mf
				WHERE mf.media_folder_id = $1
				  AND mf.missing_since IS NULL
				  AND mf.file_path ~>=~ $5
				  AND mf.file_path ~<~ $6
			)),
			NOW(), NOW())
		ON CONFLICT (media_folder_id, root_path) DO UPDATE
		SET reason = EXCLUDED.reason,
			sample_file_path = EXCLUDED.sample_file_path,
			file_count = EXCLUDED.file_count,
			last_seen_at = NOW()
	`
	_, err := r.pool.Exec(ctx, query, folderID, cleanRoot, reason, sampleFilePath, lower, upper)
	if err != nil {
		return fmt.Errorf("upserting observed skipped media root: %w", err)
	}
	return nil
}

// Delete removes one skipped media root.
func (r *SkippedRootRepository) Delete(ctx context.Context, folderID int, rootPath string) error {
	_, err := r.pool.Exec(ctx,
		`DELETE FROM skipped_media_roots WHERE media_folder_id = $1 AND root_path = $2`,
		folderID, rootPath,
	)
	if err != nil {
		return fmt.Errorf("deleting skipped media root: %w", err)
	}
	return nil
}

// DeleteMissingByFolder removes skipped roots for a folder that were not seen
// during an authoritative full-library scan.
func (r *SkippedRootRepository) DeleteMissingByFolder(ctx context.Context, folderID int, seenRoots []string) error {
	if seenRoots == nil {
		seenRoots = []string{}
	}

	_, err := r.pool.Exec(ctx, `
		DELETE FROM skipped_media_roots
		WHERE media_folder_id = $1
		  AND NOT (root_path = ANY($2))
	`, folderID, seenRoots)
	if err != nil {
		return fmt.Errorf("deleting missing skipped media roots by folder: %w", err)
	}
	return nil
}

// DeleteMissingInScope removes skipped roots under scopePath that were not seen.
func (r *SkippedRootRepository) DeleteMissingInScope(ctx context.Context, folderID int, scopePath string, seenRoots []string) error {
	if seenRoots == nil {
		seenRoots = []string{}
	}

	scopePath = filepath.Clean(scopePath)

	_, err := r.pool.Exec(ctx, `
		DELETE FROM skipped_media_roots
		WHERE media_folder_id = $1
		  AND (root_path = $2 OR strpos(root_path, $2 || '/') = 1)
		  AND NOT (root_path = ANY($3))
	`, folderID, scopePath, seenRoots)
	if err != nil {
		return fmt.Errorf("deleting missing skipped media roots in scope: %w", err)
	}
	return nil
}

// ListByFolder returns skipped roots for a folder ordered by most recent sighting.
func (r *SkippedRootRepository) ListByFolder(ctx context.Context, folderID int) ([]*models.SkippedMediaRoot, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT `+skippedRootColumns+`
		FROM skipped_media_roots
		WHERE media_folder_id = $1
		ORDER BY last_seen_at DESC, root_path ASC
	`, folderID)
	if err != nil {
		return nil, fmt.Errorf("listing skipped media roots by folder: %w", err)
	}
	defer rows.Close()
	return scanSkippedRoots(rows)
}

// ListAll returns all skipped roots ordered by most recent sighting.
func (r *SkippedRootRepository) ListAll(ctx context.Context) ([]*models.SkippedMediaRoot, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT `+skippedRootColumns+`
		FROM skipped_media_roots
		ORDER BY last_seen_at DESC, media_folder_id ASC, root_path ASC
	`)
	if err != nil {
		return nil, fmt.Errorf("listing skipped media roots: %w", err)
	}
	defer rows.Close()
	return scanSkippedRoots(rows)
}

// skippedRootListWhere is the filter ListPage and Count share, so a page and its
// total always agree on which rows match. A name without provider IDs is only
// worth reporting while something under the root has no match: a title can also
// be identified by its NFO, its name or an admin. A scan records a file's
// canonical root and the matcher its observed one; for a movie directly in the
// library folder those differ.
const skippedRootListWhere = `($1 = '' OR strpos(lower(s.root_path), lower($1)) > 0 OR strpos(lower(s.reason), lower($1)) > 0
 OR s.media_folder_id IN (SELECT id FROM media_folders WHERE strpos(lower(name), lower($1)) > 0))
 AND (s.reason <> '` + skippedReasonMissingFolderIDs + `'
  OR NOT EXISTS (
	SELECT 1 FROM media_files f
	WHERE f.media_folder_id = s.media_folder_id AND (f.canonical_root_path = s.root_path OR f.observed_root_path = s.root_path) AND f.missing_since IS NULL)
  OR EXISTS (
	SELECT 1 FROM media_files f
	LEFT JOIN media_items i ON i.content_id = f.content_id
	WHERE f.media_folder_id = s.media_folder_id AND (f.canonical_root_path = s.root_path OR f.observed_root_path = s.root_path) AND f.missing_since IS NULL
	  AND lower(trim(COALESCE(i.status, ''))) <> 'matched'))`

// ListPage bounds diagnostics in the database and searches before pagination.
func (r *SkippedRootRepository) ListPage(ctx context.Context, search string, limit, offset int) ([]*models.SkippedMediaRoot, error) {
	rows, err := r.pool.Query(ctx, `SELECT `+skippedRootColumns+` FROM skipped_media_roots s
 WHERE `+skippedRootListWhere+`
 ORDER BY last_seen_at DESC, media_folder_id ASC, root_path ASC LIMIT $2 OFFSET $3`, search, limit, max(offset, 0))
	if err != nil {
		return nil, fmt.Errorf("listing skipped root page: %w", err)
	}
	defer rows.Close()
	return scanSkippedRoots(rows)
}

// Count answers how many skipped roots ListPage lists for the search across every page.
func (r *SkippedRootRepository) Count(ctx context.Context, search string) (int, error) {
	var total int
	if err := r.pool.QueryRow(ctx, `SELECT COUNT(*) FROM skipped_media_roots s WHERE `+skippedRootListWhere, search).Scan(&total); err != nil {
		return 0, fmt.Errorf("counting skipped roots: %w", err)
	}
	return total, nil
}
