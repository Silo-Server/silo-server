package scanner

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/models"
)

type ScannedGroupRepository struct {
	pool *pgxpool.Pool
}

func NewScannedGroupRepository(pool *pgxpool.Pool) *ScannedGroupRepository {
	return &ScannedGroupRepository{pool: pool}
}

const scannedGroupColumns = `media_folder_id, group_key_version, content_group_key, state, inferred_type,
	type_confidence, base_title, base_year, tmdb_id, imdb_id, tvdb_id, observed_file_count,
	sample_file_path, sample_observed_root_path, evidence_json, override_source, first_seen_at, last_seen_at`

func scanScannedGroup(row pgx.Row) (*models.ScannedMediaGroup, error) {
	var group models.ScannedMediaGroup
	if err := row.Scan(
		&group.MediaFolderID,
		&group.GroupKeyVersion,
		&group.ContentGroupKey,
		&group.State,
		&group.InferredType,
		&group.TypeConfidence,
		&group.BaseTitle,
		&group.BaseYear,
		&group.TmdbID,
		&group.ImdbID,
		&group.TvdbID,
		&group.ObservedFileCount,
		&group.SampleFilePath,
		&group.SampleObservedRootPath,
		&group.EvidenceJSON,
		&group.OverrideSource,
		&group.FirstSeenAt,
		&group.LastSeenAt,
	); err != nil {
		return nil, fmt.Errorf("scanning scanned media group: %w", err)
	}
	return &group, nil
}

func (r *ScannedGroupRepository) Get(
	ctx context.Context,
	folderID int,
	groupKeyVersion int,
	contentGroupKey string,
) (*models.ScannedMediaGroup, error) {
	row := r.pool.QueryRow(ctx, `
		SELECT `+scannedGroupColumns+`
		FROM scanned_media_groups
		WHERE media_folder_id = $1 AND group_key_version = $2 AND content_group_key = $3
	`, folderID, groupKeyVersion, contentGroupKey)
	group, err := scanScannedGroup(row)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	return group, nil
}

// GetForItem returns the scanned group of contentID's files in folderID, as
// the scanner read it from the folder and file names. When the item's files
// there span several groups it returns the one holding most of them, then the
// most recently seen. It returns nil when the item has no grouped file there.
// It reads the files rather than media_item_groups, which the scanner does not
// record for every item (an ID-anchored movie has none).
func (r *ScannedGroupRepository) GetForItem(ctx context.Context, folderID int, contentID string) (*models.ScannedMediaGroup, error) {
	row := r.pool.QueryRow(ctx, `
		SELECT `+scannedGroupColumns+`
		FROM (
			SELECT group_key_version AS file_key_version, content_group_key AS file_group_key, COUNT(*) AS files
			FROM media_files
			WHERE media_folder_id = $1 AND content_id = $2 AND missing_since IS NULL
			GROUP BY group_key_version, content_group_key
		) f
		JOIN scanned_media_groups g
		  ON g.media_folder_id = $1
		 AND g.group_key_version = f.file_key_version
		 AND g.content_group_key = f.file_group_key
		ORDER BY f.files DESC, g.last_seen_at DESC, g.content_group_key ASC
		LIMIT 1
	`, folderID, contentID)
	group, err := scanScannedGroup(row)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	return group, nil
}

// ListByFolder pages one folder's scanned groups, newest first. An empty
// state lists every state; a non-empty search keeps only groups whose
// observed root path, base title or sample file path contains it,
// case-insensitively. The total counts every group the same filters admit.
func (r *ScannedGroupRepository) ListByFolder(
	ctx context.Context,
	folderID int,
	state string,
	search string,
	limit,
	offset int,
) ([]models.ScannedMediaGroup, int, error) {
	filterState := strings.TrimSpace(state)
	filterSearch := strings.TrimSpace(search)

	where := `WHERE media_folder_id = $1`
	args := []any{folderID}
	if filterState != "" {
		args = append(args, filterState)
		where += fmt.Sprintf(` AND state = $%d`, len(args))
	}
	if filterSearch != "" {
		args = append(args, "%"+escapeLikePattern(filterSearch)+"%")
		where += fmt.Sprintf(` AND (sample_observed_root_path ILIKE $%[1]d ESCAPE '\' OR base_title ILIKE $%[1]d ESCAPE '\' OR sample_file_path ILIKE $%[1]d ESCAPE '\')`, len(args))
	}

	var total int
	if err := r.pool.QueryRow(ctx, `SELECT COUNT(*) FROM scanned_media_groups `+where, args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("counting scanned media groups: %w", err)
	}

	listQuery := `
		SELECT ` + scannedGroupColumns + `
		FROM scanned_media_groups
		` + where
	listArgs := append([]any(nil), args...)
	argPos := len(listArgs) + 1
	listQuery += fmt.Sprintf(` ORDER BY last_seen_at DESC, sample_observed_root_path ASC, content_group_key ASC LIMIT $%d OFFSET $%d`, argPos, argPos+1)
	listArgs = append(listArgs, limit, offset)

	rows, err := r.pool.Query(ctx, listQuery, listArgs...)
	if err != nil {
		return nil, 0, fmt.Errorf("listing scanned media groups: %w", err)
	}
	defer rows.Close()

	groups := make([]models.ScannedMediaGroup, 0)
	for rows.Next() {
		group, err := scanScannedGroup(rows)
		if err != nil {
			return nil, 0, err
		}
		groups = append(groups, *group)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("iterating scanned media groups: %w", err)
	}
	return groups, total, nil
}

// escapeLikePattern escapes %, _ and \ so a user-supplied substring is safe
// inside a LIKE/ILIKE pattern with ESCAPE '\'.
func escapeLikePattern(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `%`, `\%`)
	s = strings.ReplaceAll(s, `_`, `\_`)
	return s
}

func (r *ScannedGroupRepository) UpsertMany(ctx context.Context, rows []models.ScannedMediaGroup) error {
	if len(rows) == 0 {
		return nil
	}
	return r.reconcile(ctx, rows, 0, "")
}

func (r *ScannedGroupRepository) ReplaceForFolder(ctx context.Context, folderID int, rows []models.ScannedMediaGroup) error {
	return r.reconcile(ctx, rows, folderID, "")
}

func (r *ScannedGroupRepository) ReplaceInScope(ctx context.Context, folderID int, scopePath string, rows []models.ScannedMediaGroup) error {
	return r.reconcile(ctx, rows, folderID, scopePath)
}

func (r *ScannedGroupRepository) reconcile(ctx context.Context, rows []models.ScannedMediaGroup, folderID int, scopePath string) error {
	mediaFolderID := make([]int, 0, len(rows))
	groupKeyVersion := make([]int, 0, len(rows))
	contentGroupKey := make([]string, 0, len(rows))
	state := make([]string, 0, len(rows))
	inferredType := make([]string, 0, len(rows))
	typeConfidence := make([]string, 0, len(rows))
	baseTitle := make([]string, 0, len(rows))
	baseYear := make([]int, 0, len(rows))
	tmdbID := make([]string, 0, len(rows))
	imdbID := make([]string, 0, len(rows))
	tvdbID := make([]string, 0, len(rows))
	observedFileCount := make([]int, 0, len(rows))
	sampleFilePath := make([]string, 0, len(rows))
	sampleObservedRootPath := make([]string, 0, len(rows))
	evidenceJSON := make([][]byte, 0, len(rows))
	overrideSource := make([]string, 0, len(rows))
	for _, row := range rows {
		mediaFolderID = append(mediaFolderID, row.MediaFolderID)
		groupKeyVersion = append(groupKeyVersion, row.GroupKeyVersion)
		contentGroupKey = append(contentGroupKey, row.ContentGroupKey)
		state = append(state, row.State)
		inferredType = append(inferredType, row.InferredType)
		typeConfidence = append(typeConfidence, row.TypeConfidence)
		baseTitle = append(baseTitle, row.BaseTitle)
		baseYear = append(baseYear, row.BaseYear)
		tmdbID = append(tmdbID, row.TmdbID)
		imdbID = append(imdbID, row.ImdbID)
		tvdbID = append(tvdbID, row.TvdbID)
		observedFileCount = append(observedFileCount, row.ObservedFileCount)
		sampleFilePath = append(sampleFilePath, row.SampleFilePath)
		sampleObservedRootPath = append(sampleObservedRootPath, row.SampleObservedRootPath)
		evidenceJSON = append(evidenceJSON, row.EvidenceJSON)
		overrideSource = append(overrideSource, row.OverrideSource)
	}
	_, err := r.pool.Exec(ctx, reconcileScannedGroupsSQL, mediaFolderID, groupKeyVersion, contentGroupKey, state, inferredType, typeConfidence, baseTitle,
		baseYear, tmdbID, imdbID, tvdbID, observedFileCount, sampleFilePath, sampleObservedRootPath,
		evidenceJSON, overrideSource, folderID, scopePath)
	if err != nil {
		return fmt.Errorf("reconciling scanned media groups: %w", err)
	}
	return nil
}

// Reconcile against one database snapshot so obsolete keys can be pruned
// without locking unchanged entries or re-inserting their sightings.
const reconcileScannedGroupsSQL = `
		WITH incoming AS (
			SELECT *
			FROM unnest($1::integer[], $2::integer[], $3::text[], $4::text[],
			$5::text[], $6::text[], $7::text[], $8::integer[],
			$9::text[], $10::text[], $11::text[], $12::integer[],
			$13::text[], $14::text[], $15::jsonb[], $16::text[])
			  AS rows(media_folder_id, group_key_version, content_group_key, state,
			inferred_type, type_confidence, base_title, base_year,
			tmdb_id, imdb_id, tvdb_id, observed_file_count,
			sample_file_path, sample_observed_root_path, evidence_json, override_source)
		), removed AS (
			DELETE FROM scanned_media_groups stale
			WHERE stale.media_folder_id = $17
			  AND ($18 = '' OR (stale.sample_observed_root_path = $18 OR strpos(stale.sample_observed_root_path, $18 || '/') = 1))
			  AND NOT EXISTS (
				SELECT 1 FROM incoming
				WHERE incoming.media_folder_id = stale.media_folder_id
				  AND incoming.group_key_version = stale.group_key_version
				  AND incoming.content_group_key = stale.content_group_key
			  )
		)
		INSERT INTO scanned_media_groups AS stored (
			media_folder_id, group_key_version, content_group_key, state,
			inferred_type, type_confidence, base_title, base_year,
			tmdb_id, imdb_id, tvdb_id, observed_file_count,
			sample_file_path, sample_observed_root_path, evidence_json, override_source
		)
		SELECT media_folder_id, group_key_version, content_group_key, state,
			inferred_type, type_confidence, base_title, base_year,
			tmdb_id, imdb_id, tvdb_id, observed_file_count,
			sample_file_path, sample_observed_root_path, COALESCE(evidence_json, '{}'::jsonb), override_source
		FROM incoming
		WHERE NOT EXISTS (
			SELECT 1 FROM scanned_media_groups prior
			WHERE prior.media_folder_id = incoming.media_folder_id
			  AND prior.group_key_version = incoming.group_key_version
			  AND prior.content_group_key = incoming.content_group_key
			  AND (prior.state, prior.inferred_type, prior.type_confidence,
				   prior.base_title, prior.base_year, prior.tmdb_id,
				   prior.imdb_id, prior.tvdb_id, prior.observed_file_count,
				   prior.sample_file_path, prior.sample_observed_root_path, prior.evidence_json,
				   prior.override_source)
			       IS NOT DISTINCT FROM (incoming.state, incoming.inferred_type, incoming.type_confidence,
				   incoming.base_title, incoming.base_year, incoming.tmdb_id,
				   incoming.imdb_id, incoming.tvdb_id, incoming.observed_file_count,
				   incoming.sample_file_path, incoming.sample_observed_root_path, COALESCE(incoming.evidence_json, '{}'::jsonb),
				   incoming.override_source)
		)
		ORDER BY media_folder_id, group_key_version, content_group_key
		ON CONFLICT (media_folder_id, group_key_version, content_group_key) DO UPDATE SET
			state = EXCLUDED.state,
			inferred_type = EXCLUDED.inferred_type,
			type_confidence = EXCLUDED.type_confidence,
			base_title = EXCLUDED.base_title,
			base_year = EXCLUDED.base_year,
			tmdb_id = EXCLUDED.tmdb_id,
			imdb_id = EXCLUDED.imdb_id,
			tvdb_id = EXCLUDED.tvdb_id,
			observed_file_count = EXCLUDED.observed_file_count,
			sample_file_path = EXCLUDED.sample_file_path,
			sample_observed_root_path = EXCLUDED.sample_observed_root_path,
			evidence_json = EXCLUDED.evidence_json,
			override_source = EXCLUDED.override_source,
			last_seen_at = NOW()
		WHERE (stored.state, stored.inferred_type, stored.type_confidence,
			stored.base_title, stored.base_year, stored.tmdb_id,
			stored.imdb_id, stored.tvdb_id, stored.observed_file_count,
			stored.sample_file_path, stored.sample_observed_root_path, stored.evidence_json,
			stored.override_source)
		   IS DISTINCT FROM (EXCLUDED.state, EXCLUDED.inferred_type, EXCLUDED.type_confidence,
			EXCLUDED.base_title, EXCLUDED.base_year, EXCLUDED.tmdb_id,
			EXCLUDED.imdb_id, EXCLUDED.tvdb_id, EXCLUDED.observed_file_count,
			EXCLUDED.sample_file_path, EXCLUDED.sample_observed_root_path, EXCLUDED.evidence_json,
			EXCLUDED.override_source)
	`
