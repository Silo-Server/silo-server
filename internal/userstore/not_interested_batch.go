package userstore

import (
	"context"
	"time"
)

// NotInterestedBatchUpdater is an optional store capability that atomically
// marks and unmarks Not interested items for one profile in a single
// transaction, returning only the IDs that actually transitioned.
type NotInterestedBatchUpdater interface { //nolint:iface // implemented by both stores, asserted by PersonalDataHandler
	UpdateNotInterestedBatch(
		ctx context.Context,
		profileID string,
		addIDs, removeIDs []string,
		addedAt time.Time,
	) (added, removed []string, err error)
}
