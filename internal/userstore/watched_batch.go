package userstore

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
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

// AlsoWrite writes the part of a profile edit that a store does not hold, the read
// state of ebooks, once everything else is written. In a PostgreSQL store it writes
// in tx, so the edit is whole. A SQLite store has no such transaction and passes nil
// just before its own commit, the one step that can still fail.
type AlsoWrite func(ctx context.Context, tx pgx.Tx) error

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
		also AlsoWrite,
	) (WatchedBatchResult, error)
}
