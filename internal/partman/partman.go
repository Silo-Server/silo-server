package partman

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/pace"
)

// pgCheckViolation is the SQLSTATE Postgres returns when CREATE … PARTITION OF
// (or ATTACH PARTITION) would move rows out of the default partition — i.e. the
// default partition already holds a row that belongs in the new partition's
// range. Hit in production during the Continuum-to-Silo Postgres migration.
const pgCheckViolation = "23514"

// pgLockNotAvailable is the SQLSTATE Postgres returns when lock_timeout ends a
// lock wait.
const pgLockNotAvailable = "55P03"

// ErrPartitionBusy reports that creating or dropping a partition gave up
// waiting for a lock another session held on the table. The next scheduled run
// retries it.
var ErrPartitionBusy = errors.New("partitioned table busy")

const deleteBatchSize = 10000

// partitionLockTimeout bounds each lock wait when creating or dropping a
// partition. Both take ACCESS EXCLUSIVE on the parent and on the default
// partition. A drop also takes it on the partition itself, and a create takes
// SHARE ROW EXCLUSIVE on the tables the parent's foreign keys reference. Every
// later query on the parent queues behind them, so one long reader or writer,
// such as pg_dump, would otherwise stall all traffic to the table until it
// finished.
const partitionLockTimeout = 5 * time.Second

// maintenanceLockTimeout bounds the wait for vacuums and index builds in
// waitForMaintenance. PostgreSQL cancels an autovacuum for a session that has
// waited deadlock_timeout, one second by default, so a shorter wait, or
// NOWAIT, never gets past one.
const maintenanceLockTimeout = 2 * time.Second

var partitionBoundsRE = regexp.MustCompile(`FROM \('([^']+)'\) TO \('([^']+)'\)`)

type Granularity int

const (
	Daily Granularity = iota + 1
	Weekly
)

type Manager struct {
	pool        *pgxpool.Pool
	table       string
	granularity Granularity
	createAhead int
	lockWait    time.Duration
}

func NewManager(pool *pgxpool.Pool, table string, granularity Granularity, createAhead int) *Manager {
	return &Manager{
		pool:        pool,
		table:       table,
		granularity: granularity,
		createAhead: createAhead,
		lockWait:    partitionLockTimeout,
	}
}

// KeepAhead runs EnsureFuturePartitions every interval until ctx ends. A create
// gives up when the table is busy, and the cleanup that would retry it may run
// only once a day or have no schedule. A backup overlapping every such run would
// otherwise keep the next partition from ever being created.
func (m *Manager) KeepAhead(ctx context.Context, interval time.Duration) {
	ticker := pace.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := m.EnsureFuturePartitions(ctx); err != nil && ctx.Err() == nil {
				slog.WarnContext(ctx, "create upcoming log partitions", "component", "partman", "table", m.table, "error", err)
			}
		}
	}
}

// EnsureFuturePartitions creates the current period's partition and the next
// createAhead ones where they are missing. It returns ErrPartitionBusy when
// another session holds a lock on the table for too long, and stops there: the
// remaining creates need the same parent lock and would stall the table again.
// Until a later call creates the partition, its rows go to the default one.
func (m *Manager) EnsureFuturePartitions(ctx context.Context) error {
	if m == nil {
		return nil
	}

	start := m.granularity.truncate(time.Now().UTC())
	for i := 0; i <= m.createAhead; i++ {
		lower := m.granularity.addPeriods(start, i)
		upper := m.granularity.next(lower)
		name := m.partitionName(lower)
		err := m.createPartition(ctx, name, lower, upper)
		if err == nil {
			continue
		}

		// The create fails with a check_violation only when the default
		// partition already holds rows that belong in this partition's range.
		// Rather than treating that as fatal (the crash-loop in the incident),
		// drain those rows out of default and attach the partition so the rows
		// land where they belong. Any other error is genuine and propagates.
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != pgCheckViolation {
			return fmt.Errorf("create partition %s: %w", name, err)
		}
		if healErr := m.healDefaultConflict(ctx, name, lower, upper); healErr != nil {
			return fmt.Errorf("create partition %s: heal default conflict: %w", name, healErr)
		}
	}

	return nil
}

// createPartition creates one partition unless it already exists, which it
// checks without taking a lock.
func (m *Manager) createPartition(ctx context.Context, name string, lower, upper time.Time) error {
	if exists, err := partitionExists(ctx, m.pool, name); err != nil || exists {
		return err
	}
	tx, err := m.beginWithLockTimeout(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if err := m.waitForDefaultMaintenance(ctx, tx); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, fmt.Sprintf(
		`CREATE TABLE IF NOT EXISTS public.%s PARTITION OF public.%s FOR VALUES FROM (%s) TO (%s)`,
		quoteIdent(name),
		quoteIdent(m.table),
		quoteLiteralTimestamp(lower),
		quoteLiteralTimestamp(upper),
	)); err != nil {
		return markBusy(err)
	}
	return tx.Commit(ctx)
}

// healDefaultConflict recovers from the case where CREATE … PARTITION OF failed
// because the default partition holds rows belonging in [lower, upper). It moves
// exactly those rows out of the default partition and attaches a fresh partition
// for the range, preserving every row (including its original id).
//
// The entire operation runs in a single transaction: a standalone table is
// created (without copying the parent's identity, so original ids re-insert
// cleanly), the conflicting rows are moved into it with a DELETE … RETURNING,
// and it is then ATTACHed — Postgres re-scans the now-drained default partition
// and the attach succeeds. If any step fails (including the re-insert), the
// transaction rolls back atomically: the rows return to the default partition
// untouched and no partition is created, so the caller can safely retry later.
// No row is ever destroyed.
func (m *Manager) healDefaultConflict(ctx context.Context, name string, lower, upper time.Time) error {
	defaultTable := m.defaultPartitionName()

	tx, err := m.beginWithLockTimeout(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// Another server may have created the partition between the failed create
	// and this transaction.
	if exists, err := partitionExists(ctx, tx, name); err != nil || exists {
		return err
	}

	if err := m.waitForDefaultMaintenance(ctx, tx); err != nil {
		return err
	}

	// Block concurrent writes for the duration of the heal. The missing
	// partition is the current period, so live writers are actively routing rows
	// into default; a row committed between the drain and the attach would
	// re-trigger the same check violation and roll the whole heal back. Writers
	// have to wait on the parent, before they pick a partition: one that picked
	// default and waited there would fail its partition check after the attach,
	// and the log writers drop a batch that fails that way. Reads of the other
	// partitions continue.
	if _, err := tx.Exec(ctx, fmt.Sprintf(
		`LOCK TABLE ONLY public.%s IN SHARE ROW EXCLUSIVE MODE`,
		quoteIdent(m.table),
	)); err != nil {
		return fmt.Errorf("lock parent: %w", markBusy(err))
	}
	if _, err := tx.Exec(ctx, fmt.Sprintf(
		`LOCK TABLE public.%s IN ACCESS EXCLUSIVE MODE`,
		quoteIdent(defaultTable),
	)); err != nil {
		return fmt.Errorf("lock default partition: %w", markBusy(err))
	}

	// Standalone table matching the parent's columns. INCLUDING DEFAULTS is
	// deliberately the only option: it must NOT copy the parent's identity, so
	// the preserved rows insert with their original ids instead of regenerating.
	if _, err := tx.Exec(ctx, fmt.Sprintf(
		`CREATE TABLE public.%s (LIKE public.%s INCLUDING DEFAULTS)`,
		quoteIdent(name),
		quoteIdent(m.table),
	)); err != nil {
		return fmt.Errorf("create standalone table: %w", markBusy(err))
	}

	// Move the conflicting rows out of default into the standalone table in one
	// statement. RETURNING * preserves parent column order, matching the LIKE.
	if _, err := tx.Exec(ctx, fmt.Sprintf(`
		WITH moved AS (
			DELETE FROM public.%s
			WHERE "timestamp" >= $1 AND "timestamp" < $2
			RETURNING *
		)
		INSERT INTO public.%s SELECT * FROM moved
	`,
		quoteIdent(defaultTable),
		quoteIdent(name),
	), lower.UTC(), upper.UTC()); err != nil {
		return fmt.Errorf("drain default rows: %w", err)
	}

	// Attach. Postgres re-scans the default partition to confirm no row still
	// falls in [lower, upper); the drain above makes that pass.
	if _, err := tx.Exec(ctx, fmt.Sprintf(
		`ALTER TABLE public.%s ATTACH PARTITION public.%s FOR VALUES FROM (%s) TO (%s)`,
		quoteIdent(m.table),
		quoteIdent(name),
		quoteLiteralTimestamp(lower),
		quoteLiteralTimestamp(upper),
	)); err != nil {
		return fmt.Errorf("attach partition: %w", markBusy(err))
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit: %w", err)
	}

	return nil
}

func (m *Manager) DropExpiredPartitions(ctx context.Context, cutoff time.Time) ([]string, error) {
	if m == nil {
		return nil, nil
	}

	type partitionInfo struct {
		name  string
		upper time.Time
	}

	rows, err := m.pool.Query(ctx, `
		SELECT child.relname, pg_get_expr(child.relpartbound, child.oid)
		FROM pg_inherits
		JOIN pg_class parent ON parent.oid = pg_inherits.inhparent
		JOIN pg_class child ON child.oid = pg_inherits.inhrelid
		JOIN pg_namespace ns ON ns.oid = child.relnamespace
		WHERE parent.relname = $1
		  AND ns.nspname = 'public'
	`, m.table)
	if err != nil {
		return nil, fmt.Errorf("query partitions for %s: %w", m.table, err)
	}
	defer rows.Close()

	var partitions []partitionInfo
	for rows.Next() {
		var name string
		var bound string
		if err := rows.Scan(&name, &bound); err != nil {
			return nil, fmt.Errorf("scan partition metadata for %s: %w", m.table, err)
		}
		if strings.Contains(bound, "DEFAULT") {
			continue
		}
		upper, err := parsePartitionUpperBound(bound)
		if err != nil {
			return nil, fmt.Errorf("parse bound for %s: %w", name, err)
		}
		if !upper.After(cutoff.UTC()) {
			partitions = append(partitions, partitionInfo{name: name, upper: upper})
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate partitions for %s: %w", m.table, err)
	}

	sort.Slice(partitions, func(i, j int) bool {
		return partitions[i].upper.Before(partitions[j].upper)
	})

	// A drop that runs out of lock wait returns ErrPartitionBusy. Stop at the
	// first failure: the remaining drops need the same parent lock and would
	// stall the table again. Callers fall back to row deletes, and the next
	// scheduled run retries the drop.
	dropped := make([]string, 0, len(partitions))
	for _, partition := range partitions {
		if err := m.dropPartition(ctx, partition.name); err != nil {
			return dropped, fmt.Errorf("drop partition %s: %w", partition.name, err)
		}
		dropped = append(dropped, partition.name)
	}

	return dropped, nil
}

// dropPartition drops one partition.
func (m *Manager) dropPartition(ctx context.Context, name string) error {
	tx, err := m.beginWithLockTimeout(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if err := m.waitForMaintenance(ctx, tx, "ONLY public."+quoteIdent(name)); err != nil {
		return err
	}
	if err := m.waitForDefaultMaintenance(ctx, tx); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, "DROP TABLE public."+quoteIdent(name)); err != nil {
		return markBusy(err)
	}
	return tx.Commit(ctx)
}

// waitForDefaultMaintenance is waitForMaintenance for the default partition,
// if the table has one. Creating or dropping any partition changes its bounds.
func (m *Manager) waitForDefaultMaintenance(ctx context.Context, tx pgx.Tx) error {
	name := m.defaultPartitionName()
	if exists, err := partitionExists(ctx, tx, name); err != nil || !exists {
		return err
	}
	return m.waitForMaintenance(ctx, tx, "ONLY public."+quoteIdent(name))
}

// waitForMaintenance locks target against vacuums and index builds until the
// transaction ends. Take it before any lock that blocks the table's readers or
// writers: a concurrent index build can hold its partition for as long as the
// oldest transaction in the database runs, and all traffic would queue behind
// a parent lock held during that wait. Waiting here blocks neither. An
// autovacuum in the way is canceled; a build returns ErrPartitionBusy.
func (m *Manager) waitForMaintenance(ctx context.Context, tx pgx.Tx, target string) error {
	if err := setLockTimeout(ctx, tx, min(m.lockWait, maintenanceLockTimeout)); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, "LOCK TABLE "+target+" IN SHARE UPDATE EXCLUSIVE MODE"); err != nil {
		return fmt.Errorf("wait for table maintenance: %w", markBusy(err))
	}
	return setLockTimeout(ctx, tx, m.lockWait)
}

// setLockTimeout bounds each later lock wait of the transaction.
func setLockTimeout(ctx context.Context, tx pgx.Tx, wait time.Duration) error {
	if _, err := tx.Exec(ctx, `SELECT set_config('lock_timeout', $1, true)`, strconv.FormatInt(max(wait.Milliseconds(), 1), 10)); err != nil {
		return fmt.Errorf("set lock timeout: %w", err)
	}
	return nil
}

// partitionExists reports whether a table with the partition's name exists. It
// reads pg_class because to_regclass can miss a table that another session
// committed since this transaction began.
func partitionExists(ctx context.Context, db interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}, name string) (bool, error) {
	var exists bool
	if err := db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_class WHERE relname = $1 AND relnamespace = 'public'::regnamespace)`, name).Scan(&exists); err != nil {
		return false, fmt.Errorf("check partition: %w", err)
	}
	return exists, nil
}

// beginWithLockTimeout starts a transaction that waits at most m.lockWait for
// each lock. The timeout is transaction-local, so it never leaks into the
// pooled session. The transaction holds the table's partition lock, so servers
// that start or retry together take turns; otherwise the loser of a create
// fails because the partition already exists.
func (m *Manager) beginWithLockTimeout(ctx context.Context) (pgx.Tx, error) {
	// Read committed, whatever the database's default: a check after the wait
	// has to see what the previous holder committed.
	tx, err := m.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return nil, fmt.Errorf("begin: %w", err)
	}
	if err := setLockTimeout(ctx, tx, m.lockWait); err != nil {
		_ = tx.Rollback(ctx)
		return nil, err
	}
	if err := m.lockPartitions(ctx, tx); err != nil {
		_ = tx.Rollback(ctx)
		return nil, fmt.Errorf("lock partitions: %w", err)
	}
	return tx, nil
}

// lockPartitions takes the table's partition lock for the transaction. It polls
// because a blocked query holds a snapshot, which can deadlock a concurrent
// index build; see ensureIndex. The simple protocol matters inside a
// transaction: the extended one keeps the snapshot until the next statement.
func (m *Manager) lockPartitions(ctx context.Context, tx pgx.Tx) error {
	deadline := time.Now().Add(m.lockWait)
	for {
		var acquired bool
		if err := tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock(hashtextextended($1, 0))`, pgx.QueryExecModeSimpleProtocol, "silo:partitions:public:"+m.table).Scan(&acquired); err != nil {
			return err
		}
		if acquired {
			return nil
		}
		if time.Now().After(deadline) {
			return ErrPartitionBusy
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// markBusy adds ErrPartitionBusy to an error caused by lock_timeout.
func markBusy(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == pgLockNotAvailable {
		return fmt.Errorf("%w: %w", ErrPartitionBusy, err)
	}
	return err
}

func (m *Manager) DeleteExpiredRowsFromDefault(ctx context.Context, cutoff time.Time) (int64, error) {
	if m == nil {
		return 0, nil
	}

	defaultTable := m.defaultPartitionName()
	var exists bool
	if err := m.pool.QueryRow(ctx, `SELECT to_regclass($1) IS NOT NULL`, "public."+defaultTable).Scan(&exists); err != nil {
		return 0, fmt.Errorf("check default partition for %s: %w", m.table, err)
	}
	if !exists {
		return 0, nil
	}

	totalDeleted := int64(0)
	for {
		tag, err := m.pool.Exec(ctx, fmt.Sprintf(`
			WITH doomed AS (
				SELECT ctid
				FROM public.%s
				WHERE "timestamp" < $1
				LIMIT $2
			)
			DELETE FROM public.%s
			WHERE ctid IN (SELECT ctid FROM doomed)
		`, quoteIdent(defaultTable), quoteIdent(defaultTable)), cutoff.UTC(), deleteBatchSize)
		if err != nil {
			return totalDeleted, fmt.Errorf("delete expired rows from %s: %w", defaultTable, err)
		}
		deleted := tag.RowsAffected()
		totalDeleted += deleted
		if deleted < deleteBatchSize {
			return totalDeleted, nil
		}
	}
}

func (m *Manager) partitionName(lower time.Time) string {
	return fmt.Sprintf("%s_p_%s", m.table, lower.UTC().Format("20060102"))
}

func (m *Manager) defaultPartitionName() string {
	return m.table + "_default"
}

func (g Granularity) truncate(t time.Time) time.Time {
	u := t.UTC()
	day := time.Date(u.Year(), u.Month(), u.Day(), 0, 0, 0, 0, time.UTC)

	switch g {
	case Daily:
		return day
	case Weekly:
		offset := int(day.Weekday())
		if offset == 0 {
			offset = 7
		}
		return day.AddDate(0, 0, -(offset - 1))
	default:
		return day
	}
}

func (g Granularity) next(t time.Time) time.Time {
	switch g {
	case Weekly:
		return t.UTC().AddDate(0, 0, 7)
	default:
		return t.UTC().AddDate(0, 0, 1)
	}
}

func (g Granularity) addPeriods(t time.Time, periods int) time.Time {
	switch g {
	case Weekly:
		return t.UTC().AddDate(0, 0, 7*periods)
	default:
		return t.UTC().AddDate(0, 0, periods)
	}
}

func parsePartitionUpperBound(bound string) (time.Time, error) {
	matches := partitionBoundsRE.FindStringSubmatch(bound)
	if len(matches) != 3 {
		return time.Time{}, fmt.Errorf("unrecognized partition bound: %q", bound)
	}
	return parseBoundTimestamp(matches[2])
}

func parseBoundTimestamp(value string) (time.Time, error) {
	layouts := []string{
		"2006-01-02 15:04:05.999999999-07",
		"2006-01-02 15:04:05.999999-07",
		"2006-01-02 15:04:05-07",
		"2006-01-02 15:04:05.999999999-07:00",
		"2006-01-02 15:04:05.999999-07:00",
		"2006-01-02 15:04:05-07:00",
	}

	for _, layout := range layouts {
		parsed, err := time.Parse(layout, value)
		if err == nil {
			return parsed.UTC(), nil
		}
	}

	return time.Time{}, fmt.Errorf("parse timestamp %q", value)
}

func quoteIdent(s string) string {
	return `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
}

func quoteLiteralTimestamp(t time.Time) string {
	return "'" + t.UTC().Format("2006-01-02 15:04:05-07") + "'"
}
