package notifications

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/jackc/pgx/v5"
)

// ErrDeliveryNotFound reports that at least one requested notification delivery
// does not exist or does not belong to the acting profile.
var ErrDeliveryNotFound = errors.New("notification delivery not found")

// MarkReadBatch atomically validates ownership of every ID in ids for
// (userID, profileID) under deterministic row locks, marks unread rows read,
// and returns the IDs that actually transitioned from unread to read. If any
// ID is missing or belongs to another user/profile, nothing is updated and
// ErrDeliveryNotFound is returned.
func (r *DeliveryRepository) MarkReadBatch(
	ctx context.Context,
	userID int,
	profileID string,
	ids []string,
) ([]string, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	sortedIDs := slices.Clone(ids)
	slices.Sort(sortedIDs)
	sortedIDs = slices.Compact(sortedIDs)

	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return nil, fmt.Errorf("begin mark read batch: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	rows, err := tx.Query(ctx, `
		SELECT id, read_at IS NULL
		FROM notification_deliveries
		WHERE user_id = $1 AND profile_id = $2 AND id = ANY($3::text[])
		ORDER BY id
		FOR UPDATE`,
		userID, profileID, sortedIDs,
	)
	if err != nil {
		return nil, fmt.Errorf("locking notification deliveries: %w", err)
	}
	foundCount := 0
	unreadIDs := make([]string, 0, len(sortedIDs))
	for rows.Next() {
		var id string
		var unread bool
		if err := rows.Scan(&id, &unread); err != nil {
			rows.Close()
			return nil, fmt.Errorf("scanning notification delivery lock: %w", err)
		}
		foundCount++
		if unread {
			unreadIDs = append(unreadIDs, id)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating notification delivery locks: %w", err)
	}
	if foundCount != len(sortedIDs) {
		return nil, ErrDeliveryNotFound
	}

	var transitioned []string
	if len(unreadIDs) > 0 {
		updateRows, err := tx.Query(ctx, `
			UPDATE notification_deliveries
			SET read_at = now()
			WHERE user_id = $1 AND profile_id = $2 AND id = ANY($3::text[]) AND read_at IS NULL
			RETURNING id`,
			userID, profileID, unreadIDs,
		)
		if err != nil {
			return nil, fmt.Errorf("updating notification deliveries read: %w", err)
		}
		transitioned, err = pgx.CollectRows(updateRows, pgx.RowTo[string])
		if err != nil {
			return nil, fmt.Errorf("collecting marked notification deliveries: %w", err)
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit mark read batch: %w", err)
	}
	return transitioned, nil
}
