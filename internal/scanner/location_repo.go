package scanner

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/models"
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

// Reconcile makes the stored observed locations of folderID match rows. A row
// equal to the stored one is not touched: no new version, no row lock, no
// timestamp change. A new or changed row is written with last_seen_at set to
// the write time; first_seen_at keeps the first sighting. When pruneScope is
// not empty, stored locations at or under it that rows does not hold are
// deleted; an empty pruneScope deletes nothing. The lock, the upsert and the
// delete commit together or not at all.
func (r *ObservedLocationRepository) Reconcile(ctx context.Context, folderID int, rows []models.ObservedMediaLocation, pruneScope string) error {
	return observedLocationSnapshot.reconcile(ctx, r.pool, folderID, rows, pruneScope)
}

type GroupLocationRepository struct {
	pool *pgxpool.Pool
}

func NewGroupLocationRepository(pool *pgxpool.Pool) *GroupLocationRepository {
	return &GroupLocationRepository{pool: pool}
}

// Reconcile makes the stored group locations of folderID match rows, with the
// same rules as ObservedLocationRepository.Reconcile. A group location is kept
// or deleted by its group version, group key and path together.
func (r *GroupLocationRepository) Reconcile(ctx context.Context, folderID int, rows []models.MediaGroupLocation, pruneScope string) error {
	return groupLocationSnapshot.reconcile(ctx, r.pool, folderID, rows, pruneScope)
}

// DeleteOutsideRoots deletes the stored locations of folderID outside every one
// of roots, with the rules of ScannedGroupRepository.DeleteOutsideRoots; a media
// file inside roots with the location's observed root path backs it.
func (r *ObservedLocationRepository) DeleteOutsideRoots(ctx context.Context, folderID int, roots, loadedPaths []string) error {
	return observedLocationSnapshot.deleteOutsideRoots(ctx, r.pool, folderID, roots, loadedPaths)
}

// DeleteOutsideRoots deletes the stored group locations of folderID outside
// every one of roots, with the rules of ScannedGroupRepository.DeleteOutsideRoots;
// a media file inside roots with the row's group key and observed root path
// backs it.
func (r *GroupLocationRepository) DeleteOutsideRoots(ctx context.Context, folderID int, roots, loadedPaths []string) error {
	return groupLocationSnapshot.deleteOutsideRoots(ctx, r.pool, folderID, roots, loadedPaths)
}
