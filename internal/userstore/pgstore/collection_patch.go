package pgstore

import (
	"context"
	"fmt"
	"slices"

	"github.com/Silo-Server/silo-server/internal/userstore"
)

var _ userstore.CollectionItemsPatcher = (*PostgresUserStore)(nil)

// PatchCollectionItems atomically removes removeIDs and appends missing addIDs
// to a manual personal collection under the collection parent lock and sorted
// member locks.
func (s *PostgresUserStore) PatchCollectionItems(ctx context.Context, collectionID string, addIDs, removeIDs []string) (addedCount, removedCount int, err error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, 0, fmt.Errorf("beginning collection items patch: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	state, err := s.lockCollectionMembers(ctx, tx, collectionID, slices.Concat(addIDs, removeIDs))
	if err != nil {
		return 0, 0, err
	}
	addIDs, removeIDs = state.all(addIDs), state.all(removeIDs)
	if err := s.lockExistingCollectionRow(ctx, tx, collectionID); err != nil {
		return 0, 0, err
	}

	lockIDs := make([]string, 0, len(addIDs)+len(removeIDs))
	lockIDs = append(lockIDs, addIDs...)
	lockIDs = append(lockIDs, removeIDs...)
	slices.Sort(lockIDs)
	lockIDs = slices.Compact(lockIDs)
	if len(lockIDs) > 0 {
		if _, err := tx.Exec(ctx, `
			SELECT 1 FROM user_personal_collection_items
			WHERE user_id = $1 AND collection_id = $2 AND media_item_id = ANY($3::text[]) AND sub_item_id = ''
			ORDER BY media_item_id
			FOR UPDATE
		`, s.userID, collectionID, lockIDs); err != nil {
			return 0, 0, fmt.Errorf("locking collection items: %w", err)
		}
	}

	if len(removeIDs) > 0 {
		tag, err := tx.Exec(ctx, `
			DELETE FROM user_personal_collection_items
			WHERE user_id = $1 AND collection_id = $2 AND media_item_id = ANY($3::text[]) AND sub_item_id = ''
		`, s.userID, collectionID, removeIDs)
		if err != nil {
			return 0, 0, fmt.Errorf("removing collection items: %w", err)
		}
		removedCount = int(tag.RowsAffected())
	}

	if len(addIDs) > 0 {
		tag, err := tx.Exec(ctx, `
			WITH wanted AS (
			  SELECT u.id, u.ord
			  FROM unnest($3::text[]) WITH ORDINALITY AS u(id, ord)
			  WHERE NOT EXISTS (
			    SELECT 1 FROM user_personal_collection_items t
			    WHERE t.user_id = $1 AND t.collection_id = $2 AND t.media_item_id = u.id AND t.sub_item_id = ''
			  )
			),
			last AS (
			  SELECT COALESCE(MAX(position), -1) AS position
			  FROM user_personal_collection_items
			  WHERE user_id = $1 AND collection_id = $2 AND sub_item_id = ''
			)
			INSERT INTO user_personal_collection_items (user_id, collection_id, media_item_id, position, added_at)
			SELECT $1, $2, wanted.id, last.position + row_number() OVER (ORDER BY wanted.ord), $4::timestamptz
			FROM wanted, last
			ON CONFLICT (user_id, collection_id, media_item_id, sub_item_id) DO NOTHING
		`, s.userID, collectionID, addIDs, nowUTC())
		if err != nil {
			return 0, 0, fmt.Errorf("appending collection items: %w", err)
		}
		addedCount = int(tag.RowsAffected())
	}

	if err := tx.Commit(ctx); err != nil {
		return 0, 0, fmt.Errorf("committing collection items patch: %w", err)
	}
	return addedCount, removedCount, nil
}
