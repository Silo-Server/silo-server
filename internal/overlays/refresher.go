package overlays

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	// MaxClusterConcurrentRefreshes caps simultaneous rule materializations
	// across every API replica using transaction-scoped advisory slot locks.
	MaxClusterConcurrentRefreshes = 2

	refreshSlotLockNS    int32 = 0x53494c52 // "SILR"
	refreshOverlayLockNS int32 = 0x53494c4f // "SILO"

	refreshStatementTimeout = 60 * time.Second
	refreshPollInterval     = 15 * time.Second
	refreshPeriodicInterval = time.Hour
	scanDebounceDelay       = 10 * time.Second
	scanMaxRetryDelay       = 5 * time.Minute
	maxStoredErrorLength    = 240
)

type dueRuleOverlay struct {
	overlayID       int64
	slug            string
	labelMode       string
	queryDefinition json.RawMessage
	generation      int64
}

// RuleRefresher materializes source='rule' custom overlays asynchronously
// across horizontally scaled API replicas using transaction-scoped PostgreSQL
// advisory locks and generation fencing.
type RuleRefresher struct {
	pool     *pgxpool.Pool
	compiler RuleCompiler
	store    *CustomStore

	scanMu      sync.Mutex
	pendingLibs map[int]struct{}
	scanSignal  chan struct{}
}

// NewRuleRefresher creates a RuleRefresher backed by store's pool and compiler.
func NewRuleRefresher(store *CustomStore) *RuleRefresher {
	if store == nil {
		return nil
	}
	return &RuleRefresher{
		pool:        store.pool,
		compiler:    store.compiler,
		store:       store,
		pendingLibs: map[int]struct{}{},
		scanSignal:  make(chan struct{}, 1),
	}
}

// LibraryChanged queues libraryID for debounced invalidation of affected rule overlays.
func (r *RuleRefresher) LibraryChanged(libraryID int) {
	if r == nil || libraryID <= 0 {
		return
	}
	r.scanMu.Lock()
	r.pendingLibs[libraryID] = struct{}{}
	r.scanMu.Unlock()
	select {
	case r.scanSignal <- struct{}{}:
	default:
	}
}

func (r *RuleRefresher) takePendingLibs() []int {
	r.scanMu.Lock()
	defer r.scanMu.Unlock()
	if len(r.pendingLibs) == 0 {
		return nil
	}
	libs := make([]int, 0, len(r.pendingLibs))
	for id := range r.pendingLibs {
		libs = append(libs, id)
	}
	clear(r.pendingLibs)
	return libs
}

func (r *RuleRefresher) requeueLibs(libs []int) {
	r.scanMu.Lock()
	for _, id := range libs {
		r.pendingLibs[id] = struct{}{}
	}
	r.scanMu.Unlock()
}

// Run loops until ctx is canceled, draining dirty rule overlays, debouncing
// library scan invalidations with retry on transient DB errors, and hourly
// re-marking relative-time rules (in_last / not_in_last) and rules no one has
// refreshed for a day.
func (r *RuleRefresher) Run(ctx context.Context) {
	if r == nil || r.pool == nil || r.compiler == nil {
		return
	}
	pollTicker := time.NewTicker(refreshPollInterval)
	periodicTicker := time.NewTicker(refreshPeriodicInterval)
	defer pollTicker.Stop()
	defer periodicTicker.Stop()

	var scanTimer *time.Timer
	var scanC <-chan time.Time
	var scanRetry time.Duration
	armScanTimer := func(d time.Duration) {
		if scanTimer == nil {
			scanTimer = time.NewTimer(d)
			scanC = scanTimer.C
		} else if scanC == nil {
			scanTimer.Reset(d)
			scanC = scanTimer.C
		}
	}
	defer func() {
		if scanTimer != nil {
			scanTimer.Stop()
		}
	}()

	r.markPeriodicRules(ctx)
	r.DrainOnce(ctx)

	for {
		select {
		case <-ctx.Done():
			return
		case <-r.store.wakeCh:
			r.DrainOnce(ctx)
		case <-pollTicker.C:
			r.DrainOnce(ctx)
		case <-r.scanSignal:
			armScanTimer(scanDebounceDelay)
		case <-scanC:
			scanC = nil
			libs := r.takePendingLibs()
			if len(libs) == 0 {
				continue
			}
			markCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			n, err := r.markDirtyForLibraries(markCtx, libs)
			cancel()
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				slog.WarnContext(ctx, "marking custom rule overlays dirty after scan failed", "component", "overlays", "error", err)
				r.requeueLibs(libs)
				scanRetry = min(max(2*scanRetry, scanDebounceDelay), scanMaxRetryDelay)
				armScanTimer(scanRetry)
				continue
			}
			scanRetry = 0
			if n > 0 {
				r.DrainOnce(ctx)
			}
		case <-periodicTicker.C:
			if r.markPeriodicRules(ctx) > 0 {
				r.DrainOnce(ctx)
			}
		}
	}
}

// markPeriodicRules marks relative-time rules and stale rules dirty and
// returns how many it marked. Failures are logged; the next tick retries.
func (r *RuleRefresher) markPeriodicRules(ctx context.Context) int {
	marked := 0
	if n, err := r.markDirtyRelativeTimeRules(ctx); err != nil {
		slog.WarnContext(ctx, "marking relative-time custom overlays failed", "component", "overlays", "error", err)
	} else {
		marked += n
	}
	if n, err := r.markDirtyStaleRules(ctx); err != nil {
		slog.WarnContext(ctx, "marking stale custom overlays failed", "component", "overlays", "error", err)
	} else {
		marked += n
	}
	return marked
}

// DrainOnce refreshes due rule overlays until none are runnable (or ctx ends).
func (r *RuleRefresher) DrainOnce(ctx context.Context) int {
	processed := 0
	for ctx.Err() == nil {
		didWork, err := r.refreshNext(ctx)
		if err != nil {
			slog.WarnContext(ctx, "custom overlay rule refresh failed", "component", "overlays", "error", err)
			return processed
		}
		if !didWork {
			return processed
		}
		processed++
	}
	return processed
}

func (r *RuleRefresher) refreshNext(ctx context.Context) (bool, error) {
	runCtx, cancel := context.WithTimeout(ctx, refreshStatementTimeout+5*time.Second)
	defer cancel()

	tx, err := r.pool.Begin(runCtx)
	if err != nil {
		return false, fmt.Errorf("beginning rule refresh tx: %w", err)
	}
	defer func() { _ = tx.Rollback(runCtx) }()

	if acquired, err := acquireRefreshSlotTx(runCtx, tx); err != nil || !acquired {
		return false, err
	}
	due, ok, err := pickLockedDueRuleTx(runCtx, tx)
	if err != nil || !ok {
		return false, err
	}

	// Read disabled libraries inside the transaction so transient DB errors go
	// through retryable backoff instead of permanently completing the generation.
	disabledLibs, err := loadDisabledLibrariesTx(runCtx, tx)
	if err != nil {
		_ = tx.Rollback(runCtx)
		r.recordFailure(ctx, due, err)
		return true, nil
	}

	ordered := due.labelMode == LabelModeRank
	maxCap := MaxRuleMatches
	if ordered {
		maxCap = MaxRankedRuleMatches
	}
	matchSQL, matchArgs, err := r.compiler.MatchSQL(due.queryDefinition, ordered, maxCap+1, disabledLibs)
	if err != nil {
		_ = tx.Rollback(runCtx)
		r.recordPermanentError(ctx, due, LastErrorInvalidRule, "rule definition is invalid: "+err.Error())
		return true, nil
	}

	matched, err := evaluateRuleMatchesTx(runCtx, tx, matchSQL, matchArgs)
	if err != nil {
		_ = tx.Rollback(runCtx)
		r.recordFailure(ctx, due, err)
		return true, nil
	}
	if matched > maxCap {
		// Preserve the last valid membership and published definition on overflow.
		_ = tx.Rollback(runCtx)
		r.recordPermanentError(ctx, due, LastErrorMatchCapExceeded, fmt.Sprintf("matched more than %d titles; narrow the rules or add a limit", maxCap))
		return true, nil
	}

	published, err := publishRuleMatchesTx(runCtx, tx, due, matched)
	if err != nil {
		_ = tx.Rollback(runCtx)
		r.recordFailure(ctx, due, err)
		return true, nil
	}
	if !published {
		return true, nil
	}
	if err := tx.Commit(runCtx); err != nil {
		r.recordFailure(ctx, due, fmt.Errorf("committing rule overlay refresh: %w", err))
		return true, nil
	}
	r.store.invalidateCache()
	return true, nil
}

func acquireRefreshSlotTx(ctx context.Context, tx pgx.Tx) (bool, error) {
	for slot := range MaxClusterConcurrentRefreshes {
		var ok bool
		if err := tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock($1::int, $2::int)`, refreshSlotLockNS, slot).Scan(&ok); err != nil {
			return false, fmt.Errorf("acquiring refresh slot: %w", err)
		}
		if ok {
			return true, nil
		}
	}
	return false, nil
}

func evaluateRuleMatchesTx(ctx context.Context, tx pgx.Tx, matchSQL string, matchArgs []any) (int, error) {
	if err := stageRuleMatchesTx(ctx, tx, matchSQL, matchArgs); err != nil {
		return 0, err
	}
	var matched int
	if err := tx.QueryRow(ctx, `SELECT count(*)::int FROM _custom_overlay_matches`).Scan(&matched); err != nil {
		return 0, err
	}
	return matched, nil
}

func publishRuleMatchesTx(ctx context.Context, tx pgx.Tx, due dueRuleOverlay, matched int) (bool, error) {
	// Lock the overlay & refresh rows only for the short diff-only publish step.
	var reqGen int64
	err := tx.QueryRow(ctx, `
		SELECT rs.requested_generation
		FROM custom_overlays o
		JOIN custom_overlay_refresh_state rs ON rs.overlay_id = o.id
		WHERE o.id = $1 AND o.source = 'rule'
		FOR UPDATE OF o, rs
	`, due.overlayID).Scan(&reqGen)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil // Deleted or switched away from rule.
	}
	if err != nil {
		return false, fmt.Errorf("locking rule overlay for publish: %w", err)
	}
	if reqGen > due.generation {
		// Superseded during evaluation; rollback releases advisory locks cleanly
		// so the newer generation runs next.
		return false, nil
	}
	count, _, err := syncItemsTx(
		ctx, tx, due.overlayID,
		`(SELECT content_id, NULL::text AS value, rank FROM _custom_overlay_matches) AS d`,
		[]any{due.overlayID},
		true, matched > 0,
	)
	if err != nil {
		return false, err
	}
	if _, err := tx.Exec(ctx, `
		UPDATE custom_overlay_refresh_state
		SET published_generation = GREATEST(published_generation, $2),
		    published_query_definition = $3::jsonb,
		    published_label_mode = $4,
		    refreshed_at = now(),
		    item_count = $5,
		    last_error = '',
		    last_error_code = '',
		    failure_count = 0,
		    next_retry_at = NULL
		WHERE overlay_id = $1
	`, due.overlayID, due.generation, []byte(due.queryDefinition), due.labelMode, count); err != nil {
		return false, fmt.Errorf("finalizing rule overlay refresh state: %w", err)
	}
	return true, nil
}

func pickLockedDueRuleTx(ctx context.Context, tx pgx.Tx) (dueRuleOverlay, bool, error) {
	rows, err := tx.Query(ctx, `
		SELECT o.id, o.slug, o.label_mode, o.query_definition, rs.requested_generation
		FROM custom_overlays o
		JOIN custom_overlay_refresh_state rs ON rs.overlay_id = o.id
		WHERE o.source = 'rule'
		  AND rs.requested_generation > rs.published_generation
		  AND (rs.next_retry_at IS NULL OR rs.next_retry_at <= now())
		ORDER BY rs.refresh_requested_at ASC, rs.overlay_id ASC
	`)
	if err != nil {
		return dueRuleOverlay{}, false, fmt.Errorf("listing due rule overlays: %w", err)
	}
	var candidates []dueRuleOverlay
	for rows.Next() {
		var c dueRuleOverlay
		if err := rows.Scan(&c.overlayID, &c.slug, &c.labelMode, &c.queryDefinition, &c.generation); err != nil {
			rows.Close()
			return dueRuleOverlay{}, false, fmt.Errorf("scanning due rule overlay: %w", err)
		}
		candidates = append(candidates, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return dueRuleOverlay{}, false, err
	}
	for _, c := range candidates {
		var locked bool
		if err := tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock($1::int, $2::int)`, refreshOverlayLockNS, int32(c.overlayID&0x7fffffff)).Scan(&locked); err != nil {
			return dueRuleOverlay{}, false, fmt.Errorf("locking due rule overlay: %w", err)
		}
		if locked {
			return c, true, nil
		}
	}
	return dueRuleOverlay{}, false, nil
}

func loadDisabledLibrariesTx(ctx context.Context, tx pgx.Tx) ([]int, error) {
	rows, err := tx.Query(ctx, `SELECT id FROM media_folders WHERE NOT COALESCE(enabled, true)`)
	if err != nil {
		return nil, fmt.Errorf("loading disabled libraries: %w", err)
	}
	defer rows.Close()
	var disabled []int
	for rows.Next() {
		var id int
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scanning disabled library id: %w", err)
		}
		disabled = append(disabled, id)
	}
	return disabled, rows.Err()
}

func stageRuleMatchesTx(ctx context.Context, tx pgx.Tx, matchSQL string, matchArgs []any) error {
	if _, err := tx.Exec(ctx, fmt.Sprintf("SET LOCAL statement_timeout = '%dms'", refreshStatementTimeout.Milliseconds())); err != nil {
		return fmt.Errorf("setting statement timeout: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		CREATE TEMP TABLE _custom_overlay_matches (
			content_id text COLLATE "C" PRIMARY KEY,
			rank       integer NULL
		) ON COMMIT DROP
	`); err != nil {
		return fmt.Errorf("creating match staging table: %w", err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO _custom_overlay_matches (content_id, rank) `+matchSQL+` ON CONFLICT (content_id) DO NOTHING`, matchArgs...); err != nil {
		return fmt.Errorf("evaluating rule overlay: %w", err)
	}
	return nil
}

func (r *RuleRefresher) recordPermanentError(ctx context.Context, due dueRuleOverlay, code, message string) {
	if ctx.Err() != nil {
		return
	}
	failCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if _, err := r.pool.Exec(failCtx, `
		UPDATE custom_overlay_refresh_state
		SET published_generation = GREATEST(published_generation, $2),
		    last_error = $3,
		    last_error_code = $4,
		    failure_count = 0,
		    next_retry_at = NULL
		WHERE overlay_id = $1 AND requested_generation = $2 AND published_generation < $2
	`, due.overlayID, due.generation, truncateError(message), code); err != nil {
		slog.WarnContext(failCtx, "recording permanent rule overlay error failed", "component", "overlays", "slug", due.slug, "error", err)
	}
}

func (r *RuleRefresher) recordFailure(ctx context.Context, due dueRuleOverlay, runErr error) {
	if ctx.Err() != nil {
		return
	}
	failCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if _, err := r.pool.Exec(failCtx, `
		UPDATE custom_overlay_refresh_state
		SET last_error = $3,
		    last_error_code = $4,
		    failure_count = failure_count + 1,
		    next_retry_at = now() + LEAST(interval '15 seconds' * power(2, LEAST(failure_count, 6)), interval '30 minutes')
		WHERE overlay_id = $1 AND requested_generation = $2 AND published_generation < $2
	`, due.overlayID, due.generation, truncateError(runErr.Error()), LastErrorRefreshFailed); err != nil {
		slog.WarnContext(failCtx, "recording rule overlay refresh failure failed", "component", "overlays", "slug", due.slug, "error", err)
	}
}

// markDirtyForLibraries marks affected rules dirty even when a refresh is
// pending, because one already running may have read the catalog before the
// change.
func (r *RuleRefresher) markDirtyForLibraries(ctx context.Context, libraryIDs []int) (int, error) {
	return r.markMatchingRulesDirty(ctx, `SELECT id, query_definition FROM custom_overlays WHERE source = 'rule'`, false, func(meta RuleMeta) bool {
		if len(meta.LibraryIDs) == 0 {
			return true
		}
		for _, id := range libraryIDs {
			if slices.Contains(meta.LibraryIDs, id) {
				return true
			}
		}
		return false
	})
}

func (r *RuleRefresher) markDirtyRelativeTimeRules(ctx context.Context) (int, error) {
	// Skip overlays refreshed within the last 55 minutes so multi-replica hourly
	// ticks do not trigger duplicate refreshes.
	return r.markMatchingRulesDirty(ctx, `
		SELECT o.id, o.query_definition
		FROM custom_overlays o
		LEFT JOIN custom_overlay_refresh_state rs ON rs.overlay_id = o.id
		WHERE o.source = 'rule'
		  AND (rs.refreshed_at IS NULL OR rs.refreshed_at < now() - interval '55 minutes')
	`, true, func(meta RuleMeta) bool { return meta.HasRelativeTime })
}

// markDirtyStaleRules marks every rule overlay that no one has asked to
// refresh for a day, and any without refresh state. Library invalidations live
// in memory on the node that published them, and metadata enrichment and
// manual edits publish none, so this bounds how long a rule's membership can
// lag the catalog. A rule overlay always gets a refresh-state row when it is
// created, so a missing row means it was lost and is due.
func (r *RuleRefresher) markDirtyStaleRules(ctx context.Context) (int, error) {
	return r.markMatchingRulesDirty(ctx, `
		SELECT o.id, o.query_definition
		FROM custom_overlays o
		LEFT JOIN custom_overlay_refresh_state rs ON rs.overlay_id = o.id
		WHERE o.source = 'rule'
		  AND (rs.overlay_id IS NULL OR rs.refresh_requested_at < now() - interval '24 hours')
	`, true, func(RuleMeta) bool { return true })
}

// markMatchingRulesDirty marks the rules query lists whose metadata match
// accepts. With idleOnly it skips any rule whose refresh is already pending.
func (r *RuleRefresher) markMatchingRulesDirty(ctx context.Context, query string, idleOnly bool, match func(RuleMeta) bool) (int, error) {
	rows, err := r.pool.Query(ctx, query)
	if err != nil {
		return 0, fmt.Errorf("listing rule overlays: %w", err)
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		var raw []byte
		if err := rows.Scan(&id, &raw); err != nil {
			return 0, fmt.Errorf("scanning rule overlay: %w", err)
		}
		if _, meta, err := r.compiler.NormalizeRule(json.RawMessage(raw)); err == nil && match(meta) {
			ids = append(ids, id)
		}
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	if idleOnly {
		return markIdleRulesDirty(ctx, r.pool, ids)
	}
	if err := markRulesDirty(ctx, r.pool, ids); err != nil {
		return 0, err
	}
	return len(ids), nil
}

func truncateError(msg string) string {
	msg = strings.ToValidUTF8(strings.TrimSpace(msg), "")
	runes := []rune(msg)
	if len(runes) <= maxStoredErrorLength {
		return msg
	}
	return string(runes[:maxStoredErrorLength])
}
