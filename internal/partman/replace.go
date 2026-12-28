package partman

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
)

// IndexReplacement pairs an existing partitioned index with its ON ONLY replacement.
type IndexReplacement struct {
	Old, New string
}

// ReplaceIndexes builds one replacement at a time, keeping the old index
// available until every partition has a valid replacement. Before the
// migration and after cleanup there is only one index and nothing to do.
func (m *Manager) ReplaceIndexes(ctx context.Context, indexes []IndexReplacement) error {
	for _, index := range indexes {
		var pending bool
		if err := m.pool.QueryRow(ctx, `SELECT to_regclass($1) IS NOT NULL AND to_regclass($2) IS NOT NULL`,
			"public."+index.Old, "public."+index.New).Scan(&pending); err != nil {
			return fmt.Errorf("checking index %s: %w", index.Old, err)
		}
		if !pending {
			continue
		}
		err := m.replaceIndex(ctx, index)
		if errors.Is(err, ErrPartitionBusy) {
			// Leave both indexes for the next cleanup.
			slog.WarnContext(ctx, "partitioned table busy", "component", "partman", "table", m.table, "deferred_replacement", index.Old)
			continue
		}
		if err != nil {
			return fmt.Errorf("replacing index %s: %w", index.Old, err)
		}
	}
	return nil
}

// replaceIndex retries a busy table, pausing about ten seconds in all. The next
// cleanup can be a day away, and one attempt waits too briefly to find a gap in
// steady traffic. Each attempt keeps the partitions finished by earlier ones.
func (m *Manager) replaceIndex(ctx context.Context, index IndexReplacement) error {
	const attempts = 40
	for attempt := 1; ; attempt++ {
		err := m.ensureIndex(ctx, index.New)
		if err == nil {
			err = m.dropReplacedIndex(ctx, index)
		}
		if !errors.Is(err, ErrPartitionBusy) || attempt == attempts {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(busyRetryPause):
		}
	}
}

// PostgreSQL can't drop a partitioned index concurrently. Wait out vacuums on
// every partition first, then give up on busy parents and leaves almost at
// once, so new reads and writes never queue for long behind the drop.
func (m *Manager) dropReplacedIndex(ctx context.Context, index IndexReplacement) error {
	return pgx.BeginTxFunc(ctx, m.pool, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		table := pgx.Identifier{indexPublicSchema, m.table}.Sanitize()
		if err := m.waitForMaintenance(ctx, tx, table); err != nil {
			return err
		}
		if err := setLockTimeout(ctx, tx, indexLockTimeout); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "LOCK TABLE "+table+" IN ACCESS EXCLUSIVE MODE"); err != nil {
			return markBusy(err)
		}
		// A rollback could have removed the replacement since EnsureIndexes.
		// Recheck both indexes under the lock that protects the drop.
		var valid bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (
			SELECT FROM pg_index original JOIN pg_index replacement USING (indrelid)
			WHERE indrelid = to_regclass($1) AND original.indexrelid = to_regclass($2)
			  AND replacement.indexrelid = to_regclass($3) AND replacement.indisvalid
		)`, table, "public."+index.Old, "public."+index.New).Scan(&valid); err != nil || !valid {
			return err
		}
		_, err := tx.Exec(ctx, "DROP INDEX IF EXISTS "+pgx.Identifier{indexPublicSchema, index.Old}.Sanitize())
		return markBusy(err)
	})
}
