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

var _ userstore.FavoritesBatchUpdater = (*PostgresUserStore)(nil)

const (
	maxPersonalListBatchDeadlockRetries = 3
	pgDeadlockFavoritesBatch            = "40P01"
)

// UpdateFavoritesBatch atomically inserts addIDs and deletes removeIDs for one
// profile's favorites, returning only the IDs that changed state. A profile-
// scoped advisory transaction lock serializes concurrent inverse deltas so two
// overlapping PATCH requests cannot deadlock.
func (s *PostgresUserStore) UpdateFavoritesBatch(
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
	for attempt := 0; attempt < maxPersonalListBatchDeadlockRetries; attempt++ {
		added, removed, err := s.updateFavoritesBatchOnce(ctx, profileID, sortedAdd, sortedRemove, addedAt.UTC())
		if err == nil {
			return added, removed, nil
		}
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != pgDeadlockFavoritesBatch {
			return nil, nil, err
		}
		lastErr = err
	}
	return nil, nil, lastErr
}

func (s *PostgresUserStore) updateFavoritesBatchOnce(
	ctx context.Context,
	profileID string,
	addIDs, removeIDs []string,
	addedAt time.Time,
) ([]string, []string, error) {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return nil, nil, fmt.Errorf("begin update favorites batch: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx,
		`SELECT pg_advisory_xact_lock($1::integer, hashtext('personal-list-favorites:' || $2))`,
		s.userID, profileID,
	); err != nil {
		return nil, nil, fmt.Errorf("lock favorites batch: %w", err)
	}

	var added []string
	if len(addIDs) > 0 {
		rows, err := tx.Query(ctx, `
			WITH inserted AS (
				INSERT INTO user_favorites (user_id, profile_id, media_item_id, added_at)
				SELECT $1, $2, id, $4
				FROM unnest($3::text[]) AS id
				ORDER BY id
				ON CONFLICT (user_id, profile_id, media_item_id) DO NOTHING
				RETURNING media_item_id
			),
			synced AS (
				UPDATE watch_provider_list_items w
				SET local_present = true,
					last_seen_local_at = GREATEST(COALESCE(w.last_seen_local_at, $4), $4),
					last_error = '',
					updated_at = now()
				FROM watch_provider_connections c, inserted i
				WHERE w.connection_id = c.id
				  AND c.user_id = $1
				  AND c.profile_id = $2
				  AND w.list_kind = 'favorites'
				  AND w.media_item_id = i.media_item_id
			)
			SELECT media_item_id FROM inserted`,
			s.userID, profileID, addIDs, addedAt,
		)
		if err != nil {
			return nil, nil, fmt.Errorf("inserting favorites batch: %w", err)
		}
		added, err = pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return nil, nil, fmt.Errorf("collecting inserted favorites: %w", err)
		}
	}

	var removed []string
	if len(removeIDs) > 0 {
		rows, err := tx.Query(ctx, `
			WITH deleted AS (
				DELETE FROM user_favorites
				WHERE user_id = $1 AND profile_id = $2 AND media_item_id = ANY($3::text[])
				RETURNING media_item_id
			),
			synced AS (
				UPDATE watch_provider_list_items w
				SET local_present = false,
					last_removed_local_at = GREATEST(now(), w.last_exported_at),
					last_error = '',
					updated_at = now()
				FROM watch_provider_connections c, deleted d
				WHERE w.connection_id = c.id
				  AND c.user_id = $1
				  AND c.profile_id = $2
				  AND w.list_kind = 'favorites'
				  AND w.media_item_id = d.media_item_id
			)
			SELECT media_item_id FROM deleted`,
			s.userID, profileID, removeIDs,
		)
		if err != nil {
			return nil, nil, fmt.Errorf("deleting favorites batch: %w", err)
		}
		removed, err = pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return nil, nil, fmt.Errorf("collecting deleted favorites: %w", err)
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, nil, fmt.Errorf("commit update favorites batch: %w", err)
	}
	return added, removed, nil
}
