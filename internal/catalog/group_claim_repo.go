package catalog

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/models"
)

// groupClaimedByOtherKindSQL holds, while a claim (EXCLUDED) meets a stored one,
// when only the new owner is a title of the group's kind, which its key or an
// admin's override says. The stored one, such as a show that claimed the group of
// a film in its folder, gives way. Otherwise the first owner keeps the claim.
const groupClaimedByOtherKindSQL = `(media_item_groups.content_id <> EXCLUDED.content_id AND (SELECT stored.type <> new.type AND new.type = COALESCE((
				SELECT NULLIF(o.forced_type, '') FROM media_group_overrides o
				WHERE o.media_folder_id = EXCLUDED.media_folder_id AND o.group_key_version = EXCLUDED.group_key_version
				  AND o.content_group_key = EXCLUDED.content_group_key
			), split_part(EXCLUDED.content_group_key, '|', 2))
			FROM media_items stored, media_items new
			WHERE stored.content_id = media_item_groups.content_id AND new.content_id = EXCLUDED.content_id))`

type GroupClaimRepository struct {
	pool *pgxpool.Pool
}

func NewGroupClaimRepository(pool *pgxpool.Pool) *GroupClaimRepository {
	return &GroupClaimRepository{pool: pool}
}

const groupClaimColumns = `media_folder_id, group_key_version, content_group_key, content_id, first_seen_at, last_seen_at`

func scanGroupClaim(row pgx.Row) (*models.MediaItemGroup, error) {
	var group models.MediaItemGroup
	if err := row.Scan(
		&group.MediaFolderID,
		&group.GroupKeyVersion,
		&group.ContentGroupKey,
		&group.ContentID,
		&group.FirstSeenAt,
		&group.LastSeenAt,
	); err != nil {
		return nil, fmt.Errorf("scanning media item group: %w", err)
	}
	return &group, nil
}

func (r *GroupClaimRepository) Get(ctx context.Context, folderID int, groupKeyVersion int, contentGroupKey string) (*models.MediaItemGroup, error) {
	row := r.pool.QueryRow(ctx, `
		SELECT `+groupClaimColumns+`
		FROM media_item_groups
		WHERE media_folder_id = $1 AND group_key_version = $2 AND content_group_key = $3
	`, folderID, groupKeyVersion, contentGroupKey)
	group, err := scanGroupClaim(row)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	return group, nil
}

func (r *GroupClaimRepository) ClaimGroup(
	ctx context.Context,
	folderID int,
	groupKeyVersion int,
	contentGroupKey string,
	contentID string,
) error {
	_, err := r.pool.Exec(ctx, `
		INSERT INTO media_item_groups (media_folder_id, group_key_version, content_group_key, content_id)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (media_folder_id, group_key_version, content_group_key)
		DO UPDATE SET last_seen_at = NOW(),
			content_id = CASE WHEN `+groupClaimedByOtherKindSQL+` THEN EXCLUDED.content_id ELSE media_item_groups.content_id END
	`, folderID, groupKeyVersion, contentGroupKey, contentID)
	if err != nil {
		return fmt.Errorf("claiming content group: %w", err)
	}
	return nil
}

func (r *GroupClaimRepository) TouchByContentID(ctx context.Context, contentID string, seenAt time.Time) error {
	_, err := r.pool.Exec(ctx, `
		UPDATE media_item_groups
		SET last_seen_at = $2
		WHERE content_id = $1
	`, contentID, seenAt)
	if err != nil {
		return fmt.Errorf("touching group claims by content_id: %w", err)
	}
	return nil
}

func (r *GroupClaimRepository) ClaimAndRelinkFiles(
	ctx context.Context,
	folderID int,
	groupKeyVersion int,
	contentGroupKey string,
	contentID string,
	current *models.MediaFile,
) error {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin group claim transaction: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	// Lock files before the claim, in the same order as Match Item. Include
	// the file being matched even when it already has a provisional link.
	// A moved file or a different assignment invalidates the whole lookup.
	var linked bool
	err = tx.QueryRow(ctx, `
		WITH selected AS (
			SELECT id FROM media_files
			WHERE media_folder_id=$2 AND group_key_version=$3 AND content_group_key=$4
			  AND missing_since IS NULL AND extra_id IS NULL
			  AND ((id=$5 AND file_path=$6 AND COALESCE(content_id,'') IN ($7,$1))
			       OR (id<>$5 AND COALESCE(content_id,'')=''))
			ORDER BY id FOR UPDATE
		), updated AS (
			UPDATE media_files SET content_id=$1, updated_at=NOW()
			WHERE id IN (SELECT id FROM selected)
			RETURNING id
		)
		SELECT EXISTS (SELECT FROM updated WHERE id=$5)
	`, contentID, folderID, groupKeyVersion, contentGroupKey, current.ID, current.FilePath, current.ContentID).Scan(&linked)
	if err != nil {
		return fmt.Errorf("relinking files for content group: %w", err)
	}
	if !linked {
		return errors.New("current file changed during group match")
	}

	// A library correction can transfer the group after the matcher read
	// its owner. Stop before restoring stale membership or linking files.
	claim, err := tx.Exec(ctx, `
		INSERT INTO media_item_groups (media_folder_id, group_key_version, content_group_key, content_id)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (media_folder_id, group_key_version, content_group_key)
		DO UPDATE SET content_id = EXCLUDED.content_id, last_seen_at = NOW()
		WHERE media_item_groups.content_id = EXCLUDED.content_id OR `+groupClaimedByOtherKindSQL+`
	`, folderID, groupKeyVersion, contentGroupKey, contentID)
	if err != nil {
		return fmt.Errorf("claiming content group: %w", err)
	}
	if claim.RowsAffected() == 0 {
		return errors.New("content group owner changed during match")
	}

	if _, err := tx.Exec(ctx, `
		INSERT INTO media_item_libraries (content_id, media_folder_id, first_seen_at)
		VALUES ($1, $2, NOW())
		ON CONFLICT (content_id, media_folder_id) DO NOTHING
	`, contentID, folderID); err != nil {
		return fmt.Errorf("upserting library membership: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit group claim transaction: %w", err)
	}
	return nil
}

// DeleteByFolderAndContentID drops the claims one item holds in a folder.
func (r *GroupClaimRepository) DeleteByFolderAndContentID(ctx context.Context, folderID int, contentID string) error {
	if _, err := r.pool.Exec(ctx, `DELETE FROM media_item_groups WHERE media_folder_id = $1 AND content_id = $2`, folderID, contentID); err != nil {
		return fmt.Errorf("deleting an item's group claims: %w", err)
	}
	return nil
}

func (r *GroupClaimRepository) DeleteByFolderAndObservedPathPrefix(ctx context.Context, folderID int, pathPrefix string) error {
	return deleteObservedGroupClaims(ctx, r.pool, folderID, pathPrefix, "")
}

// ClearSeriesClaimsTx drops only this series' claims while the caller holds
// the files being unlinked for Complete Refresh.
func ClearSeriesClaimsTx(ctx context.Context, tx pgx.Tx, folderID int, pathPrefix, root, seriesID string) error {
	if root != "" {
		if _, err := tx.Exec(ctx, `DELETE FROM media_item_roots
			WHERE media_folder_id=$1 AND canonical_root_path=$2 AND content_id=$3`, folderID, root, seriesID); err != nil {
			return fmt.Errorf("deleting series root claim: %w", err)
		}
	}
	return deleteObservedGroupClaims(ctx, tx, folderID, pathPrefix, seriesID)
}

func deleteObservedGroupClaims(ctx context.Context, db itemExecer, folderID int, pathPrefix, owner string) error {
	pathPrefix = filepath.Clean(pathPrefix)
	_, err := db.Exec(ctx, `
		DELETE FROM media_item_groups mig
		WHERE mig.media_folder_id = $1 AND ($4='' OR mig.content_id=$4)
		  AND (
			EXISTS (
				SELECT 1
				FROM media_group_locations mgl
				WHERE mgl.media_folder_id = mig.media_folder_id
				  AND mgl.group_key_version = mig.group_key_version
				  AND mgl.content_group_key = mig.content_group_key
				  AND (mgl.observed_root_path = $2 OR mgl.observed_root_path LIKE $3)
			)
			OR EXISTS (
				SELECT 1
				FROM media_files mf
				WHERE mf.media_folder_id = mig.media_folder_id
				  AND mf.group_key_version = mig.group_key_version
				  AND mf.content_group_key = mig.content_group_key
				  AND mf.missing_since IS NULL
				  AND (mf.file_path = $2 OR mf.file_path LIKE $3)
			)
		  )
		  AND NOT EXISTS (
			SELECT 1
			FROM media_group_locations mgl
			WHERE mgl.media_folder_id = mig.media_folder_id
			  AND mgl.group_key_version = mig.group_key_version
			  AND mgl.content_group_key = mig.content_group_key
			  AND NOT (mgl.observed_root_path = $2 OR mgl.observed_root_path LIKE $3)
		  )
		  AND NOT EXISTS (
			SELECT 1
			FROM media_files mf
			WHERE mf.media_folder_id = mig.media_folder_id
			  AND mf.group_key_version = mig.group_key_version
			  AND mf.content_group_key = mig.content_group_key
			  AND mf.missing_since IS NULL
			  AND NOT (mf.file_path = $2 OR mf.file_path LIKE $3)
		  )
	`, folderID, pathPrefix, pathPrefixLike(pathPrefix), owner)
	if err != nil {
		return fmt.Errorf("deleting group claims by observed path prefix: %w", err)
	}
	return nil
}

func (r *GroupClaimRepository) ListObservedRootsByContentID(ctx context.Context, contentID string) ([]string, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT DISTINCT mgl.observed_root_path
		FROM media_item_groups mig
		JOIN media_group_locations mgl
		  ON mgl.media_folder_id = mig.media_folder_id
		 AND mgl.group_key_version = mig.group_key_version
		 AND mgl.content_group_key = mig.content_group_key
		WHERE mig.content_id = $1
		ORDER BY mgl.observed_root_path ASC
	`, contentID)
	if err != nil {
		return nil, fmt.Errorf("listing observed roots for content_id %s: %w", contentID, err)
	}
	defer rows.Close()

	paths := make([]string, 0)
	for rows.Next() {
		var path string
		if err := rows.Scan(&path); err != nil {
			return nil, fmt.Errorf("scanning observed root path: %w", err)
		}
		paths = append(paths, path)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating observed root paths: %w", err)
	}
	return paths, nil
}
