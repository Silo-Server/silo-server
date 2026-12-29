package repository

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/taskmanager"
)

// firingClaimRetention is how long a claim is kept when its window is
// shorter: longer than a weekly trigger's period, so a slot is never claimed
// twice. A claim with a longer window is kept for that window.
const firingClaimRetention = 8 * 24 * time.Hour

// PgFiringClaims implements taskmanager.FiringClaims on task_firing_claims.
type PgFiringClaims struct {
	pool *pgxpool.Pool
}

func NewPgFiringClaims(pool *pgxpool.Pool) *PgFiringClaims {
	return &PgFiringClaims{pool: pool}
}

// A first schedule edit and a default claim must agree which came first.
// There is no task_schedules row to lock until that edit commits.
func lockTaskFirings(ctx context.Context, tx pgx.Tx, key string) error {
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('task_firing_claims:' || $1, 0))`, key)
	return err
}

// ClaimFiring takes a transaction-scoped advisory lock on the task, so claims
// of one task run one at a time, then inserts the claim unless one exists at
// slot, or taken within window of due or of now, or whose own firing was
// due within window of due. The row, not the lock, is what a later firing on
// another server checks, so firings a few seconds apart are caught as well as
// concurrent ones. Each claim records when it expires, after the longer of
// its window and firingClaimRetention, and expired claims of every task are
// pruned in the same transaction, by one claim at a time: a task that stopped firing (an uninstalled
// plugin's) doesn't keep its claims, and a short-interval task never prunes
// a long-interval task's claim inside that claim's window.
func (r *PgFiringClaims) ClaimFiring(ctx context.Context, key string, slot time.Time, window time.Duration, due time.Time, requirements taskmanager.FiringRequirements) (bool, error) {
	window = max(window, 0)
	won := false
	err := pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		if err := lockTaskFirings(ctx, tx, key); err != nil {
			return fmt.Errorf("locking task firing claims: %w", err)
		}
		// A first firing keeps its original slot across restarts. If the
		// server that claimed it stopped before leasing the run, only pruning
		// removes that claim, so prune first, waiting for a prune in progress:
		// the claim then blocks the first run only until it expires.
		if requirements.NeverRun {
			if err := pruneFiringClaims(ctx, tx, true); err != nil {
				return err
			}
		}
		// History retains the latest execution even after its firing claim
		// expires, and a lease marks a run in progress, manual runs included.
		// A delayed replica must not repeat or overlap that first run.
		var taken bool
		if err := tx.QueryRow(ctx, `
			SELECT ($5 AND EXISTS (SELECT 1 FROM task_schedules WHERE task_key = $1))
			    OR ($6 AND (EXISTS (SELECT 1 FROM task_executions WHERE task_key = $1)
			                OR EXISTS (SELECT 1 FROM task_execution_leases WHERE task_key = $1)))
			    OR EXISTS (
				SELECT 1 FROM task_firing_claims
				WHERE task_key = $1
				  AND (slot = $2
				       OR (claimed_at > LEAST(clock_timestamp(), $4::timestamptz) - $3 * interval '1 microsecond'
				           AND (claimed_at < $4::timestamptz + $3 * interval '1 microsecond'
				                OR claimed_at > clock_timestamp() - $3 * interval '1 microsecond'))
				       OR (due_at > $4::timestamptz - $3 * interval '1 microsecond'
				           AND due_at < $4::timestamptz + $3 * interval '1 microsecond'))
			)`, key, slot, window.Microseconds(), due, requirements.Unsaved, requirements.NeverRun).Scan(&taken); err != nil {
			return fmt.Errorf("reading task firing claims: %w", err)
		}
		if taken {
			return nil
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO task_firing_claims (task_key, slot, claimed_at, due_at, expires_at)
			VALUES ($1, $2, clock_timestamp(), LEAST(clock_timestamp(), $4::timestamptz), clock_timestamp() + $3 * interval '1 microsecond')`,
			key, slot, max(window, firingClaimRetention).Microseconds(), due); err != nil {
			return fmt.Errorf("claiming task firing: %w", err)
		}
		if !requirements.NeverRun { // a first claim pruned before checking
			if err := pruneFiringClaims(ctx, tx, false); err != nil {
				return err
			}
		}
		won = true
		return nil
	})
	return won, err
}

// pruneFiringClaims deletes every task's expired claims. Pruning touches every
// task's rows, so claims of different tasks could delete overlapping rows in
// different orders and deadlock. One claim at a time prunes. With wait, a claim
// waits for a prune in progress and then sees its deletes; otherwise it leaves
// pruning to a later claim. Waiting can't deadlock: a claim that holds the
// prune lock never waits for another task's lock.
func pruneFiringClaims(ctx context.Context, tx pgx.Tx, wait bool) error {
	lock := `SELECT pg_try_advisory_xact_lock(hashtextextended('task_firing_claims:prune', 0))`
	if wait {
		// The void lock function yields its one row once the lock is free.
		lock = `SELECT true FROM pg_advisory_xact_lock(hashtextextended('task_firing_claims:prune', 0))`
	}
	var pruning bool
	if err := tx.QueryRow(ctx, lock).Scan(&pruning); err != nil {
		return fmt.Errorf("locking task firing claim pruning: %w", err)
	}
	if !pruning {
		return nil
	}
	// now() is stable within the statement, so the expiry index
	// bounds the scan; clock_timestamp() would scan every claim.
	if _, err := tx.Exec(ctx, `
		DELETE FROM task_firing_claims WHERE expires_at < now()`); err != nil {
		return fmt.Errorf("pruning task firing claims: %w", err)
	}
	return nil
}
