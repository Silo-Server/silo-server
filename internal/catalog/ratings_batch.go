package catalog

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// RatingBatchEntry is one rating write inside PatchBatch.
type RatingBatchEntry struct {
	MediaItemID string
	Score       int
}

const maxRatingBatchDeadlockRetries = 3

// PatchBatch atomically upserts set entries (updating rated_at) and deletes
// removeIDs for one profile in a single transaction. A profile-scoped advisory
// transaction lock prevents deadlocks between concurrent inverse rating batches.
func (r *RatingsRepo) PatchBatch(
	ctx context.Context,
	userID int,
	profileID string,
	set []RatingBatchEntry,
	removeIDs []string,
) error {
	if len(set) == 0 && len(removeIDs) == 0 {
		return nil
	}
	sortedSet := slices.Clone(set)
	slices.SortFunc(sortedSet, func(a, b RatingBatchEntry) int {
		return strings.Compare(a.MediaItemID, b.MediaItemID)
	})
	sortedRemove := slices.Clone(removeIDs)
	slices.Sort(sortedRemove)

	var lastErr error
	for attempt := 0; attempt < maxRatingBatchDeadlockRetries; attempt++ {
		err := r.patchBatchOnce(ctx, userID, profileID, sortedSet, sortedRemove)
		if err == nil {
			return nil
		}
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "40P01" {
			return err
		}
		lastErr = err
	}
	return lastErr
}

func (r *RatingsRepo) patchBatchOnce(
	ctx context.Context,
	userID int,
	profileID string,
	set []RatingBatchEntry,
	removeIDs []string,
) error {
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return fmt.Errorf("begin patch ratings batch: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx,
		`SELECT pg_advisory_xact_lock($1::integer, hashtext('user-ratings:' || $2))`,
		userID, profileID,
	); err != nil {
		return fmt.Errorf("lock ratings batch: %w", err)
	}

	if len(set) > 0 {
		ids := make([]string, len(set))
		scores := make([]int, len(set))
		for i, entry := range set {
			ids[i] = entry.MediaItemID
			scores[i] = entry.Score
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO user_ratings (user_id, profile_id, media_item_id, rating, rated_at)
			SELECT $1, $2, id, score, NOW()
			FROM unnest($3::text[], $4::int[]) AS t(id, score)
			ORDER BY id
			ON CONFLICT (user_id, profile_id, media_item_id)
			DO UPDATE SET rating = EXCLUDED.rating, rated_at = EXCLUDED.rated_at`,
			userID, profileID, ids, scores,
		); err != nil {
			return fmt.Errorf("upserting ratings batch: %w", err)
		}
	}

	if len(removeIDs) > 0 {
		if _, err := tx.Exec(ctx, `
			DELETE FROM user_ratings
			WHERE user_id = $1 AND profile_id = $2 AND media_item_id = ANY($3::text[])`,
			userID, profileID, removeIDs,
		); err != nil {
			return fmt.Errorf("deleting ratings batch: %w", err)
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit patch ratings batch: %w", err)
	}
	return nil
}
