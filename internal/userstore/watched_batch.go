package userstore

import (
	"context"
	"time"
)

// WatchedItemReader exposes the two reads that decide whether an episode
// without a file still needs a history cutoff.
type WatchedItemReader interface {
	LatestHistoryIDs(context.Context, string, map[string][]string) (map[string]string, error)
	ListProgressByMediaItems(context.Context, string, []string) (map[string]WatchProgress, error)
}

// ResolveUnwatched runs before either side of the edit writes. A retry
// resolves from scratch against that attempt's view of history and progress.
type ResolveUnwatched func(WatchedItemReader) ([]string, error)

// UnwatchIDs returns a fixed set when no profile lookup is needed.
func UnwatchIDs(ids ...string) ResolveUnwatched {
	return func(WatchedItemReader) ([]string, error) { return ids, nil }
}

// WatchedBatchResult identifies the changes to publish after commit.
type WatchedBatchResult struct {
	Entries    []WatchHistoryEntry
	ClearedIDs []string
}

// WatchedBatchApplier applies both sides of a profile edit atomically.
type WatchedBatchApplier interface { //nolint:iface // implemented by both stores, asserted by watchstate.Service
	ApplyWatchedBatch(
		ctx context.Context,
		profileID string,
		watchedTargets []MarkWatchedTarget,
		watchedEntries []WatchHistoryEntry,
		resolve ResolveUnwatched,
		clearedAt time.Time,
	) (WatchedBatchResult, error)
}
