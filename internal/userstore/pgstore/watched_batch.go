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

// ApplyWatchedBatch applies watched marks and unwatched clears for one profile
// inside a single atomic transaction. It acquires the profile history cutoff
// lock first so concurrent reversed or overlapping mixed batches serialize
// cleanly instead of deadlocking.
func (s *PostgresUserStore) ApplyWatchedBatch(
	ctx context.Context,
	profileID string,
	watchedTargets []userstore.MarkWatchedTarget,
	watchedEntries []userstore.WatchHistoryEntry,
	unwatchedIDs []string,
	clearedAt time.Time,
) ([]userstore.WatchHistoryEntry, error) {
	hasWatched := hasNonBlankWatchedTarget(watchedTargets)
	cleanUnwatched := compactMediaItemIDs(unwatchedIDs)
	if !hasWatched && len(cleanUnwatched) == 0 {
		return nil, nil
	}
	slices.Sort(cleanUnwatched)

	var lastErr error
	for attempt := 0; attempt < maxWatchedBatchDeadlockRetries; attempt++ {
		written, err := s.applyWatchedBatchOnce(ctx, profileID, watchedTargets, watchedEntries, cleanUnwatched, clearedAt)
		if err == nil {
			return written, nil
		}
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != pgDeadlockWatchedBatch {
			return nil, err
		}
		lastErr = err
	}
	return nil, lastErr
}

func (s *PostgresUserStore) applyWatchedBatchOnce(
	ctx context.Context,
	profileID string,
	watchedTargets []userstore.MarkWatchedTarget,
	watchedEntries []userstore.WatchHistoryEntry,
	unwatchedIDs []string,
	clearedAt time.Time,
) ([]userstore.WatchHistoryEntry, error) {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return nil, fmt.Errorf("begin apply watched batch: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if err := LockHistoryCutoff(ctx, tx, s.userID, profileID); err != nil {
		return nil, err
	}

	var written []userstore.WatchHistoryEntry
	if hasNonBlankWatchedTarget(watchedTargets) {
		written, err = s.markWatchedBatchTx(ctx, tx, profileID, watchedTargets, watchedEntries, nil)
		if err != nil {
			return nil, err
		}
	}
	if len(unwatchedIDs) > 0 {
		if err := s.clearWatchedState(ctx, tx, profileID, unwatchedIDs, clearedAt); err != nil {
			return nil, err
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit apply watched batch: %w", err)
	}
	return written, nil
}

func hasNonBlankWatchedTarget(targets []userstore.MarkWatchedTarget) bool {
	for _, target := range targets {
		if strings.TrimSpace(target.MediaItemID) != "" {
			return true
		}
	}
	return false
}
