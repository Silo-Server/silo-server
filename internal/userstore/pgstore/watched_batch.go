package pgstore

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/Silo-Server/silo-server/internal/userstore"
)

var _ userstore.WatchedBatchApplier = (*PostgresUserStore)(nil)

const (
	maxWatchedBatchDeadlockRetries = 3
	pgDeadlockWatchedBatch         = "40P01"
)

type watchedBatchReader struct {
	db     preferenceSettingsExecutor
	userID int
}

// ApplyWatchedBatch applies watched marks and unwatched clears for one profile
// inside a single atomic transaction. It acquires the profile history cutoff
// lock first so concurrent reversed or overlapping mixed batches serialize
// cleanly instead of deadlocking.
func (s *PostgresUserStore) ApplyWatchedBatch(
	ctx context.Context,
	profileID string,
	watchedTargets []userstore.MarkWatchedTarget,
	watchedEntries []userstore.WatchHistoryEntry,
	resolve userstore.ResolveUnwatched,
	clearedAt time.Time,
	also userstore.AlsoWrite,
) (userstore.WatchedBatchResult, error) {
	var lastErr error
	for attempt := 0; attempt < maxWatchedBatchDeadlockRetries; attempt++ {
		result, err := s.applyWatchedBatchOnce(ctx, profileID, watchedTargets, watchedEntries, resolve, clearedAt, also)
		if err == nil {
			return result, nil
		}
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != pgDeadlockWatchedBatch {
			return userstore.WatchedBatchResult{}, err
		}
		lastErr = err
	}
	return userstore.WatchedBatchResult{}, lastErr
}

func (s *PostgresUserStore) applyWatchedBatchOnce(
	ctx context.Context,
	profileID string,
	watchedTargets []userstore.MarkWatchedTarget,
	watchedEntries []userstore.WatchHistoryEntry,
	resolve userstore.ResolveUnwatched,
	clearedAt time.Time,
	also userstore.AlsoWrite,
) (userstore.WatchedBatchResult, error) {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return userstore.WatchedBatchResult{}, fmt.Errorf("begin apply watched batch: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if err := LockHistoryCutoff(ctx, tx, s.userID, profileID); err != nil {
		return userstore.WatchedBatchResult{}, err
	}

	var result userstore.WatchedBatchResult
	if resolve != nil {
		ids, err := resolve(watchedBatchReader{db: tx, userID: s.userID})
		if err != nil {
			return userstore.WatchedBatchResult{}, err
		}
		result.ClearedIDs = compactMediaItemIDs(ids)
		slices.Sort(result.ClearedIDs)
	}
	if hasNonBlankWatchedTarget(watchedTargets) {
		result.Entries, err = s.markWatchedBatchTx(ctx, tx, profileID, watchedTargets, watchedEntries, nil, false)
		if err != nil {
			return userstore.WatchedBatchResult{}, err
		}
	}
	if len(result.ClearedIDs) > 0 {
		if err := s.clearWatchedState(ctx, tx, profileID, result.ClearedIDs, clearedAt); err != nil {
			return userstore.WatchedBatchResult{}, err
		}
	}

	if also != nil {
		if err := also(ctx, tx); err != nil {
			return userstore.WatchedBatchResult{}, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return userstore.WatchedBatchResult{}, fmt.Errorf("commit apply watched batch: %w", err)
	}
	return result, nil
}

func hasNonBlankWatchedTarget(targets []userstore.MarkWatchedTarget) bool {
	for _, target := range targets {
		if strings.TrimSpace(target.MediaItemID) != "" {
			return true
		}
	}
	return false
}
