package scanner

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"time"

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

// SplitByYearOnlySQL is true when the observed_media_locations row l holds one
// show in two groups, because its folder has no year and only some of its files
// name one (Lupin/S01/lupin.s01e01, Lupin/S03/Lupin.2021.S03E01). A group key
// ends in the year, 0000 without one. It reads the files' keys, and is false
// while a scan has not yet written both, when an identity correction placed a
// file, and when the files already belong to different items: an admin may have
// split them on purpose.
const SplitByYearOnlySQL = `CASE WHEN l.content_group_count = 2 THEN (
	SELECT COUNT(DISTINCT f.content_group_key) = 2
	   AND COUNT(DISTINCT left(f.content_group_key, -5)) = 1
	   AND COUNT(DISTINCT f.content_group_key) FILTER (WHERE f.content_group_key LIKE '%|0000') = 1
	   AND bool_and(f.content_group_key ~ '^v[0-9]+[|]series[|].+[|][0-9]{4}$')
	   AND COUNT(DISTINCT NULLIF(f.content_id, '')) <= 1
	   AND NOT bool_or(f.identity_json ? 'identity_override')
	FROM media_files f
	WHERE f.media_folder_id = l.media_folder_id AND f.observed_root_path = l.observed_root_path AND f.missing_since IS NULL
	) ELSE false END`

func (r *ObservedLocationRepository) Get(
	ctx context.Context,
	folderID int,
	observedRootPath string,
) (*models.ObservedMediaLocation, error) {
	row := r.pool.QueryRow(ctx, `
		SELECT media_folder_id, observed_root_path, location_type, sample_file_path,
		       observed_file_count, content_group_count, primary_group_key_version, primary_content_group_key,
		       state, evidence_json, first_seen_at, last_seen_at, `+SplitByYearOnlySQL+`
		FROM observed_media_locations l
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
		&location.SplitByYearOnly,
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

// dropAbandonedLocationsSQL deletes the locations at the roots $2 that were
// written more than $3 microseconds ago and that no present file is behind.
// now() is when the transaction began, before it waited for the folder lock.
const dropAbandonedLocationsSQL = `DELETE FROM observed_media_locations l
	WHERE l.media_folder_id = $1 AND l.observed_root_path = ANY($2::text[]) AND l.last_seen_at < now() - $3 * interval '1 microsecond'
	  AND NOT EXISTS (SELECT 1 FROM media_files f
		WHERE f.media_folder_id = $1 AND f.observed_root_path = l.observed_root_path AND f.missing_since IS NULL)`

// saveBeforeFilesSQL is the reconcile's upsert limited to locations of several
// titles and to folders without a location.
var saveBeforeFilesSQL = renderSnapshotInsert(observedLocationSnapshot.name, observedLocationSnapshot.keySpecs(), observedLocationSnapshot.valueSpecs(), false) +
	`JOIN (VALUES (1)) AS early ON i.content_group_count > 1 OR NOT EXISTS (
	SELECT 1 FROM observed_media_locations s WHERE s.media_folder_id = $1 AND s.observed_root_path = i.observed_root_path)
` + renderSnapshotUpsert(observedLocationSnapshot.name, observedLocationSnapshot.keySpecs(), observedLocationSnapshot.valueSpecs())

// SaveBeforeFiles stores the locations a walk found, before the scan stores the
// files. Matches use them from then on, so it never tells one that a title is
// alone in a folder that can hold a file the walk did not count:
//
//   - A location of several titles is always stored.
//   - A location of one title is stored only for a folder that has none. The
//     stored one can count a file that another scan added since the walk, or
//     that this walk could not read.
//   - It is not stored for a folder with one of the unread paths, which can be
//     another title's file.
//
// A scan that failed or was canceled can leave a location without storing its
// files. One written before this walk began that no present file is behind is
// dropped first. The reconcile after the scan settles the rest.
func (r *ObservedLocationRepository) SaveBeforeFiles(ctx context.Context, folderID int, rows []models.ObservedMediaLocation, unread []string, walkBegan time.Time) error {
	incomplete := make(map[string]bool)
	for _, path := range unread {
		for ; !incomplete[path]; path = filepath.Dir(path) {
			incomplete[path] = true
		}
	}
	if len(rows) == 0 {
		return nil
	}
	// Take the connection first: a wait for one after the time since the walk
	// was read would make the walk look newer than it is.
	conn, err := r.pool.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("saving locations of folder %d before its files: %w", folderID, err)
	}
	defer conn.Release()
	for part := range slices.Chunk(rows, snapshotBatchRows) {
		roots := make([]string, len(part))
		for i := range part {
			roots[i] = part[i].ObservedRootPath
		}
		part = slices.DeleteFunc(slices.Clone(part), func(l models.ObservedMediaLocation) bool {
			return l.ContentGroupCount <= 1 && incomplete[l.ObservedRootPath]
		})
		batch := &pgx.Batch{}
		batch.Queue(snapshotFolderLockSQL(observedLocationSnapshot.name), snapshotFolderLockArg(folderID))
		batch.Queue(dropAbandonedLocationsSQL, folderID, roots, time.Since(walkBegan).Microseconds())
		batch.Queue(saveBeforeFilesSQL, observedLocationSnapshot.upsertArgs(folderID, part, nil)...)
		if err := sendSnapshotBatch(ctx, conn, batch); err != nil {
			return fmt.Errorf("saving locations of folder %d before its files: %w", folderID, err)
		}
	}
	return nil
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
