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
// one with the latest last_seen_at. It returns nil when the item has no grouped file there.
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

// Reconcile makes the stored groups of folderID match rows. A row equal to the
// stored one is not touched: no new version, no row lock, no timestamp change.
// A new or changed row is written with last_seen_at set to the write time;
// first_seen_at keeps the first sighting. When pruneScope is not empty, stored
// groups whose sample root lies at or under it and that rows does not hold are
// deleted; an empty pruneScope deletes nothing. The lock, the upsert and the
// delete commit together or not at all.
func (r *ScannedGroupRepository) Reconcile(ctx context.Context, folderID int, rows []models.ScannedMediaGroup, pruneScope string) error {
	return scannedGroupSnapshot.reconcile(ctx, r.pool, folderID, rows, pruneScope)
}

// DeleteOutsideRoots deletes the stored groups of folderID whose sample root
// lies outside every one of roots, the folder's compacted configured roots, and
// that no media file of the folder inside roots backs by group key. Offline and
// protected roots are configured, so their rows stay. loadedPaths
// are the library paths the scan loaded; when the committed paths differ, a path
// edit ran during the scan and nothing is deleted. It returns an error for an
// empty roots list before it sends a statement.
func (r *ScannedGroupRepository) DeleteOutsideRoots(ctx context.Context, folderID int, roots, loadedPaths []string) error {
	return scannedGroupSnapshot.deleteOutsideRoots(ctx, r.pool, folderID, roots, loadedPaths)
}
