package userstore

import (
	"context"
	"time"
)

// WatchedBatchApplier is an optional store capability that applies both
// mark-watched and mark-unwatched leaf operations for one profile inside a
// single atomic transaction. Watched and unwatched media item IDs must be
// disjoint.
type WatchedBatchApplier interface { //nolint:iface // implemented by both stores, asserted by watchstate.Service
	ApplyWatchedBatch(
		ctx context.Context,
		profileID string,
		watchedTargets []MarkWatchedTarget,
		watchedEntries []WatchHistoryEntry,
		unwatchedIDs []string,
		clearedAt time.Time,
	) ([]WatchHistoryEntry, error)
}
