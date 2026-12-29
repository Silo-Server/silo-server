package userstore

import (
	"context"
	"time"
)

// WatchlistBatchUpdater is an optional store capability that atomically adds
// and removes items on one profile's watchlist in a single transaction,
// returning only the IDs that actually transitioned. A decorator may
// report a cleanup error alongside IDs committed by the backing store.
type WatchlistBatchUpdater interface { //nolint:iface // implemented by both stores, asserted by PersonalDataHandler
	UpdateWatchlistBatch(
		ctx context.Context,
		profileID string,
		addIDs, removeIDs []string,
		addedAt time.Time,
	) (added, removed []string, err error)
}
