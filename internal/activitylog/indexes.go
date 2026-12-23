package activitylog

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// dropIndexLockTimeout bounds how long a drop may hold up the log's writers.
var dropIndexLockTimeout = 2 * time.Second

// lockNotAvailable is the SQLSTATE of a statement that lock_timeout ended.
const lockNotAvailable = "55P03"

// replacedIndexes pairs each activity_log index with the smaller one that
// replaces it.
var replacedIndexes = []struct{ old, replacement string }{
	{"idx_activity_log_timestamp_id", "activity_log_time_idx"},
	{"idx_activity_log_playback_session_id", "activity_log_playback_session_idx"},
	{"idx_activity_log_request_id", "activity_log_request_idx"},
}

// ReplaceIndexes builds the replacement of each of replacedIndexes on every
// partition, concurrently, and then drops the index it replaces, so a lookup
// always has one of the two. An index whose drop would hold up a busy log is
// kept for the next run. Once all are replaced it does nothing.
func ReplaceIndexes(ctx context.Context, pool *pgxpool.Pool, pm PartitionManager) error {
	for _, index := range replacedIndexes {
		var exists bool
		if err := pool.QueryRow(ctx, `SELECT to_regclass($1) IS NOT NULL`, "public."+index.old).Scan(&exists); err != nil {
			return fmt.Errorf("checking index %s: %w", index.old, err)
		}
		if !exists {
			continue
		}
		if err := pm.EnsureIndexes(ctx, index.replacement); err != nil {
			return err
		}
		err := dropPartitionedIndex(ctx, pool, index.old)
		if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok && pgErr.Code == lockNotAvailable {
			slog.WarnContext(ctx, "activity log is busy; its replaced index is dropped by a later cleanup",
				"component", "activitylog", "index", index.old)
			continue
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// dropPartitionedIndex drops an index of a partitioned table, which cannot be
// done concurrently. The drop locks out the log's writers, and waiting for
// that lock blocks them too, so it gives up after dropIndexLockTimeout and is
// left to the next run.
func dropPartitionedIndex(ctx context.Context, pool *pgxpool.Pool, name string) error {
	err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT set_config('lock_timeout', $1, true)`, fmt.Sprintf("%dms", dropIndexLockTimeout.Milliseconds())); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, "DROP INDEX IF EXISTS "+pgx.Identifier{"public", name}.Sanitize())
		return err
	})
	if err != nil {
		return fmt.Errorf("dropping replaced index %s: %w", name, err)
	}
	return nil
}
