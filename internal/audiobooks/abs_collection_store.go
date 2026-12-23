package audiobooks

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/audiobooks/abs"
)

// ABSCollectionStore implements abs.CollectionStore against the canonical
// user_personal_collections + user_personal_collection_items tables
// (migration 156). Audiobookshelf collections live in
// user_personal_collections with collection_type = 'manual' and native =
// false; their member books are rows in user_personal_collection_items with
// sub_item_id = ” (the empty string distinguishes whole-item membership from
// playlist podcast-episode rows), ordered by position.
//
// abs.Collection.IsPublic maps to is_shared and LibraryID to abs_library_id.
// profile_id is a text column (NOT NULL DEFAULT ”) in the canonical schema,
// so the empty string stands in for an account without profiles.
type ABSCollectionStore struct {
	Pool *pgxpool.Pool
}

// Compile-time assertion.
var _ abs.CollectionStore = (*ABSCollectionStore)(nil)

// absCollectionTypeManual is the discriminator value for ABS manual
// collections in the canonical user_personal_collections table.
const absCollectionTypeManual = "manual"

const absCollectionColumns = `id, user_id, profile_id, COALESCE(abs_library_id, 0), name, description, is_shared, created_at, updated_at`

func scanABSCollection(row pgx.Row) (abs.Collection, error) {
	var c abs.Collection
	var uid int
	if err := row.Scan(&c.ID, &uid, &c.ProfileID, &c.LibraryID, &c.Name, &c.Description, &c.IsPublic, &c.CreatedAt, &c.UpdatedAt); err != nil {
		return abs.Collection{}, err
	}
	c.UserID = strconv.Itoa(uid)
	return c, nil
}

func (s *ABSCollectionStore) ListVisibleCollections(ctx context.Context, userID, profileID string) ([]abs.Collection, error) {
	uid, err := strconv.Atoi(userID)
	if err != nil {
		return nil, fmt.Errorf("abs_collection_store: invalid user id %q: %w", userID, err)
	}
	// idx_user_personal_collections_abs_manual serves the scan and the order.
	rows, err := s.Pool.Query(ctx, `
		SELECT `+absCollectionColumns+`
		FROM user_personal_collections
		WHERE collection_type = $3 AND NOT native
		  AND (is_shared OR (user_id = $1 AND profile_id = $2))
		ORDER BY created_at, id`,
		uid, profileID, absCollectionTypeManual,
	)
	if err != nil {
		return nil, fmt.Errorf("abs_collection_store: list: %w", err)
	}
	defer rows.Close()
	out := make([]abs.Collection, 0)
	for rows.Next() {
		c, err := scanABSCollection(rows)
		if err != nil {
			return nil, fmt.Errorf("abs_collection_store: list scan: %w", err)
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("abs_collection_store: list rows: %w", err)
	}
	return out, nil
}

func (s *ABSCollectionStore) GetCollection(ctx context.Context, id string) (abs.Collection, error) {
	c, err := scanABSCollection(s.Pool.QueryRow(ctx, `
		SELECT `+absCollectionColumns+`
		FROM user_personal_collections
		WHERE id = $1 AND collection_type = $2 AND NOT native`,
		id, absCollectionTypeManual,
	))
	if errors.Is(err, pgx.ErrNoRows) {
		return abs.Collection{}, abs.ErrNotFound
	}
	if err != nil {
		return abs.Collection{}, fmt.Errorf("abs_collection_store: get: %w", err)
	}
	return c, nil
}

func (s *ABSCollectionStore) CreateCollection(ctx context.Context, c abs.Collection) error {
	uid, err := strconv.Atoi(c.UserID)
	if err != nil {
		return fmt.Errorf("abs_collection_store: invalid user id %q: %w", c.UserID, err)
	}
	var libraryID *int64
	if c.LibraryID > 0 {
		libraryID = &c.LibraryID
	}
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("abs_collection_store: begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() // a no-op after Commit
	if _, err := tx.Exec(ctx, `
		INSERT INTO user_personal_collections
		    (id, user_id, profile_id, creator_profile_id, name, description,
		     collection_type, is_shared, query_definition, abs_library_id, created_at, updated_at)
		VALUES ($1, $2, $3, $3, $4, $5, $6, $7, '{}'::jsonb, $8, now(), now())`,
		c.ID, uid, c.ProfileID, c.Name, c.Description, absCollectionTypeManual, c.IsPublic, libraryID,
	); err != nil {
		return fmt.Errorf("abs_collection_store: create: %w", err)
	}
	if err := appendCollectionEntries(ctx, tx, c.ID, absCollectionTypeManual, c.Books, nil); err != nil {
		return fmt.Errorf("abs_collection_store: create items: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("abs_collection_store: commit: %w", err)
	}
	return nil
}

func (s *ABSCollectionStore) UpdateCollection(ctx context.Context, c abs.Collection) error {
	if _, err := s.Pool.Exec(ctx, `
		UPDATE user_personal_collections
		   SET name = $2, description = $3, updated_at = now()
		 WHERE id = $1 AND collection_type = $4 AND NOT native`,
		c.ID, c.Name, c.Description, absCollectionTypeManual,
	); err != nil {
		return fmt.Errorf("abs_collection_store: update: %w", err)
	}
	return nil
}

func (s *ABSCollectionStore) DeleteCollection(ctx context.Context, id string) error {
	return deleteABSCollectionRow(ctx, s.Pool, id, absCollectionTypeManual)
}

func (s *ABSCollectionStore) ListCollectionItems(ctx context.Context, collectionID string) ([]abs.CollectionItem, error) {
	rows, err := s.Pool.Query(ctx, `
		SELECT media_item_id, added_at
		FROM user_personal_collection_items
		WHERE collection_id = $1 AND sub_item_id = ''
		ORDER BY position ASC, added_at ASC, media_item_id ASC`,
		collectionID,
	)
	if err != nil {
		return nil, fmt.Errorf("abs_collection_store: list-items: %w", err)
	}
	defer rows.Close()
	out := make([]abs.CollectionItem, 0)
	for rows.Next() {
		var it abs.CollectionItem
		if err := rows.Scan(&it.LibraryItemID, &it.AddedAt); err != nil {
			return nil, fmt.Errorf("abs_collection_store: list-items scan: %w", err)
		}
		it.CollectionID = collectionID
		out = append(out, it)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("abs_collection_store: list-items rows: %w", err)
	}
	return out, nil
}

// AddCollectionItems appends without bumping updated_at: Audiobookshelf's
// lastUpdate does not move when books are added or removed.
func (s *ABSCollectionStore) AddCollectionItems(ctx context.Context, collectionID string, libraryItemIDs []string) error {
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("abs_collection_store: begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() // a no-op after Commit
	if err := appendCollectionEntries(ctx, tx, collectionID, absCollectionTypeManual, libraryItemIDs, nil); err != nil {
		return fmt.Errorf("abs_collection_store: add-items: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("abs_collection_store: commit: %w", err)
	}
	return nil
}

func (s *ABSCollectionStore) RemoveCollectionItems(ctx context.Context, collectionID string, libraryItemIDs []string) error {
	if len(libraryItemIDs) == 0 {
		return nil
	}
	if _, err := s.Pool.Exec(ctx, `
		DELETE FROM user_personal_collection_items
		 WHERE collection_id = $1 AND media_item_id = ANY($2) AND sub_item_id = ''`,
		collectionID, libraryItemIDs,
	); err != nil {
		return fmt.Errorf("abs_collection_store: remove-items: %w", err)
	}
	return nil
}

func (s *ABSCollectionStore) ReorderCollectionItems(ctx context.Context, collectionID string, libraryItemIDs []string) (bool, error) {
	return reorderCollectionEntries(ctx, s.Pool, collectionID, absCollectionTypeManual, libraryItemIDs, nil, true)
}

// appendCollectionEntries inserts entries (media item IDs, with the matching
// sub item IDs when subItemIDs is non-nil) after the collection's last
// position, keeping their order and skipping the ones already present. The
// row's user_id is copied from the parent, so nothing is inserted when the
// parent of that type does not exist.
func appendCollectionEntries(ctx context.Context, tx pgx.Tx, collectionID, collectionType string, mediaItemIDs, subItemIDs []string) error {
	if len(mediaItemIDs) == 0 {
		return nil
	}
	if subItemIDs == nil {
		subItemIDs = make([]string, len(mediaItemIDs))
	}
	// Lock the parent collection row so concurrent appends and reorders compute
	// MAX(position) serially instead of assigning duplicate positions.
	var exists bool
	if err := tx.QueryRow(ctx, `
		SELECT TRUE FROM user_personal_collections
		WHERE id = $1 AND collection_type = $2 AND NOT native
		FOR UPDATE`, collectionID, collectionType).Scan(&exists); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		return err
	}
	_, err := tx.Exec(ctx, `
		INSERT INTO user_personal_collection_items
		    (user_id, collection_id, media_item_id, sub_item_id, position, added_at)
		SELECT c.user_id, c.id, e.media_item_id, e.sub_item_id,
		       COALESCE((SELECT MAX(i.position) FROM user_personal_collection_items i
		                 WHERE i.user_id = c.user_id AND i.collection_id = c.id), -1) + e.ord::int,
		       now()
		FROM user_personal_collections c
		CROSS JOIN LATERAL (
		    SELECT DISTINCT ON (u.media_item_id, u.sub_item_id) u.media_item_id, u.sub_item_id, u.ord
		    FROM unnest($2::text[], $3::text[]) WITH ORDINALITY AS u(media_item_id, sub_item_id, ord)
		    ORDER BY u.media_item_id, u.sub_item_id, u.ord
		) e
		WHERE c.id = $1 AND c.collection_type = $4 AND NOT c.native
		ON CONFLICT (user_id, collection_id, media_item_id, sub_item_id) DO NOTHING`,
		collectionID, mediaItemIDs, subItemIDs, collectionType,
	)
	return err
}

// reorderCollectionEntries renumbers a collection's entries in the order
// mediaItemIDs (and subItemIDs, when non-nil) lists them. Entries the list
// leaves out sort first, keeping their current order, as Audiobookshelf's
// findIndex-based sort places them. It reports whether a position changed
// and, when bumpParent is set, then bumps the parent's updated_at.
func reorderCollectionEntries(ctx context.Context, pool *pgxpool.Pool, collectionID, collectionType string, mediaItemIDs, subItemIDs []string, bumpParent bool) (bool, error) {
	if subItemIDs == nil {
		subItemIDs = make([]string, len(mediaItemIDs))
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("reorder: begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() // a no-op after Commit
	// Lock the parent row to serialize reorders with concurrent appends.
	var exists bool
	if err := tx.QueryRow(ctx, `
		SELECT TRUE FROM user_personal_collections
		WHERE id = $1 AND collection_type = $2 AND NOT native
		FOR UPDATE`, collectionID, collectionType).Scan(&exists); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		return false, fmt.Errorf("reorder: lock parent: %w", err)
	}
	// pos is the entry's new place and cur its place now; positions are
	// renumbered from 0 either way, but only a moved entry is a change.
	rows, err := tx.Query(ctx, `
		WITH wanted AS (
		    SELECT u.media_item_id, u.sub_item_id, MIN(u.ord) AS ord
		    FROM unnest($2::text[], $3::text[]) WITH ORDINALITY AS u(media_item_id, sub_item_id, ord)
		    GROUP BY u.media_item_id, u.sub_item_id
		), ranked AS (
		    SELECT i.user_id, i.collection_id, i.media_item_id, i.sub_item_id,
		           (ROW_NUMBER() OVER (
		               ORDER BY COALESCE(w.ord, 0), i.position, i.added_at, i.media_item_id, i.sub_item_id
		           ) - 1)::int AS pos,
		           (ROW_NUMBER() OVER (
		               ORDER BY i.position, i.added_at, i.media_item_id, i.sub_item_id
		           ) - 1)::int AS cur
		    FROM user_personal_collection_items i
		    JOIN user_personal_collections c
		      ON c.user_id = i.user_id AND c.id = i.collection_id
		     AND c.collection_type = $4 AND NOT c.native
		    LEFT JOIN wanted w ON w.media_item_id = i.media_item_id AND w.sub_item_id = i.sub_item_id
		    WHERE i.collection_id = $1
		)
		UPDATE user_personal_collection_items i
		   SET position = r.pos
		  FROM ranked r
		 WHERE i.user_id = r.user_id AND i.collection_id = r.collection_id
		   AND i.media_item_id = r.media_item_id AND i.sub_item_id = r.sub_item_id
		   AND i.position <> r.pos
		RETURNING r.pos <> r.cur`,
		collectionID, mediaItemIDs, subItemIDs, collectionType,
	)
	if err != nil {
		return false, fmt.Errorf("reorder: %w", err)
	}
	moved, err := pgx.CollectRows(rows, pgx.RowTo[bool])
	if err != nil {
		return false, fmt.Errorf("reorder: %w", err)
	}
	changed := slices.Contains(moved, true)
	if changed && bumpParent {
		if _, err := tx.Exec(ctx,
			`UPDATE user_personal_collections SET updated_at = now() WHERE id = $1 AND collection_type = $2 AND NOT native`,
			collectionID, collectionType,
		); err != nil {
			return false, fmt.Errorf("reorder: bump parent: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("reorder: commit: %w", err)
	}
	return changed, nil
}

// deleteABSCollectionRow deletes an Audiobookshelf collection or playlist
// and its entries. user_personal_collection_items has no FK to its parent,
// so the items go first.
func deleteABSCollectionRow(ctx context.Context, pool *pgxpool.Pool, id, collectionType string) error {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("delete %s: begin tx: %w", collectionType, err)
	}
	defer func() { _ = tx.Rollback(ctx) }() // a no-op after Commit
	if _, err := tx.Exec(ctx, `
		DELETE FROM user_personal_collection_items i
		 USING user_personal_collections c
		 WHERE c.id = $1 AND c.collection_type = $2 AND NOT c.native
		   AND i.user_id = c.user_id AND i.collection_id = c.id`,
		id, collectionType,
	); err != nil {
		return fmt.Errorf("delete %s items: %w", collectionType, err)
	}
	if _, err := tx.Exec(ctx,
		`DELETE FROM user_personal_collections WHERE id = $1 AND collection_type = $2 AND NOT native`,
		id, collectionType,
	); err != nil {
		return fmt.Errorf("delete %s: %w", collectionType, err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("delete %s: commit: %w", collectionType, err)
	}
	return nil
}
