package userdb

import (
	"context"
	"time"

	"github.com/Silo-Server/silo-server/internal/userstore"
)

var _ userstore.WatchlistBatchUpdater = (*SQLiteUserStore)(nil)

// UpdateWatchlistBatch atomically adds and removes watchlist entries for one
// profile inside a single SQLite transaction.
func (s *SQLiteUserStore) UpdateWatchlistBatch(
	ctx context.Context,
	profileID string,
	addIDs, removeIDs []string,
	addedAt time.Time,
) ([]string, []string, error) {
	return s.updateListBatch(ctx, profileID, addIDs, removeIDs, addedAt,
		`INSERT OR IGNORE INTO watchlist (profile_id, media_item_id, added_at, entry_version) VALUES (?, ?, ?, hex(randomblob(16)))`,
		`DELETE FROM watchlist WHERE profile_id = ? AND media_item_id = ?`)
}
