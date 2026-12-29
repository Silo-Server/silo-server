package userdb

import (
	"context"
	"time"

	"github.com/Silo-Server/silo-server/internal/userstore"
)

var _ userstore.NotInterestedBatchUpdater = (*SQLiteUserStore)(nil)

// UpdateNotInterestedBatch atomically marks and unmarks Not interested items
// for one profile inside a single SQLite transaction.
func (s *SQLiteUserStore) UpdateNotInterestedBatch(
	ctx context.Context,
	profileID string,
	addIDs, removeIDs []string,
	addedAt time.Time,
) ([]string, []string, error) {
	return s.updateListBatch(ctx, profileID, addIDs, removeIDs, addedAt,
		`INSERT OR IGNORE INTO not_interested (profile_id, media_item_id, added_at) VALUES (?, ?, ?)`,
		`DELETE FROM not_interested WHERE profile_id = ? AND media_item_id = ?`)
}
