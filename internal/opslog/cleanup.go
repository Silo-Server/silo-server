package opslog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/database/pglock"
	"github.com/Silo-Server/silo-server/internal/partman"
)

const (
	keyEnabled                = "opslog.enabled"
	keyCaptureLevel           = "opslog.capture_level"
	keyRetentionDays          = "opslog.retention_days"
	keyCleanupInterval        = "opslog.cleanup_interval_minutes"
	keyMaxRows                = "opslog.max_rows"
	keyMaxSizeMB              = "opslog.max_size_mb"
	keyBucketPolicies         = "opslog.bucket_policies"
	defaultEnabled            = "true"
	defaultCaptureLevel       = "info"
	defaultRetentionStr       = "7"
	defaultRetention          = 7
	defaultCleanupIntervalStr = "15"
	defaultCleanupInterval    = 15
	defaultMaxRowsStr         = "1000000"
	defaultMaxRows            = int64(1_000_000)
	defaultMaxSizeMBStr       = "1024"
	defaultMaxSizeMB          = int64(1024)
	cleanupBatchSize          = 10000
)

// cleanupAdvisoryLock lets one server at a time delete from the log.
const cleanupAdvisoryLock int64 = 0x53494C4F4F504C47 // "SILOOPLG"

// rowBytes is the size of one row as the size caps add it up. ROW(...) with
// explicit columns forces detoasting.
const rowBytes = `pg_column_size(ROW(
	id, "timestamp", level, component, message,
	request_id, user_id, session_id, playback_session_id,
	client_ip, node_id, attrs
))`

var defaultBucketPolicies = []BucketPolicy{
	{Component: "metadata", Level: "info", RetentionLimit: RetentionLimit{RetentionDays: 1, MaxRows: 100_000, MaxSizeMB: 128}},
	{Component: "scanner", Level: "info", RetentionLimit: RetentionLimit{RetentionDays: 2, MaxRows: 150_000, MaxSizeMB: 192}},
	{Component: "metadata", Level: "warn", RetentionLimit: RetentionLimit{RetentionDays: 7, MaxRows: 250_000, MaxSizeMB: 256}},
	{Component: "scanner", Level: "warn", RetentionLimit: RetentionLimit{RetentionDays: 7, MaxRows: 250_000, MaxSizeMB: 256}},
}

type SettingsStore interface {
	Get(ctx context.Context, key string) (string, error)
	Set(ctx context.Context, key, value string) error
}

type PartitionManager interface {
	EnsureFuturePartitions(ctx context.Context) error
	DropExpiredPartitions(ctx context.Context, cutoff time.Time) ([]string, error)
	DeleteExpiredRowsFromDefault(ctx context.Context, cutoff time.Time) (int64, error)
	ReplaceIndexes(ctx context.Context, indexes []partman.IndexReplacement) error
}

type RetentionLimit struct {
	RetentionDays int   `json:"retention_days,omitempty"`
	MaxRows       int64 `json:"max_rows,omitempty"`
	MaxSizeMB     int64 `json:"max_size_mb,omitempty"`
}

type BucketPolicy struct {
	Component string `json:"component"`
	Level     string `json:"level"`
	RetentionLimit
}

type RetentionPolicy struct {
	Global  RetentionLimit `json:"global"`
	Buckets []BucketPolicy `json:"buckets"`
}

func SeedDefaults(ctx context.Context, store SettingsStore) error {
	bucketDefaults, err := json.Marshal(defaultBucketPolicies)
	if err != nil {
		return fmt.Errorf("marshal opslog bucket defaults: %w", err)
	}

	defaults := map[string]string{
		keyEnabled:         defaultEnabled,
		keyCaptureLevel:    defaultCaptureLevel,
		keyRetentionDays:   defaultRetentionStr,
		keyCleanupInterval: defaultCleanupIntervalStr,
		keyMaxRows:         defaultMaxRowsStr,
		keyMaxSizeMB:       defaultMaxSizeMBStr,
		keyBucketPolicies:  string(bucketDefaults),
	}
	for key, value := range defaults {
		existing, err := store.Get(ctx, key)
		if err != nil {
			return fmt.Errorf("seed opslog defaults for %s: %w", key, err)
		}
		if existing != "" {
			continue
		}
		if err := store.Set(ctx, key, value); err != nil {
			return fmt.Errorf("seed opslog default %s: %w", key, err)
		}
	}
	return nil
}

func DefaultRetentionPolicy() RetentionPolicy {
	return RetentionPolicy{
		Global: RetentionLimit{
			RetentionDays: defaultRetention,
			MaxRows:       defaultMaxRows,
			MaxSizeMB:     defaultMaxSizeMB,
		},
		Buckets: append([]BucketPolicy(nil), defaultBucketPolicies...),
	}
}

func LoadRetentionPolicy(ctx context.Context, store SettingsStore) (RetentionPolicy, error) {
	policy := DefaultRetentionPolicy()

	if raw, err := store.Get(ctx, keyRetentionDays); err == nil && raw != "" {
		if days := parseInt(raw); days > 0 {
			policy.Global.RetentionDays = days
		}
	}
	if raw, err := store.Get(ctx, keyMaxRows); err == nil && raw != "" {
		if rows := parseInt64(raw); rows > 0 {
			policy.Global.MaxRows = rows
		}
	}
	if raw, err := store.Get(ctx, keyMaxSizeMB); err == nil && raw != "" {
		if sizeMB := parseInt64(raw); sizeMB > 0 {
			policy.Global.MaxSizeMB = sizeMB
		}
	}

	rawBuckets, err := store.Get(ctx, keyBucketPolicies)
	if err != nil || strings.TrimSpace(rawBuckets) == "" {
		return policy, nil //nolint:nilerr // like the global limits above, an unreadable bucket list keeps the defaults
	}

	var buckets []BucketPolicy
	if err := json.Unmarshal([]byte(rawBuckets), &buckets); err != nil {
		return policy, fmt.Errorf("decode %s: %w", keyBucketPolicies, err)
	}

	normalized := make([]BucketPolicy, 0, len(buckets))
	for _, bucket := range buckets {
		component := strings.TrimSpace(bucket.Component)
		level := strings.ToLower(strings.TrimSpace(bucket.Level))
		if component == "" || level == "" {
			continue
		}
		bucket.Component = component
		bucket.Level = level
		normalized = append(normalized, bucket)
	}
	policy.Buckets = normalized
	return policy, nil
}

// LoadCleanupInterval returns the configured operational log cleanup interval.
func LoadCleanupInterval(ctx context.Context, store SettingsStore) time.Duration {
	minutes := defaultCleanupInterval
	if store == nil {
		return time.Duration(minutes) * time.Minute
	}
	if raw, err := store.Get(ctx, keyCleanupInterval); err == nil && raw != "" {
		if parsed := parseInt(raw); parsed > 0 {
			// The setting accepts values that overflow a time.Duration. Seven
			// days is also the limit for diagnostics cleanup.
			minutes = min(parsed, 7*24*60)
		}
	}
	return time.Duration(minutes) * time.Minute
}

// CleanupOnce runs a single operational log retention pass and returns the
// number of rows it deleted, not counting rows in dropped partitions. One server
// deletes at a time: when another holds the cleanup lock, or the lock cannot be
// taken, the pass deletes nothing.
func CleanupOnce(ctx context.Context, pool *pgxpool.Pool, store SettingsStore, pm PartitionManager) int64 {
	policy, err := LoadRetentionPolicy(ctx, store)
	if err != nil {
		slog.WarnContext(ctx, "opslog cleanup policy error", "component", "opslog", "error", err)
		policy = DefaultRetentionPolicy()
	}

	if pm != nil {
		if err := pm.EnsureFuturePartitions(ctx); err != nil {
			slog.WarnContext(ctx, "opslog ensure future partitions error", "component", "opslog", "error", err)
		}
	}

	// A pass that measures the whole log while another server is still pruning a
	// bucket counts lines that are about to go, and deletes others to make room
	// for them. The lock sits on a session outside the pool, so the pass still
	// finds a connection when database.max_connections is 1.
	lock, acquired, err := pglock.TryAcquireSession(ctx, pool, cleanupAdvisoryLock)
	if err != nil {
		slog.WarnContext(ctx, "opslog cleanup lock error", "component", "opslog", "error", err)
		return 0
	}
	if !acquired {
		slog.DebugContext(ctx, "opslog cleanup skipped, another server is cleaning the log", "component", "opslog")
		return 0
	}
	defer func() {
		if err := lock.Release(ctx); err != nil {
			slog.WarnContext(ctx, "opslog cleanup unlock error", "component", "opslog", "error", err)
		}
	}()

	totalDeleted := int64(0)
	for _, bucket := range policy.Buckets {
		totalDeleted += pruneByAge(ctx, pool, bucket.RetentionDays, bucket.Component, bucket.Level)
		totalDeleted += pruneByRowCap(ctx, pool, bucket.MaxRows, bucket.Component, bucket.Level)
		totalDeleted += pruneBySizeCap(ctx, pool, bucket.MaxSizeMB, bucket.Component, bucket.Level)
	}
	cutoff := time.Now().UTC().AddDate(0, 0, -policy.Global.RetentionDays)
	if pm != nil {
		partitionCleanupFailed := false
		if dropped, err := pm.DropExpiredPartitions(ctx, cutoff); err != nil {
			slog.WarnContext(ctx, "opslog partition cleanup error", "component", "opslog", "error", err)
			partitionCleanupFailed = true
		} else if len(dropped) > 0 {
			slog.InfoContext(ctx, "opslog dropped expired partitions", "component", "opslog", "partitions", dropped)
		}
		if deleted, err := pm.DeleteExpiredRowsFromDefault(ctx, cutoff); err != nil {
			slog.WarnContext(ctx, "opslog default partition cleanup error", "component", "opslog", "error", err)
			partitionCleanupFailed = true
		} else {
			totalDeleted += deleted
			if deleted > 0 {
				slog.InfoContext(ctx, "opslog default partition cleanup completed", "component", "opslog", "deleted", deleted)
			}
		}
		if partitionCleanupFailed {
			slog.WarnContext(ctx, "opslog partition cleanup degraded, falling back to row deletes", "component", "opslog", "retention_days", policy.Global.RetentionDays)
			totalDeleted += pruneByAgeBefore(ctx, pool, cutoff, "", "")
		}
	} else {
		totalDeleted += pruneByAgeBefore(ctx, pool, cutoff, "", "")
	}
	totalDeleted += pruneWholeLog(ctx, pool, policy.Global.MaxRows, policy.Global.MaxSizeMB)

	if totalDeleted > 0 {
		slog.InfoContext(ctx,
			"opslog cleanup completed", "component", "opslog",
			"deleted", totalDeleted,
			"retention_days", policy.Global.RetentionDays,
			"max_rows", policy.Global.MaxRows,
			"max_size_mb", policy.Global.MaxSizeMB,
		)
	}
	return totalDeleted
}

func pruneByAge(ctx context.Context, pool *pgxpool.Pool, days int, component, level string) int64 {
	if days <= 0 {
		return 0
	}

	return pruneByAgeBefore(ctx, pool, time.Now().UTC().AddDate(0, 0, -days), component, level)
}

func pruneByAgeBefore(ctx context.Context, pool *pgxpool.Pool, cutoff time.Time, component, level string) int64 {
	totalDeleted := int64(0)
	for {
		filters, args, nextArg := scopeFilterArgs(component, level)
		query := fmt.Sprintf(`
			DELETE FROM operational_logs
			WHERE id IN (
				SELECT id
				FROM operational_logs
				WHERE timestamp < $%d%s
				LIMIT $%d
			)
		`, nextArg, filters, nextArg+1)
		args = append(args, cutoff, cleanupBatchSize)

		result, err := pool.Exec(ctx, query, args...)
		if err != nil {
			// target_component/target_level describe the retention-policy scope
			// being pruned; the plain "component" key is reserved for routing
			// the log line itself (see Handler.Handle).
			slog.WarnContext(ctx, "opslog age cleanup error", "component", "opslog", "error", err, "target_component", component, "target_level", level)
			return totalDeleted
		}
		deleted := result.RowsAffected()
		totalDeleted += deleted
		if deleted < int64(cleanupBatchSize) {
			return totalDeleted
		}
	}
}

func pruneByRowCap(ctx context.Context, pool *pgxpool.Pool, maxRows int64, component, level string) int64 {
	if maxRows <= 0 {
		return 0
	}

	// Find the timestamp of the row at position maxRows — everything older
	// is beyond the cap. This single OFFSET query is index-backed and much
	// cheaper than using OFFSET inside every DELETE batch.
	query, args := cutoffQuery(component, level, maxRows)
	var cutoff time.Time
	err := pool.QueryRow(ctx, query, args...).Scan(&cutoff)
	if err != nil {
		// No row at offset = fewer than maxRows rows, nothing to prune. Any
		// other error skips this pass's cap, so say so.
		if !errors.Is(err, pgx.ErrNoRows) {
			slog.WarnContext(ctx, "opslog row-cap cutoff error", "component", "opslog", "error", err, "target_component", component, "target_level", level)
		}
		return 0
	}

	filters, filterArgs, _ := scopeFilterArgs(component, level)
	totalDeleted, err := deleteThrough(ctx, pool, cutoff, filters, filterArgs...)
	if err != nil {
		slog.WarnContext(ctx, "opslog row-cap cleanup error", "component", "opslog", "error", err, "target_component", component, "target_level", level)
	}
	return totalDeleted
}

// pruneBySizeCap deletes the oldest rows of a bucket until the rest fit in
// maxSizeMB. It adds up the size of every row, so a bucket that fits loses
// nothing.
func pruneBySizeCap(ctx context.Context, pool *pgxpool.Pool, maxSizeMB int64, component, level string) int64 {
	if maxSizeMB <= 0 {
		return 0
	}

	query, args := sizeCutoffQuery(component, level, sizeLimitBytes(maxSizeMB))
	var cutoff time.Time
	if err := pool.QueryRow(ctx, query, args...).Scan(&cutoff); err != nil {
		// No row = the bucket fits.
		if !errors.Is(err, pgx.ErrNoRows) {
			slog.WarnContext(ctx, "opslog size-cap cutoff error", "component", "opslog", "error", err, "target_component", component, "target_level", level)
		}
		return 0
	}

	filters, filterArgs, _ := scopeFilterArgs(component, level)
	totalDeleted, err := deleteThrough(ctx, pool, cutoff, filters, filterArgs...)
	if err != nil {
		slog.WarnContext(ctx, "opslog size-cap cleanup error", "component", "opslog", "error", err, "target_component", component, "target_level", level)
	}
	return totalDeleted
}

// sizeLimitBytes converts a size limit to bytes. A limit whose byte count does
// not fit in an int64 is one no log reaches.
func sizeLimitBytes(maxSizeMB int64) int64 {
	if maxSizeMB > math.MaxInt64/(1024*1024) {
		return math.MaxInt64
	}
	return maxSizeMB * 1024 * 1024
}

// sizeCutoffQuery returns the statement that selects the timestamp through
// which the oldest rows of a bucket must go to bring the rest within maxBytes,
// and its arguments. It returns no row when the rows already fit.
//
// It is one statement so that the total and the rows added up come from one
// snapshot: rows deleted between two reads, by a server on an earlier version
// that takes no cleanup lock, would be counted against the excess twice. The
// total reads every row in the bucket. The oldest rows are then added up only
// as far as the excess.
func sizeCutoffQuery(component, level string, maxBytes int64) (string, []any) {
	filters, args, nextArg := scopeFilterArgs(component, level)
	args = append(args, maxBytes)
	return fmt.Sprintf(`
		SELECT cut."timestamp"
		FROM (
			SELECT COALESCE(SUM(%[1]s), 0) - $%[3]d AS excess
			FROM operational_logs
			WHERE 1=1%[2]s
		) total
		CROSS JOIN LATERAL (
			SELECT "timestamp"
			FROM (
				SELECT "timestamp", SUM(%[1]s) OVER (ORDER BY "timestamp") AS bytes
				FROM operational_logs
				WHERE 1=1%[2]s
			) running
			WHERE bytes >= total.excess
			ORDER BY "timestamp"
			LIMIT 1
		) cut
		WHERE total.excess > 0`, rowBytes, filters, nextArg), args
}

// logScopes split the whole log for its row and size caps. The caps empty them in
// this order, oldest lines first: apiv2 info lines, then other debug and info
// lines, then warnings, errors and every auth line. No row is in two of them.
// Nearly all apiv2 info lines are v2 requests, failed ones included. The api and
// jellycompat request lines are in the second scope.
var logScopes = [...]string{
	`component = 'apiv2' AND level = 'info'`,
	`level IN ('debug', 'info') AND component <> 'auth' AND NOT (component = 'apiv2' AND level = 'info')`,
	`level NOT IN ('debug', 'info') OR component = 'auth'`,
}

// scopeCutoff is one delete of a planned prune: the rows of scope at or before
// through.
type scopeCutoff struct {
	scope   string
	through time.Time
}

// pruneWholeLog brings the whole log back within its row and size caps, in the
// order of logScopes. It returns the number of rows it deleted.
//
// A server on an earlier version takes no cleanup lock and can delete while this
// runs. Both excesses and every cutoff therefore come from one snapshot, so that
// they count the same rows. Each delete is bounded by a cutoff rather than a
// number of rows, so that a row the other server already deleted is not replaced
// by another. Together the two can still delete more than the excess: that
// server deletes the oldest rows of any kind, not the ones chosen here.
func pruneWholeLog(ctx context.Context, pool *pgxpool.Pool, maxRows, maxSizeMB int64) int64 {
	plan, err := planPrune(ctx, pool, maxRows, sizeLimitBytes(maxSizeMB))
	if err != nil {
		slog.WarnContext(ctx, "opslog cap cutoff error", "component", "opslog", "error", err)
		return 0
	}
	totalDeleted := int64(0)
	for _, step := range plan {
		deleted, err := deleteThrough(ctx, pool, step.through, " AND ("+step.scope+")")
		totalDeleted += deleted
		if err != nil {
			// Stop: a later scope goes only after this one.
			slog.WarnContext(ctx, "opslog cap cleanup error", "component", "opslog", "error", err)
			return totalDeleted
		}
	}
	return totalDeleted
}

// planPrune returns the deletes that bring the whole log within both caps, in
// order. Every scope but the last one it names goes whole. When the log is
// within both caps, it reads the totals and returns no deletes.
func planPrune(ctx context.Context, pool *pgxpool.Pool, maxRows, maxBytes int64) ([]scopeCutoff, error) {
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	type scopeTotal struct {
		rows, bytes int64
		newest      time.Time
	}
	var totals [len(logScopes)]scopeTotal
	excessRows, excessBytes := -maxRows, -maxBytes
	rows, err := tx.Query(ctx, fmt.Sprintf(`
		SELECT CASE WHEN %s THEN 0 WHEN %s THEN 1 ELSE 2 END AS scope,
			COUNT(*), SUM(%s), MAX("timestamp")
		FROM operational_logs
		GROUP BY scope`, logScopes[0], logScopes[1], rowBytes))
	if err != nil {
		return nil, fmt.Errorf("measure the log: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var i int
		var total scopeTotal
		if err := rows.Scan(&i, &total.rows, &total.bytes, &total.newest); err != nil {
			return nil, fmt.Errorf("measure the log: %w", err)
		}
		totals[i] = total
		excessRows += total.rows
		excessBytes += total.bytes
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("measure the log: %w", err)
	}

	var plan []scopeCutoff
	for i, scope := range logScopes {
		if excessRows <= 0 && excessBytes <= 0 {
			break
		}
		total := totals[i]
		if total.rows == 0 {
			continue
		}
		if total.rows <= excessRows || total.bytes <= excessBytes {
			plan = append(plan, scopeCutoff{scope: scope, through: total.newest})
			excessRows -= total.rows
			excessBytes -= total.bytes
			continue
		}
		// The oldest rows of this scope cover what is left of both excesses.
		var through time.Time
		if err := tx.QueryRow(ctx, fmt.Sprintf(`
			SELECT "timestamp" FROM (
				SELECT "timestamp", COUNT(*) OVER oldest AS lines, SUM(%s) OVER oldest AS bytes
				FROM operational_logs
				WHERE %s
				WINDOW oldest AS (ORDER BY "timestamp")
			) running
			WHERE lines >= $1 AND bytes >= $2
			ORDER BY "timestamp"
			LIMIT 1`, rowBytes, scope), excessRows, excessBytes).Scan(&through); err != nil {
			return nil, fmt.Errorf("find cutoff for %s: %w", scope, err)
		}
		return append(plan, scopeCutoff{scope: scope, through: through}), nil
	}
	return plan, nil
}

// deleteThrough deletes, in batches, the rows at or before cutoff that match
// filters, whose placeholders take args. Rows sharing the cutoff timestamp all
// go, so a cap may remove slightly more than it asks, which is acceptable for
// cleanup. When it returns no error, no row that matched when it was called is
// left. On an error it reports what earlier batches deleted.
//
// It stops after a batch that found fewer rows than a batch holds, not one that
// deleted fewer. A server on an earlier version, which takes no cleanup lock,
// may delete the same rows first: the DELETE then waits for that server and
// counts none of them, while more rows remain.
//
// The batch's ids are passed as an array, which lets PostgreSQL search each
// partition by its primary key rather than join the batch against the whole
// table. The outer timestamp bound lets it skip partitions newer than the
// cutoff and changes nothing about which rows go.
func deleteThrough(ctx context.Context, pool *pgxpool.Pool, cutoff time.Time, filters string, args ...any) (int64, error) {
	next := len(args) + 1
	query := fmt.Sprintf(`
		WITH batch AS (
			SELECT id FROM operational_logs
			WHERE "timestamp" <= $%[1]d%[2]s
			LIMIT $%[3]d
		), gone AS (
			DELETE FROM operational_logs
			WHERE "timestamp" <= $%[1]d AND id = ANY (ARRAY(SELECT id FROM batch))
			RETURNING 1
		)
		SELECT (SELECT COUNT(*) FROM batch), (SELECT COUNT(*) FROM gone)`, next, filters, next+1)
	args = append(args, cutoff, cleanupBatchSize)
	totalDeleted := int64(0)
	for {
		var found, deleted int64
		if err := pool.QueryRow(ctx, query, args...).Scan(&found, &deleted); err != nil {
			return totalDeleted, err
		}
		totalDeleted += deleted
		if found < int64(cleanupBatchSize) {
			return totalDeleted, nil
		}
	}
}

// cutoffQuery returns the statement that selects the timestamp of the row at
// position offset (zero-based, newest first) among the rows of one bucket, and
// its arguments.
//
// The order is by timestamp alone. The timestamp at position n of the
// descending timestamps does not depend on how ties are ordered, and the
// delete removes every row at or before it, so id cannot change the result.
// Adding id back forces a sort that the bucket index cannot serve.
func cutoffQuery(component, level string, offset int64) (string, []any) {
	filters, args, nextArg := scopeFilterArgs(component, level)
	args = append(args, offset)
	return fmt.Sprintf(`
		SELECT "timestamp" FROM operational_logs
		WHERE 1=1%s
		ORDER BY "timestamp" DESC
		OFFSET $%d LIMIT 1`, filters, nextArg), args
}

func scopeFilterArgs(component, level string) (string, []any, int) {
	filters := ""
	args := make([]any, 0, 2)
	nextArg := 1
	if component != "" {
		filters += fmt.Sprintf(" AND component = $%d", nextArg)
		args = append(args, component)
		nextArg++
	}
	if level != "" {
		filters += fmt.Sprintf(" AND level = $%d", nextArg)
		args = append(args, strings.ToLower(level))
		nextArg++
	}
	return filters, args, nextArg
}

func parseInt(s string) int {
	var v int
	fmt.Sscanf(s, "%d", &v)
	return v
}

func parseInt64(s string) int64 {
	var v int64
	fmt.Sscanf(s, "%d", &v)
	return v
}
