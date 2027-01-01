package userstore

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// ImportedHistorySharedLockSQL takes the profile's history lock in shared mode
// until the transaction ends, so a writer can queue it in the batch that
// writes. $1 is the user ID and $2 the profile ID.
const ImportedHistorySharedLockSQL = `SELECT pg_advisory_xact_lock_shared($1::integer, hashtext('imported-history:' || $2))`

// LockImportedHistoryShared takes, in tx, the profile's history lock in shared
// mode. Writers of live playback and watch state hold it together, and never
// while a LockImportedHistory holder is at work. A transaction holding it must
// not go on to take LockImportedHistory: two that did would deadlock.
func LockImportedHistoryShared(ctx context.Context, tx pgx.Tx, userID int, profileID string) error {
	if _, err := tx.Exec(ctx, ImportedHistorySharedLockSQL, userID, profileID); err != nil {
		return fmt.Errorf("lock imported history: %w", err)
	}
	return nil
}

// LockImportedHistory takes, in tx, the profile's history lock: a
// profile-scoped database lock that serializes imported-history
// deduplication, history resets and hiding, cutoff-aware progress writes, and
// a restore's merge of plays and hides across API nodes. Live playback saves
// wait for it too (LockImportedHistoryShared). Hash collisions only serialize
// unrelated profiles.
func LockImportedHistory(ctx context.Context, tx pgx.Tx, userID int, profileID string) error {
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1::integer, hashtext('imported-history:' || $2))`, userID, profileID)
	if err != nil {
		return fmt.Errorf("lock imported history: %w", err)
	}
	return nil
}
