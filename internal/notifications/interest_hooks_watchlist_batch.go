package notifications

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/Silo-Server/silo-server/internal/userstore"
	"github.com/Silo-Server/silo-server/internal/watchlist"
)

// UpdateWatchlistBatch lets a shared store remove promotions in its own
// transaction. An external store needs to order removal with promotion.
func (s *interestTrackingStore) UpdateWatchlistBatch(
	ctx context.Context,
	profileID string,
	addIDs, removeIDs []string,
	addedAt time.Time,
) ([]string, []string, error) {
	updater, ok := s.UserStore.(userstore.WatchlistBatchUpdater)
	if !ok {
		return nil, nil, errors.New("wrapped user store does not support atomic watchlist batch updates")
	}
	if !s.externalWatchlist || s.system == nil || s.system.pool == nil || len(removeIDs) == 0 {
		return updater.UpdateWatchlistBatch(ctx, profileID, addIDs, removeIDs, addedAt)
	}
	// Persist the source first. If the process stops between the commits,
	// a worker can still distinguish the removed entry from a later add.
	if err := watchlist.BindLegacyPromotions(ctx, s.system.pool, s.UserStore, s.userID, profileID, removeIDs); err != nil {
		return nil, nil, err
	}
	tx, err := s.system.pool.Begin(ctx)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	if err := watchlist.PrepareBatchRemoval(ctx, tx, s.userID, profileID, removeIDs); err != nil {
		return nil, nil, err
	}
	added, removed, err := updater.UpdateWatchlistBatch(ctx, profileID, addIDs, removeIDs, addedAt)
	if err != nil {
		return nil, nil, err
	}
	// The store has committed. Finish cleanup even if the client disconnects.
	commitCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := tx.Commit(commitCtx); err != nil {
		return added, removed, fmt.Errorf("committing watchlist promotion cleanup: %w", err)
	}
	return added, removed, nil
}
