package userdb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"

	"github.com/Silo-Server/silo-server/internal/userstore"
)

var _ userstore.CollectionItemsPatcher = (*SQLiteUserStore)(nil)

// PatchCollectionItems atomically removes removeIDs and appends missing addIDs
// to a manual personal collection inside an immediate SQLite transaction.
func (s *SQLiteUserStore) PatchCollectionItems(ctx context.Context, collectionID string, addIDs, removeIDs []string) (addedCount, removedCount int, err error) {
	err = s.writeOnBooks(ctx, slices.Concat(addIDs, removeIDs), func(exec preferenceSettingsExecutor, state userstore.BookState) error {
		addedCount, removedCount = 0, 0
		var exists int
		if err := exec.QueryRowContext(ctx, `SELECT 1 FROM personal_collections WHERE id = ?`, collectionID).Scan(&exists); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("collection %s: %w", collectionID, userstore.ErrCollectionNotFound)
			}
			return err
		}
		for _, id := range state.All(removeIDs) {
			res, err := exec.ExecContext(ctx, `DELETE FROM personal_collection_items WHERE collection_id = ? AND media_item_id = ?`, collectionID, id)
			if err != nil {
				return err
			}
			n, err := res.RowsAffected()
			if err != nil {
				return err
			}
			removedCount += int(n)
		}
		if len(addIDs) == 0 {
			return nil
		}
		var last int
		if err := exec.QueryRowContext(ctx, `SELECT COALESCE(MAX(position), -1) FROM personal_collection_items WHERE collection_id = ?`, collectionID).Scan(&last); err != nil {
			return err
		}
		now := nowUTC()
		for _, id := range state.All(addIDs) {
			res, err := exec.ExecContext(ctx,
				`INSERT OR IGNORE INTO personal_collection_items (collection_id, media_item_id, position, added_at) VALUES (?, ?, ?, ?)`,
				collectionID, id, last+1, now,
			)
			if err != nil {
				return err
			}
			n, err := res.RowsAffected()
			if err != nil {
				return err
			}
			if n > 0 {
				addedCount++
				last++
			}
		}
		return nil
	})
	return addedCount, removedCount, err
}
