package scanner

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/pathscope"
)

type ObservedLocationRepository struct {
	pool *pgxpool.Pool
}

func NewObservedLocationRepository(pool *pgxpool.Pool) *ObservedLocationRepository {
	return &ObservedLocationRepository{pool: pool}
}

func (r *ObservedLocationRepository) Get(
	ctx context.Context,
	folderID int,
	observedRootPath string,
) (*models.ObservedMediaLocation, error) {
	row := r.pool.QueryRow(ctx, `
		SELECT media_folder_id, observed_root_path, location_type, sample_file_path,
		       observed_file_count, content_group_count, primary_group_key_version, primary_content_group_key,
		       state, evidence_json, first_seen_at, last_seen_at
		FROM observed_media_locations
		WHERE media_folder_id = $1 AND observed_root_path = $2
	`, folderID, observedRootPath)
	var location models.ObservedMediaLocation
	if err := row.Scan(
		&location.MediaFolderID,
		&location.ObservedRootPath,
		&location.LocationType,
		&location.SampleFilePath,
		&location.ObservedFileCount,
		&location.ContentGroupCount,
		&location.PrimaryGroupKeyVersion,
		&location.PrimaryContentGroupKey,
		&location.State,
		&location.EvidenceJSON,
		&location.FirstSeenAt,
		&location.LastSeenAt,
	); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("scanning observed media location: %w", err)
	}
	return &location, nil
}

func (r *ObservedLocationRepository) UpsertMany(ctx context.Context, rows []models.ObservedMediaLocation) error {
	if len(rows) == 0 {
		return nil
	}
	return r.reconcile(ctx, rows, 0, "")
}

func (r *ObservedLocationRepository) ReplaceForFolder(ctx context.Context, folderID int, rows []models.ObservedMediaLocation) error {
	return r.reconcile(ctx, rows, folderID, "")
}

func (r *ObservedLocationRepository) ReplaceInScope(ctx context.Context, folderID int, scopePath string, rows []models.ObservedMediaLocation) error {
	return r.reconcile(ctx, rows, folderID, filepath.Clean(scopePath))
}

func (r *ObservedLocationRepository) reconcile(ctx context.Context, rows []models.ObservedMediaLocation, folderID int, scopePath string) error {
	mediaFolderID := make([]int, 0, len(rows))
	observedRootPath := make([]string, 0, len(rows))
	locationType := make([]string, 0, len(rows))
	sampleFilePath := make([]string, 0, len(rows))
	observedFileCount := make([]int, 0, len(rows))
	contentGroupCount := make([]int, 0, len(rows))
	primaryGroupKeyVersion := make([]int, 0, len(rows))
	primaryContentGroupKey := make([]string, 0, len(rows))
	state := make([]string, 0, len(rows))
	evidenceJSON := make([][]byte, 0, len(rows))
	for _, row := range rows {
		mediaFolderID = append(mediaFolderID, row.MediaFolderID)
		observedRootPath = append(observedRootPath, row.ObservedRootPath)
		locationType = append(locationType, row.LocationType)
		sampleFilePath = append(sampleFilePath, row.SampleFilePath)
		observedFileCount = append(observedFileCount, row.ObservedFileCount)
		contentGroupCount = append(contentGroupCount, row.ContentGroupCount)
		primaryGroupKeyVersion = append(primaryGroupKeyVersion, row.PrimaryGroupKeyVersion)
		primaryContentGroupKey = append(primaryContentGroupKey, row.PrimaryContentGroupKey)
		state = append(state, row.State)
		evidenceJSON = append(evidenceJSON, row.EvidenceJSON)
	}
	_, err := r.pool.Exec(ctx, `
		WITH incoming AS (
			SELECT *
			FROM unnest($1::integer[], $2::text[], $3::text[], $4::text[],
			$5::integer[], $6::integer[], $7::integer[], $8::text[],
			$9::text[], $10::jsonb[])
			  AS rows(media_folder_id, observed_root_path, location_type, sample_file_path,
			observed_file_count, content_group_count, primary_group_key_version, primary_content_group_key,
			state, evidence_json)
		), removed AS (
			DELETE FROM observed_media_locations stale
			WHERE stale.media_folder_id = $11
			  AND ($12 = '' OR (stale.observed_root_path = $12 OR stale.observed_root_path LIKE $13 ESCAPE '\'))
			  AND NOT EXISTS (
				SELECT 1 FROM incoming
				WHERE incoming.media_folder_id = stale.media_folder_id
				  AND incoming.observed_root_path = stale.observed_root_path
			  )
		)
		INSERT INTO observed_media_locations AS stored (
			media_folder_id, observed_root_path, location_type, sample_file_path,
			observed_file_count, content_group_count, primary_group_key_version, primary_content_group_key,
			state, evidence_json
		)
		SELECT media_folder_id, observed_root_path, location_type, sample_file_path,
			observed_file_count, content_group_count, primary_group_key_version, primary_content_group_key,
			state, COALESCE(evidence_json, '{}'::jsonb)
		FROM incoming
		WHERE NOT EXISTS (
			SELECT 1 FROM observed_media_locations prior
			WHERE prior.media_folder_id = incoming.media_folder_id
			  AND prior.observed_root_path = incoming.observed_root_path
			  AND (prior.location_type, prior.sample_file_path, prior.observed_file_count,
				   prior.content_group_count, prior.primary_group_key_version, prior.primary_content_group_key,
				   prior.state, prior.evidence_json)
			       IS NOT DISTINCT FROM (incoming.location_type, incoming.sample_file_path, incoming.observed_file_count,
				   incoming.content_group_count, incoming.primary_group_key_version, incoming.primary_content_group_key,
				   incoming.state, COALESCE(incoming.evidence_json, '{}'::jsonb))
		)
		ORDER BY media_folder_id, observed_root_path
		ON CONFLICT (media_folder_id, observed_root_path) DO UPDATE SET
			location_type = EXCLUDED.location_type,
			sample_file_path = EXCLUDED.sample_file_path,
			observed_file_count = EXCLUDED.observed_file_count,
			content_group_count = EXCLUDED.content_group_count,
			primary_group_key_version = EXCLUDED.primary_group_key_version,
			primary_content_group_key = EXCLUDED.primary_content_group_key,
			state = EXCLUDED.state,
			evidence_json = EXCLUDED.evidence_json,
			last_seen_at = NOW()
		WHERE (stored.location_type, stored.sample_file_path, stored.observed_file_count,
			stored.content_group_count, stored.primary_group_key_version, stored.primary_content_group_key,
			stored.state, stored.evidence_json)
		   IS DISTINCT FROM (EXCLUDED.location_type, EXCLUDED.sample_file_path, EXCLUDED.observed_file_count,
			EXCLUDED.content_group_count, EXCLUDED.primary_group_key_version, EXCLUDED.primary_content_group_key,
			EXCLUDED.state, EXCLUDED.evidence_json)
	`, mediaFolderID, observedRootPath, locationType, sampleFilePath, observedFileCount, contentGroupCount, primaryGroupKeyVersion,
		primaryContentGroupKey, state, evidenceJSON, folderID, scopePath, pathscope.PrefixLike(scopePath))
	if err != nil {
		return fmt.Errorf("reconciling observed media locations: %w", err)
	}
	return nil
}

type GroupLocationRepository struct {
	pool *pgxpool.Pool
}

func NewGroupLocationRepository(pool *pgxpool.Pool) *GroupLocationRepository {
	return &GroupLocationRepository{pool: pool}
}

func (r *GroupLocationRepository) UpsertMany(ctx context.Context, rows []models.MediaGroupLocation) error {
	if len(rows) == 0 {
		return nil
	}
	return r.reconcile(ctx, rows, 0, "")
}

func (r *GroupLocationRepository) ReplaceForFolder(ctx context.Context, folderID int, rows []models.MediaGroupLocation) error {
	return r.reconcile(ctx, rows, folderID, "")
}

func (r *GroupLocationRepository) ReplaceInScope(ctx context.Context, folderID int, scopePath string, rows []models.MediaGroupLocation) error {
	return r.reconcile(ctx, rows, folderID, filepath.Clean(scopePath))
}

func (r *GroupLocationRepository) reconcile(ctx context.Context, rows []models.MediaGroupLocation, folderID int, scopePath string) error {
	mediaFolderID := make([]int, 0, len(rows))
	groupKeyVersion := make([]int, 0, len(rows))
	contentGroupKey := make([]string, 0, len(rows))
	observedRootPath := make([]string, 0, len(rows))
	isPrimary := make([]bool, 0, len(rows))
	for _, row := range rows {
		mediaFolderID = append(mediaFolderID, row.MediaFolderID)
		groupKeyVersion = append(groupKeyVersion, row.GroupKeyVersion)
		contentGroupKey = append(contentGroupKey, row.ContentGroupKey)
		observedRootPath = append(observedRootPath, row.ObservedRootPath)
		isPrimary = append(isPrimary, row.IsPrimary)
	}
	_, err := r.pool.Exec(ctx, `
		WITH incoming AS (
			SELECT *
			FROM unnest($1::integer[], $2::integer[], $3::text[], $4::text[],
			$5::boolean[])
			  AS rows(media_folder_id, group_key_version, content_group_key, observed_root_path,
			is_primary)
		), removed AS (
			DELETE FROM media_group_locations stale
			WHERE stale.media_folder_id = $6
			  AND ($7 = '' OR (stale.observed_root_path = $7 OR stale.observed_root_path LIKE $8 ESCAPE '\'))
			  AND NOT EXISTS (
				SELECT 1 FROM incoming
				WHERE incoming.media_folder_id = stale.media_folder_id
				  AND incoming.group_key_version = stale.group_key_version
				  AND incoming.content_group_key = stale.content_group_key
				  AND incoming.observed_root_path = stale.observed_root_path
			  )
		)
		INSERT INTO media_group_locations AS stored (
			media_folder_id, group_key_version, content_group_key, observed_root_path,
			is_primary
		)
		SELECT media_folder_id, group_key_version, content_group_key, observed_root_path,
			is_primary
		FROM incoming
		WHERE NOT EXISTS (
			SELECT 1 FROM media_group_locations prior
			WHERE prior.media_folder_id = incoming.media_folder_id
			  AND prior.group_key_version = incoming.group_key_version
			  AND prior.content_group_key = incoming.content_group_key
			  AND prior.observed_root_path = incoming.observed_root_path
			  AND (prior.is_primary)
			       IS NOT DISTINCT FROM (incoming.is_primary)
		)
		ORDER BY media_folder_id, group_key_version, content_group_key, observed_root_path
		ON CONFLICT (media_folder_id, group_key_version, content_group_key, observed_root_path) DO UPDATE SET
			is_primary = EXCLUDED.is_primary,
			last_seen_at = NOW()
		WHERE (stored.is_primary)
		   IS DISTINCT FROM (EXCLUDED.is_primary)
	`, mediaFolderID, groupKeyVersion, contentGroupKey, observedRootPath, isPrimary, folderID, scopePath, pathscope.PrefixLike(scopePath))
	if err != nil {
		return fmt.Errorf("reconciling media group locations: %w", err)
	}
	return nil
}
