package metadata

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// matchQueue is what the movie and series match queues have in common. Their
// rows have different keys, but hold their state, lease, backoff and input
// fingerprint in the same columns.
type matchQueue struct {
	pool *pgxpool.Pool
	// table is an identifier chosen in this package, never user input.
	table    string
	revision int
}

// queueFilter is a SQL condition and the arguments its placeholders number
// from $1.
type queueFilter struct {
	sql  string
	args []any
}

// matchQueueFileNeedsMatchSQL holds for a file (mf) whose item (mi) is missing
// or still unmatched.
const matchQueueFileNeedsMatchSQL = `(
		mf.content_id IS NULL OR mf.content_id = '' OR
		lower(trim(COALESCE(mi.status, ''))) IN ('pending', 'unmatched', 'ambiguous')
	  )`

// matchQueueResetSQL forgets a row's failures and makes it pending.
const matchQueueResetSQL = `state = 'pending', deterministic_attempt_count = 0, parked_at = NULL,
			failure_kind = '', failure_detail = '{}'::jsonb, last_error = '', updated_at = NOW()`

// matchQueueWakeSQL resets a row and makes it due, unless a worker holds it.
const matchQueueWakeSQL = matchQueueResetSQL + `,
			available_at = CASE WHEN q.lease_token = '' THEN NOW() ELSE q.available_at END`

// matchQueueHandBackSQL ends a lease whose row is to run again at once.
const matchQueueHandBackSQL = `available_at = NOW(), lease_token = '', lease_forced_rerun = false, updated_at = NOW()`

// matchQueueFailureSQL records a failed attempt. Its placeholders, and the
// lease token callers must check as $6, number matchFailureArgs. A rerun
// requested meanwhile wins over the failure.
var matchQueueFailureSQL = `last_error = CASE WHEN rerun_requested THEN last_error ELSE left($1, 2000) END,
			failure_kind = CASE WHEN rerun_requested THEN failure_kind ELSE $2 END,
			failure_detail = CASE WHEN rerun_requested THEN failure_detail ELSE $3::jsonb END,
			deterministic_attempt_count = CASE
				WHEN rerun_requested THEN deterministic_attempt_count
				ELSE deterministic_attempt_count + CASE WHEN $2 = 'provider_transient' THEN 0 ELSE 1 END
			END,
			state = CASE
				WHEN rerun_requested THEN 'pending'
				WHEN $2 <> 'provider_transient' AND deterministic_attempt_count + 1 >= 3 THEN 'parked'
				ELSE 'pending'
			END,
			parked_at = CASE
				WHEN rerun_requested THEN NULL
				WHEN $2 <> 'provider_transient' AND deterministic_attempt_count + 1 >= 3 THEN NOW()
				ELSE NULL
			END,
			available_at = CASE
				WHEN rerun_requested THEN NOW()
				WHEN $2 = 'provider_transient' THEN ` + matchQueueBackoffExpr("$4", "$5") + `
				WHEN deterministic_attempt_count + 1 = 1 THEN NOW() + interval '1 hour'
				ELSE NOW() + interval '24 hours'
			END,
			lease_token = '',
			rerun_requested = rerun_requested OR lease_forced_rerun,
			lease_forced_rerun = false,
			updated_at = NOW()`

// matchFailureArgs returns the arguments of matchQueueFailureSQL and, as $6,
// the lease token. extra adds fields to the stored detail.
func matchFailureArgs(failure MatchFailure, retryDelay time.Duration, leaseToken string, extra map[string]any) ([]any, error) {
	if err := requireLeaseToken(leaseToken); err != nil {
		return nil, err
	}
	message := boundedMatchFailureMessage(failure.Message)
	fields := map[string]any{"message": message, "decision": boundedMatchDecision(failure.Decision)}
	for name, value := range extra {
		fields[name] = value
	}
	detail, err := json.Marshal(fields)
	if err != nil {
		return nil, fmt.Errorf("encoding match failure: %w", err)
	}
	return []any{message, normalizeMatchFailureKind(failure.Kind), detail,
		intervalLiteral(retryDelay), intervalLiteral(matchQueueRetryMaxDelay), leaseToken}, nil
}

// requireLeaseToken refuses an empty token, which every unclaimed row carries.
func requireLeaseToken(leaseToken string) error {
	if strings.TrimSpace(leaseToken) == "" {
		return errors.New("lease token is required")
	}
	return nil
}

func requirePositiveID(label string, id int) error {
	if id <= 0 {
		return fmt.Errorf("%s must be positive", label)
	}
	return nil
}

// upsertSQL ends an INSERT whose rows conflict on key. A changed fingerprint
// or matcher revision resets the row and wakes it, unless a worker holds it,
// in which case it runs again afterwards. An unchanged row keeps its backoff.
// set holds further assignments, each ending in a comma.
func (q matchQueue) upsertSQL(key, set string) string {
	return strings.NewReplacer(
		"CHANGED", "("+q.table+".input_fingerprint <> EXCLUDED.input_fingerprint OR "+q.table+".matcher_revision <> EXCLUDED.matcher_revision)",
		"QUEUE", q.table,
	).Replace(`
		ON CONFLICT (` + key + `) DO UPDATE SET ` + set + `
			available_at = CASE
				WHEN CHANGED AND QUEUE.lease_token = '' THEN LEAST(QUEUE.available_at, EXCLUDED.available_at)
				WHEN CHANGED THEN QUEUE.available_at
				ELSE GREATEST(QUEUE.available_at, EXCLUDED.available_at)
			END,
			state = CASE WHEN CHANGED THEN 'pending' ELSE QUEUE.state END,
			deterministic_attempt_count = CASE WHEN CHANGED THEN 0 ELSE QUEUE.deterministic_attempt_count END,
			failure_kind = CASE WHEN CHANGED THEN '' ELSE QUEUE.failure_kind END,
			failure_detail = CASE WHEN CHANGED THEN '{}'::jsonb ELSE QUEUE.failure_detail END,
			last_error = CASE WHEN CHANGED THEN '' ELSE QUEUE.last_error END,
			parked_at = CASE WHEN CHANGED THEN NULL ELSE QUEUE.parked_at END,
			rerun_requested = CASE WHEN CHANGED THEN true ELSE QUEUE.rerun_requested END,
			input_fingerprint = EXCLUDED.input_fingerprint,
			matcher_revision = EXCLUDED.matcher_revision,
			updated_at = NOW()`)
}

// sync brings the queue in line with its files: insert adds or refreshes the
// rows of the files that need a match, and prune drops the rows nothing may
// claim any more.
func (q matchQueue) sync(ctx context.Context, insert, prune queueFilter) error {
	err := pgx.BeginFunc(ctx, q.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, insert.sql, insert.args...); err != nil {
			return fmt.Errorf("upserting rows: %w", err)
		}
		if _, err := tx.Exec(ctx, prune.sql, prune.args...); err != nil {
			return fmt.Errorf("deleting stale rows: %w", err)
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("syncing %s: %w", q.table, err)
	}
	return nil
}

// exec runs one statement and returns how many rows it affected.
func (q matchQueue) exec(ctx context.Context, action, sql string, args ...any) (int, error) {
	tag, err := q.pool.Exec(ctx, sql, args...)
	if err != nil {
		return 0, fmt.Errorf("%s %s: %w", action, q.table, err)
	}
	return int(tag.RowsAffected()), nil
}

// wake resets the rows inputs selects and stores their current fingerprint.
// inputs selects the key columns and an input_fingerprint, set adds further
// assignments, and where joins inputs to q.
func (q matchQueue) wake(ctx context.Context, inputs, set, where string, args ...any) (int, error) {
	return q.exec(ctx, "waking", `
		WITH inputs AS (`+inputs+`)
		UPDATE `+q.table+` q
		SET `+matchQueueWakeSQL+`,
			input_fingerprint = inputs.input_fingerprint, matcher_revision = `+strconv.Itoa(q.revision)+`,
			`+set+`
		FROM inputs
		WHERE `+where, args...)
}

// inputsChangedSQL holds when wake's inputs differ from what q last saw.
func (q matchQueue) inputsChangedSQL() string {
	return `q.input_fingerprint <> inputs.input_fingerprint OR q.matcher_revision <> ` + strconv.Itoa(q.revision)
}

// leaseSQL is the assignment that claims a row of candidates c for the token
// in the numbered placeholder.
func (q matchQueue) leaseSQL(token int) string {
	return `last_attempted_at = NOW(),
				attempt_count = q.attempt_count + 1,
				available_at = NOW() + '` + intervalLiteral(matchQueueClaimLease) + `'::interval,
				lease_token = $` + strconv.Itoa(token) + `,
				lease_forced_rerun = c.rerun_requested,
				rerun_requested = false,
				updated_at = NOW()`
}

// ReleaseLease makes any unfinished rows from one batch immediately claimable.
// Rows completed, failed, expired, or explicitly retried no longer carry this
// token and are therefore untouched.
func (q matchQueue) ReleaseLease(ctx context.Context, leaseToken string) (int, error) {
	if err := requireLeaseToken(leaseToken); err != nil {
		return 0, err
	}
	return q.exec(ctx, "releasing a lease on", `
		UPDATE `+q.table+`
		SET rerun_requested = rerun_requested OR lease_forced_rerun,
			attempt_count = GREATEST(attempt_count - 1, 0), `+matchQueueHandBackSQL+`
		WHERE lease_token = $1 AND state = 'pending'
	`, leaseToken)
}

// claimContext returns the context for a claim made under ctx. It ends a few
// seconds after ctx does, so that a claim under way when a scan is canceled
// still tells the worker which rows to give back. PostgreSQL ignores a cancel
// while it writes a commit to disk: a claim cut off then would leave its rows
// leased with nobody knowing.
func claimContext(ctx context.Context) (context.Context, context.CancelFunc) {
	claimCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	stop := context.AfterFunc(ctx, func() { time.AfterFunc(matchQueueClaimGrace, cancel) })
	return claimCtx, func() {
		stop()
		cancel()
	}
}

// releaseClaimAfterError hands back a claim whose rows could not be loaded.
func (q matchQueue) releaseClaimAfterError(ctx context.Context, leaseToken string, claimErr error) error {
	releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	_, releaseErr := q.ReleaseLease(releaseCtx, leaseToken)
	return errors.Join(claimErr, releaseErr)
}

// DeleteByFolder drops every queued row of a library.
func (q matchQueue) DeleteByFolder(ctx context.Context, folderID int) (int, error) {
	if err := requirePositiveID("folder id", folderID); err != nil {
		return 0, err
	}
	return q.exec(ctx, "clearing a library from", `DELETE FROM `+q.table+` WHERE media_folder_id = $1`, folderID)
}

// CountStatesByFolders returns queue aggregates for every requested library in
// one query. Libraries without rows are omitted from the result map.
func (q matchQueue) CountStatesByFolders(ctx context.Context, folderIDs []int) (map[int]MatchQueueStateCounts, error) {
	if len(folderIDs) == 0 {
		return map[int]MatchQueueStateCounts{}, nil
	}
	rows, err := q.pool.Query(ctx, `
		SELECT
			media_folder_id,
			COUNT(*) FILTER (WHERE state = 'pending'),
			COUNT(*) FILTER (WHERE state = 'parked')
		FROM `+q.table+`
		WHERE media_folder_id = ANY($1)
		GROUP BY media_folder_id
	`, folderIDs)
	if err != nil {
		return nil, fmt.Errorf("counting %s states: %w", q.table, err)
	}
	type libraryCounts struct{ FolderID, Pending, Parked int }
	libraries, err := pgx.CollectRows(rows, pgx.RowToStructByPos[libraryCounts])
	if err != nil {
		return nil, fmt.Errorf("reading %s states: %w", q.table, err)
	}
	counts := make(map[int]MatchQueueStateCounts, len(libraries))
	for _, library := range libraries {
		counts[library.FolderID] = MatchQueueStateCounts{Pending: library.Pending, Parked: library.Parked}
	}
	return counts, nil
}

// hasDue reports whether due, the FROM and WHERE of a claim, selects a row.
func (q matchQueue) hasDue(ctx context.Context, due string) (found bool, err error) {
	if err := q.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1`+due+`)`).Scan(&found); err != nil {
		return false, fmt.Errorf("checking for due %s jobs: %w", q.table, err)
	}
	return found, nil
}

// listMatchQueue returns one page of a library's rows and how many it has.
// columns must match T's fields in order. Parked rows come first, then the
// order claims use, with key breaking ties.
func listMatchQueue[T any](ctx context.Context, q matchQueue, folderID, limit, offset int, columns, join, key string) ([]T, int, error) {
	if err := requirePositiveID("folder id", folderID); err != nil {
		return nil, 0, err
	}
	var total int
	if err := q.pool.QueryRow(ctx, `SELECT COUNT(*) FROM `+q.table+` WHERE media_folder_id = $1`, folderID).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("counting %s rows: %w", q.table, err)
	}
	rows, err := q.pool.Query(ctx, `
		SELECT `+columns+`
		FROM `+q.table+` q `+join+`
		WHERE q.media_folder_id = $1
		ORDER BY (q.state = 'parked') DESC, q.available_at ASC, q.last_attempted_at ASC NULLS FIRST, `+key+` ASC
		LIMIT $2 OFFSET $3
	`, folderID, limit, offset)
	if err != nil {
		return nil, 0, fmt.Errorf("listing %s rows: %w", q.table, err)
	}
	entries, err := pgx.CollectRows(rows, pgx.RowToStructByPos[T])
	if err != nil {
		return nil, 0, fmt.Errorf("reading %s rows: %w", q.table, err)
	}
	return entries, total, nil
}

func intervalLiteral(d time.Duration) string {
	return fmt.Sprintf("%.0f seconds", d.Seconds())
}

func nullTime(ts time.Time) *time.Time {
	if ts.IsZero() {
		return nil
	}
	return &ts
}
