package userstore

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// WatchedItemReader exposes the two reads that decide whether an episode
// without a file still needs a history cutoff.
type WatchedItemReader interface {
	LatestHistoryIDs(context.Context, string, map[string][]string) (map[string]string, error)
	ListProgressByMediaItems(context.Context, string, []string) (map[string]WatchProgress, error)
}

// UnwatchReader reads profile state under the batch's write lock. When
// the catalog shares Pool, it must use Tx to avoid borrowing a second
// connection while the first is held. SQLite leaves both fields nil.
type UnwatchReader struct {
	WatchedItemReader
	Pool *pgxpool.Pool
	Tx   pgx.Tx
}

// ResolveUnwatched runs before either side of the edit writes. A retry
// resolves from scratch against that attempt's view of history and progress.
type ResolveUnwatched func(UnwatchReader) ([]string, error)

// UnwatchIDs is the fixed set for a batch without series or seasons.
func UnwatchIDs(ids ...string) ResolveUnwatched {
	return func(UnwatchReader) ([]string, error) { return ids, nil }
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
