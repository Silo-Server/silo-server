package userdb

import (
	"context"
	"time"

	"github.com/Silo-Server/silo-server/internal/userstore"
)

var _ userstore.FavoritesBatchUpdater = (*SQLiteUserStore)(nil)

// UpdateFavoritesBatch atomically adds and removes favorites for one profile
// inside a single SQLite transaction.
func (s *SQLiteUserStore) UpdateFavoritesBatch(
	ctx context.Context,
	profileID string,
	addIDs, removeIDs []string,
	addedAt time.Time,
) ([]string, []string, error) {
	return s.updateListBatch(ctx, profileID, addIDs, removeIDs, addedAt,
		`INSERT OR IGNORE INTO favorites (profile_id, media_item_id, added_at) VALUES (?, ?, ?)`,
		`DELETE FROM favorites WHERE profile_id = ? AND media_item_id = ?`)
}
