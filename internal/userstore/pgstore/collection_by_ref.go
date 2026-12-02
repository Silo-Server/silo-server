package pgstore

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/userstore"
)

var _ userstore.CollectionAdminStore = (*PostgresUserStore)(nil)

// UpsertCollectionByRef writes an administrator's collection and its items in
// one transaction. The insert's conflict arm replaces the collection with the
// same (profile, reference), keeping its id, place in the profile's order and
// creation time, and clearing any import source and sync state, so the
// collection never syncs on its own.
func (s *PostgresUserStore) UpsertCollectionByRef(ctx context.Context, input userstore.CollectionByRefInput) (userstore.CollectionByRefResult, error) {
	var none userstore.CollectionByRefResult
	if input.ProfileID == "" || input.ExternalRef == "" {
		return none, errors.New("collection by reference needs a profile and an external reference")
	}
	if input.CollectionType == "" {
		input.CollectionType = "manual"
	}
	if input.QueryDefinition == "" {
		input.QueryDefinition = "{}"
	}
	if input.SortConfig == "" {
		input.SortConfig = "{}"
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return none, fmt.Errorf("beginning collection write: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // a no-op after the commit

	// The account locks first, as profile deletion and imports take them
	// (LockAccountForImport): a profile delete captures its collections and
	// then deletes the profile, so a first write for a new reference, which
	// has no row for the delete to lock, must not commit in between.
	if err := LockAccountForImport(ctx, tx, s.userID); err != nil {
		return none, err
	}
	// Then the account row, for key share, before any profile or collection
	// row. Account deletion locks the row for update and then cascades into
	// the profiles; a write that already held the profile and then waited on
	// the account row for the insert's foreign key would deadlock with it.
	var account int
	if err := tx.QueryRow(ctx, `SELECT 1 FROM users WHERE id = $1 FOR KEY SHARE`, s.userID).Scan(&account); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return none, userstore.ErrCollectionProfileNotFound
		}
		return none, fmt.Errorf("locking collection account: %w", err)
	}

	// The current poster and name, read under the row lock: the caller
	// removes the poster once a replace that clears it commits, and retitles
	// rows that follow the name.
	var existingID, previousPoster, previousName string
	err = tx.QueryRow(ctx, `
		SELECT id, poster_url, name FROM user_personal_collections
		WHERE user_id = $1 AND profile_id = $2 AND external_ref = $3
		FOR UPDATE`, s.userID, input.ProfileID, input.ExternalRef).Scan(&existingID, &previousPoster, &previousName)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return none, fmt.Errorf("reading collection by reference: %w", err)
	}
	// A replace updates the collection row, whose trigger takes the revision
	// row; lock the members first, as replaceCollectionItems explains.
	if existingID != "" {
		if err := s.lockCollectionMembers(ctx, tx, existingID); err != nil {
			return none, err
		}
	}

	// The profile must still exist: with the account locked, a profile
	// delete either committed before this read or waits for this write and
	// then removes the collection with the profile.
	var found int
	if err := tx.QueryRow(ctx, `SELECT 1 FROM user_profiles WHERE user_id = $1 AND id = $2 FOR SHARE`, s.userID, input.ProfileID).Scan(&found); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return none, userstore.ErrCollectionProfileNotFound
		}
		return none, fmt.Errorf("reading collection profile: %w", err)
	}

	now := nowUTC()
	var result userstore.CollectionByRefResult
	err = tx.QueryRow(ctx, `
		INSERT INTO user_personal_collections (
			id, user_id, profile_id, creator_profile_id, external_ref, name, description, collection_type,
			is_shared, query_definition, sort_config, display_query_definition, poster_url, poster_thumbhash,
			source_url, source_config, sync_schedule, next_sync_at, last_sync_at, last_sync_status,
			last_sync_message, item_count, include_in_server_collections, sort_order, created_at, updated_at, native
		) VALUES ($1, $2, $3, $3, $4, $5, $6, $7, $8, $9, $10, $11, $15, $16, '', '{}', NULL, NULL, NULL, '', '', 0, $14,
			COALESCE((
				SELECT MAX(sort_order) + 1
				FROM user_personal_collections
				WHERE user_id = $2 AND creator_profile_id = $3 AND native
			), 0), $12, $12, TRUE)
		ON CONFLICT (user_id, profile_id, external_ref) WHERE external_ref IS NOT NULL DO UPDATE SET
			name = EXCLUDED.name, description = EXCLUDED.description, collection_type = EXCLUDED.collection_type,
			is_shared = EXCLUDED.is_shared, query_definition = EXCLUDED.query_definition,
			sort_config = EXCLUDED.sort_config, display_query_definition = EXCLUDED.display_query_definition,
			poster_url = CASE WHEN $13 THEN user_personal_collections.poster_url ELSE EXCLUDED.poster_url END,
			poster_thumbhash = CASE WHEN $13 THEN user_personal_collections.poster_thumbhash ELSE EXCLUDED.poster_thumbhash END,
			source_url = '', source_config = '{}', sync_schedule = NULL, next_sync_at = NULL,
			last_sync_at = NULL, last_sync_status = '', last_sync_message = '', item_count = 0,
			include_in_server_collections = EXCLUDED.include_in_server_collections, updated_at = EXCLUDED.updated_at
		RETURNING id, (xmax = 0)`,
		generateUUID(), s.userID, input.ProfileID, input.ExternalRef, input.Name, input.Description,
		input.CollectionType, input.IsShared, input.QueryDefinition, input.SortConfig,
		displayQueryDefinitionArg(input.DisplayQueryDefinition), now, input.KeepPoster, input.IncludeInServerCollections,
		input.PosterURL, input.PosterThumbhash,
	).Scan(&result.ID, &result.Created)
	if err != nil {
		return none, fmt.Errorf("writing collection by reference: %w", err)
	}
	if !result.Created && !input.KeepPoster && previousPoster != input.PosterURL {
		result.PreviousPosterURL = previousPoster
	}
	if !result.Created {
		result.PreviousName = previousName
	}
	if err := s.replaceCollectionItems(ctx, tx, result.ID, input.Items); err != nil {
		return none, err
	}
	if err := tx.Commit(ctx); err != nil {
		return none, fmt.Errorf("committing collection write: %w", err)
	}
	return result, nil
}

// CollectionIDsByExternalRef lists the account's collections named ref, of
// profileID only when it is set.
func (s *PostgresUserStore) CollectionIDsByExternalRef(ctx context.Context, profileID, ref string) ([]string, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id FROM user_personal_collections
		WHERE user_id = $1 AND external_ref = $2 AND native AND ($3 = '' OR profile_id = $3)
		ORDER BY id`, s.userID, ref, profileID)
	if err != nil {
		return nil, fmt.Errorf("listing collections by reference: %w", err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("listing collections by reference: %w", err)
	}
	return ids, nil
}

// ownedCollectionColumns are the collection columns and each one's
// reference, stored title count and creation time, the page key.
const ownedCollectionColumns = `
		SELECT ` + collectionSelectColumns + `, COALESCE(c.external_ref, ''),
			(SELECT count(*) FROM user_personal_collection_items i
			 WHERE i.user_id = c.user_id AND i.collection_id = c.id AND i.sub_item_id = '')::int,
			c.created_at`

// ownedCollectionFrom reads the account's native collections.
const ownedCollectionFrom = `
		FROM user_personal_collections c
		WHERE c.user_id = $1 AND c.native`

func scanOwnedCollection(row pgx.Row) (*userstore.OwnedCollection, error) {
	var owned userstore.OwnedCollection
	c, err := scanCollection(scanAppend{row, []any{&owned.ExternalRef, &owned.StoredItems, &owned.Created}})
	if err != nil {
		return nil, err
	}
	owned.Collection = *c
	return &owned, nil
}

// ListOwnedCollectionsPage lists the account's native personal collections
// by (created_at, id).
func (s *PostgresUserStore) ListOwnedCollectionsPage(ctx context.Context, profileID string, after *userstore.OwnedCollectionsPageKey, limit int) ([]userstore.OwnedCollection, bool, error) {
	var afterAt *time.Time
	afterID := ""
	if after != nil {
		afterAt, afterID = &after.CreatedAt, after.ID
	}
	rows, err := s.pool.Query(ctx, ownedCollectionColumns+ownedCollectionFrom+`
		  AND ($2 = '' OR c.creator_profile_id = $2)
		  AND ($3::timestamptz IS NULL OR (c.created_at, c.id) > ($3, $4))
		ORDER BY c.created_at, c.id
		LIMIT $5`, s.userID, profileID, afterAt, afterID, limit+1)
	if err != nil {
		return nil, false, fmt.Errorf("listing owned collections: %w", err)
	}
	defer rows.Close()
	out := make([]userstore.OwnedCollection, 0, limit)
	for rows.Next() {
		owned, err := scanOwnedCollection(rows)
		if err != nil {
			return nil, false, fmt.Errorf("scanning owned collection: %w", err)
		}
		out = append(out, *owned)
	}
	if err := rows.Err(); err != nil {
		return nil, false, fmt.Errorf("listing owned collections: %w", err)
	}
	more := len(out) > limit
	if more {
		out = out[:limit]
	}
	return out, more, nil
}

// GetOwnedCollection reads one native personal collection of the account
// with its titles, read in the same statement so the definition and the
// membership are one committed version.
func (s *PostgresUserStore) GetOwnedCollection(ctx context.Context, id string) (*userstore.OwnedCollection, error) {
	var itemIDs []string
	owned, err := scanOwnedCollection(scanAppend{s.pool.QueryRow(ctx, ownedCollectionColumns+`,
			ARRAY(SELECT i.media_item_id FROM user_personal_collection_items i
			      WHERE i.user_id = c.user_id AND i.collection_id = c.id AND i.sub_item_id = ''
			      ORDER BY i.position, i.media_item_id)`+ownedCollectionFrom+` AND c.id = $2`, s.userID, id), []any{&itemIDs}})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("collection %s: %w", id, userstore.ErrCollectionNotFound)
	}
	if err != nil {
		return nil, fmt.Errorf("getting owned collection: %w", err)
	}
	owned.ItemIDs = itemIDs
	return owned, nil
}

// scanAppend scans a row whose leading columns scanCollection reads and whose
// trailing columns land in extra.
type scanAppend struct {
	row   pgx.Row
	extra []any
}

func (s scanAppend) Scan(dest ...any) error {
	return s.row.Scan(append(dest, s.extra...)...)
}
