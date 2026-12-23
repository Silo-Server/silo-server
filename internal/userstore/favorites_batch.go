package userstore

import (
	"context"
	"time"
)

// FavoritesBatchUpdater is an optional store capability that atomically adds
// and removes items on one profile's favorites list in a single transaction,
// returning only the IDs that actually transitioned.
type FavoritesBatchUpdater interface { //nolint:iface // implemented by both stores, asserted by PersonalDataHandler
	UpdateFavoritesBatch(
		ctx context.Context,
		profileID string,
		addIDs, removeIDs []string,
		addedAt time.Time,
	) (added, removed []string, err error)
}
