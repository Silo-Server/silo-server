package userdb

import (
	"context"
	"fmt"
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
	cleanAdd := compactText(addIDs)
	cleanRemove := compactText(removeIDs)
	if len(cleanAdd) == 0 && len(cleanRemove) == 0 {
		return nil, nil, nil
	}
	if addedAt.IsZero() {
		addedAt = time.Now().UTC()
	}
	ts := addedAt.UTC().Format(time.RFC3339)

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, nil, fmt.Errorf("begin update favorites batch: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var added []string
	for _, id := range cleanAdd {
		res, err := tx.ExecContext(ctx,
			`INSERT OR IGNORE INTO favorites (profile_id, media_item_id, added_at) VALUES (?, ?, ?)`,
			profileID, id, ts,
		)
		if err != nil {
			return nil, nil, fmt.Errorf("inserting favorite %s: %w", id, err)
		}
		if n, _ := res.RowsAffected(); n > 0 {
			added = append(added, id)
		}
	}

	var removed []string
	for _, id := range cleanRemove {
		res, err := tx.ExecContext(ctx,
			`DELETE FROM favorites WHERE profile_id = ? AND media_item_id = ?`,
			profileID, id,
		)
		if err != nil {
			return nil, nil, fmt.Errorf("deleting favorite %s: %w", id, err)
		}
		if n, _ := res.RowsAffected(); n > 0 {
			removed = append(removed, id)
		}
	}

	if err := tx.Commit(); err != nil {
		return nil, nil, fmt.Errorf("commit update favorites batch: %w", err)
	}
	return added, removed, nil
}
