package pgstore

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/Silo-Server/silo-server/internal/userstore"
)

var _ userstore.WatchlistBatchUpdater = (*PostgresUserStore)(nil)

const (
	maxWatchlistBatchDeadlockRetries = 3
	pgDeadlockWatchlistBatch         = "40P01"
)

// UpdateWatchlistBatch atomically inserts addIDs and deletes removeIDs for one
// profile's watchlist, returning only the IDs that changed state. A profile-
// scoped advisory transaction lock serializes concurrent inverse deltas so two
// overlapping PATCH requests cannot deadlock.
func (s *PostgresUserStore) UpdateWatchlistBatch(
	ctx context.Context,
	profileID string,
	addIDs, removeIDs []string,
	addedAt time.Time,
) ([]string, []string, error) {
	cleanAdd := compactMediaItemIDs(addIDs)
	cleanRemove := compactMediaItemIDs(removeIDs)
	if len(cleanAdd) == 0 && len(cleanRemove) == 0 {
		return nil, nil, nil
	}
	if addedAt.IsZero() {
		addedAt = time.Now().UTC()
	}
	sortedAdd := slices.Clone(cleanAdd)
	slices.Sort(sortedAdd)
	sortedRemove := slices.Clone(cleanRemove)
	slices.Sort(sortedRemove)

	var lastErr error
	for attempt := 0; attempt < maxWatchlistBatchDeadlockRetries; attempt++ {
		added, removed, err := s.updateWatchlistBatchOnce(ctx, profileID, sortedAdd, sortedRemove, addedAt.UTC())
		if err == nil {
			return added, removed, nil
		}
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != pgDeadlockWatchlistBatch {
			return nil, nil, err
		}
		lastErr = err
	}
	return nil, nil, lastErr
}

func (s *PostgresUserStore) updateWatchlistBatchOnce(
	ctx context.Context,
	profileID string,
	addIDs, removeIDs []string,
	addedAt time.Time,
) ([]string, []string, error) {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return nil, nil, fmt.Errorf("begin update watchlist batch: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx,
		`SELECT pg_advisory_xact_lock($1::integer, hashtext('personal-list-watchlist:' || $2))`,
		s.userID, profileID,
	); err != nil {
		return nil, nil, fmt.Errorf("lock watchlist batch: %w", err)
	}

	var added []string
	if len(addIDs) > 0 {
		rows, err := tx.Query(ctx, `
			INSERT INTO user_watchlist (user_id, profile_id, media_item_id, added_at, promotion_source)
			SELECT $1, $2, id, $4, NULL
			FROM unnest($3::text[]) AS id
			ORDER BY id
			ON CONFLICT (user_id, profile_id, media_item_id) DO NOTHING
			RETURNING media_item_id`,
			s.userID, profileID, addIDs, addedAt,
		)
		if err != nil {
			return nil, nil, fmt.Errorf("inserting watchlist batch: %w", err)
		}
		added, err = pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return nil, nil, fmt.Errorf("collecting inserted watchlist entries: %w", err)
		}
		if added, err = namedInserts(ctx, tx, addIDs, added); err != nil {
			return nil, nil, err
		}
	}

	var removed []string
	if len(removeIDs) > 0 {
		state, err := lockBookState(ctx, tx, removeIDs)
		if err != nil {
			return nil, nil, err
		}
		// A promotion inserts the watchlist entry before recording the
		// arrival. Delete both while a replacement still waits on our row.
		rows, err := tx.Query(ctx, `
			WITH removed AS (
				DELETE FROM user_watchlist
				WHERE user_id = $1 AND profile_id = $2 AND media_item_id = ANY($3::text[])
				RETURNING media_item_id
			), forgotten AS (
				DELETE FROM watchlist_title_promotions p USING removed r
				WHERE p.user_id = $1 AND p.profile_id = $2 AND p.media_item_id = r.media_item_id
			)
			SELECT media_item_id FROM removed`,
			s.userID, profileID, state.All(removeIDs),
		)
		if err != nil {
			return nil, nil, fmt.Errorf("deleting watchlist batch: %w", err)
		}
		removed, err = pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return nil, nil, fmt.Errorf("collecting deleted watchlist entries: %w", err)
		}
		removed = state.Named(removeIDs, removed)
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, nil, fmt.Errorf("commit update watchlist batch: %w", err)
	}
	return added, removed, nil
}
