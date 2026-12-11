package scanner

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/models"
)

// ScannedRootRepository persists scanner root snapshots.
type ScannedRootRepository struct {
	pool *pgxpool.Pool
}

func NewScannedRootRepository(pool *pgxpool.Pool) *ScannedRootRepository {
	return &ScannedRootRepository{pool: pool}
}

const scannedRootColumns = `media_folder_id, root_path, state, inferred_type, type_confidence,
	title, year, tmdb_id, imdb_id, tvdb_id, observed_file_count, sample_file_path,
	evidence_json, override_source, first_seen_at, last_seen_at`

func scanScannedRoot(row pgx.Row) (*models.ScannedMediaRoot, error) {
	var root models.ScannedMediaRoot
	if err := row.Scan(
		&root.MediaFolderID,
		&root.RootPath,
		&root.State,
		&root.InferredType,
		&root.TypeConfidence,
		&root.Title,
		&root.Year,
		&root.TmdbID,
		&root.ImdbID,
		&root.TvdbID,
		&root.ObservedFileCount,
		&root.SampleFilePath,
		&root.EvidenceJSON,
		&root.OverrideSource,
		&root.FirstSeenAt,
		&root.LastSeenAt,
	); err != nil {
		return nil, fmt.Errorf("scanning scanned media root: %w", err)
	}
	return &root, nil
}

func (r *ScannedRootRepository) Get(ctx context.Context, folderID int, rootPath string) (*models.ScannedMediaRoot, error) {
	row := r.pool.QueryRow(ctx, `
		SELECT `+scannedRootColumns+`
		FROM scanned_media_roots
		WHERE media_folder_id = $1 AND root_path = $2
	`, folderID, rootPath)
	root, err := scanScannedRoot(row)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	return root, nil
}

func (r *ScannedRootRepository) ListByFolder(
	ctx context.Context,
	folderID int,
	state string,
	limit,
	offset int,
) ([]models.ScannedMediaRoot, int, error) {
	filterState := strings.TrimSpace(state)

	countQuery := `SELECT COUNT(*) FROM scanned_media_roots WHERE media_folder_id = $1`
	countArgs := []any{folderID}
	if filterState != "" {
		countQuery += ` AND state = $2`
		countArgs = append(countArgs, filterState)
	}

	var total int
	if err := r.pool.QueryRow(ctx, countQuery, countArgs...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("counting scanned media roots: %w", err)
	}

	listQuery := `
		SELECT ` + scannedRootColumns + `
		FROM scanned_media_roots
		WHERE media_folder_id = $1`
	listArgs := []any{folderID}
	argPos := 2
	if filterState != "" {
		listQuery += fmt.Sprintf(` AND state = $%d`, argPos)
		listArgs = append(listArgs, filterState)
		argPos++
	}
	listQuery += fmt.Sprintf(` ORDER BY last_seen_at DESC, root_path ASC LIMIT $%d OFFSET $%d`, argPos, argPos+1)
	listArgs = append(listArgs, limit, offset)

	rows, err := r.pool.Query(ctx, listQuery, listArgs...)
	if err != nil {
		return nil, 0, fmt.Errorf("listing scanned media roots: %w", err)
	}
	defer rows.Close()

	roots := make([]models.ScannedMediaRoot, 0)
	for rows.Next() {
		root, err := scanScannedRoot(rows)
		if err != nil {
			return nil, 0, err
		}
		roots = append(roots, *root)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("iterating scanned media roots: %w", err)
	}
	return roots, total, nil
}

func (r *ScannedRootRepository) Upsert(ctx context.Context, root models.ScannedMediaRoot) error {
	return r.UpsertMany(ctx, []models.ScannedMediaRoot{root})
}

func (r *ScannedRootRepository) UpsertMany(ctx context.Context, rows []models.ScannedMediaRoot) error {
	if len(rows) == 0 {
		return nil
	}
	mediaFolderID := make([]int, 0, len(rows))
	rootPath := make([]string, 0, len(rows))
	state := make([]string, 0, len(rows))
	inferredType := make([]string, 0, len(rows))
	typeConfidence := make([]string, 0, len(rows))
	title := make([]string, 0, len(rows))
	year := make([]int, 0, len(rows))
	tmdbID := make([]string, 0, len(rows))
	imdbID := make([]string, 0, len(rows))
	tvdbID := make([]string, 0, len(rows))
	observedFileCount := make([]int, 0, len(rows))
	sampleFilePath := make([]string, 0, len(rows))
	evidenceJSON := make([][]byte, 0, len(rows))
	overrideSource := make([]string, 0, len(rows))
	for _, row := range rows {
		mediaFolderID = append(mediaFolderID, row.MediaFolderID)
		rootPath = append(rootPath, row.RootPath)
		state = append(state, row.State)
		inferredType = append(inferredType, row.InferredType)
		typeConfidence = append(typeConfidence, row.TypeConfidence)
		title = append(title, row.Title)
		year = append(year, row.Year)
		tmdbID = append(tmdbID, row.TmdbID)
		imdbID = append(imdbID, row.ImdbID)
		tvdbID = append(tvdbID, row.TvdbID)
		observedFileCount = append(observedFileCount, row.ObservedFileCount)
		sampleFilePath = append(sampleFilePath, row.SampleFilePath)
		evidenceJSON = append(evidenceJSON, row.EvidenceJSON)
		overrideSource = append(overrideSource, row.OverrideSource)
	}
	_, err := r.pool.Exec(ctx, `
		WITH incoming AS (
			SELECT *
			FROM unnest($1::integer[], $2::text[], $3::text[], $4::text[],
			$5::text[], $6::text[], $7::integer[], $8::text[],
			$9::text[], $10::text[], $11::integer[], $12::text[],
			$13::jsonb[], $14::text[])
			  AS rows(media_folder_id, root_path, state, inferred_type,
			type_confidence, title, year, tmdb_id,
			imdb_id, tvdb_id, observed_file_count, sample_file_path,
			evidence_json, override_source)
		)
		INSERT INTO scanned_media_roots AS stored (
			media_folder_id, root_path, state, inferred_type,
			type_confidence, title, year, tmdb_id,
			imdb_id, tvdb_id, observed_file_count, sample_file_path,
			evidence_json, override_source
		)
		SELECT media_folder_id, root_path, state, inferred_type,
			type_confidence, title, year, tmdb_id,
			imdb_id, tvdb_id, observed_file_count, sample_file_path,
			COALESCE(evidence_json, '{}'::jsonb), override_source
		FROM incoming
		WHERE NOT EXISTS (
			SELECT 1 FROM scanned_media_roots prior
			WHERE prior.media_folder_id = incoming.media_folder_id
			  AND prior.root_path = incoming.root_path
			  AND (prior.state, prior.inferred_type, prior.type_confidence,
				   prior.title, prior.year, prior.tmdb_id,
				   prior.imdb_id, prior.tvdb_id, prior.observed_file_count,
				   prior.sample_file_path, prior.evidence_json, prior.override_source)
			       IS NOT DISTINCT FROM (incoming.state, incoming.inferred_type, incoming.type_confidence,
				   incoming.title, incoming.year, incoming.tmdb_id,
				   incoming.imdb_id, incoming.tvdb_id, incoming.observed_file_count,
				   incoming.sample_file_path, COALESCE(incoming.evidence_json, '{}'::jsonb), incoming.override_source)
		)
		ORDER BY media_folder_id, root_path
		ON CONFLICT (media_folder_id, root_path) DO UPDATE SET
			state = EXCLUDED.state,
			inferred_type = EXCLUDED.inferred_type,
			type_confidence = EXCLUDED.type_confidence,
			title = EXCLUDED.title,
			year = EXCLUDED.year,
			tmdb_id = EXCLUDED.tmdb_id,
			imdb_id = EXCLUDED.imdb_id,
			tvdb_id = EXCLUDED.tvdb_id,
			observed_file_count = EXCLUDED.observed_file_count,
			sample_file_path = EXCLUDED.sample_file_path,
			evidence_json = EXCLUDED.evidence_json,
			override_source = EXCLUDED.override_source,
			last_seen_at = NOW()
		WHERE (stored.state, stored.inferred_type, stored.type_confidence,
			stored.title, stored.year, stored.tmdb_id,
			stored.imdb_id, stored.tvdb_id, stored.observed_file_count,
			stored.sample_file_path, stored.evidence_json, stored.override_source)
		   IS DISTINCT FROM (EXCLUDED.state, EXCLUDED.inferred_type, EXCLUDED.type_confidence,
			EXCLUDED.title, EXCLUDED.year, EXCLUDED.tmdb_id,
			EXCLUDED.imdb_id, EXCLUDED.tvdb_id, EXCLUDED.observed_file_count,
			EXCLUDED.sample_file_path, EXCLUDED.evidence_json, EXCLUDED.override_source)
	`, mediaFolderID, rootPath, state, inferredType, typeConfidence, title, year,
		tmdbID, imdbID, tvdbID, observedFileCount, sampleFilePath, evidenceJSON, overrideSource)
	if err != nil {
		return fmt.Errorf("reconciling scanned media roots: %w", err)
	}
	return nil
}

func (r *ScannedRootRepository) DeleteMissingInScope(ctx context.Context, folderID int, scopePath string, seenRoots []string) error {
	if seenRoots == nil {
		seenRoots = []string{}
	}
	scopePath = filepath.Clean(scopePath)
	_, err := r.pool.Exec(ctx, `
		DELETE FROM scanned_media_roots
		WHERE media_folder_id = $1
		  AND (root_path = $2 OR strpos(root_path, $2 || '/') = 1)
		  AND NOT (root_path = ANY($3))
	`, folderID, scopePath, seenRoots)
	if err != nil {
		return fmt.Errorf("deleting missing scanned roots in scope: %w", err)
	}
	return nil
}

// DeleteMissingByFolder removes scanned roots for a folder that were not seen
// anywhere in the library during an authoritative full scan.
func (r *ScannedRootRepository) DeleteMissingByFolder(ctx context.Context, folderID int, seenRoots []string) error {
	if seenRoots == nil {
		seenRoots = []string{}
	}
	_, err := r.pool.Exec(ctx, `
		DELETE FROM scanned_media_roots
		WHERE media_folder_id = $1
		  AND NOT (root_path = ANY($2))
	`, folderID, seenRoots)
	if err != nil {
		return fmt.Errorf("deleting missing scanned roots by folder: %w", err)
	}
	return nil
}
