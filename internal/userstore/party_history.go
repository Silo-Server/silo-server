package userstore

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// LockPartyWriters lets simultaneous room writes proceed but serializes them
// with a history reset or profile deletion on any API node. Take these shared
// locks before reading profile existence or stamping a checkpoint. The next
// statement then sees any deletion that committed while we waited.
func LockPartyWriters(ctx context.Context, tx pgx.Tx, users []int, profiles []string) error {
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock_shared(uid,hashtext('imported-history:' || profile))
		FROM unnest($1::integer[],$2::text[]) AS m(uid,profile) ORDER BY uid,profile`, users, profiles)
	if err != nil {
		return fmt.Errorf("lock watch party profiles: %w", err)
	}
	return nil
}

// RemovePartyHistory deletes the requesting viewer's copies through the
// removal cutoff. The caller holds LockImportedHistory in this transaction.
// The SQLite outbox replays exactly the same cutoff after a restart.
func RemovePartyHistory(ctx context.Context, tx pgx.Tx, userID int, profileID string, ids []string, at time.Time) error {
	_, err := tx.Exec(ctx, `WITH removed AS (
		DELETE FROM watch_together_dismissals WHERE user_id=$1 AND profile_id=$2
		AND content_id=ANY($3::text[]) AND hidden_at<=$4
	) DELETE FROM watch_together_history WHERE user_id=$1 AND profile_id=$2
		AND content_id=ANY($3::text[]) AND updated_at<=$4`, userID, profileID, ids, at)
	if err != nil {
		return fmt.Errorf("delete watch party history: %w", err)
	}
	return nil
}

// PartyHistoryFlusher makes a SQLite account's outstanding personal removals
// visible to a party picker or a new shared resume before reading PostgreSQL.
type PartyHistoryFlusher interface { //nolint:iface // Implemented by SQLite and forwarded by the notifications decorator.
	FlushPartyHistory(context.Context, string) error
}
