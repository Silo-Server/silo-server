package partman

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

func TestDropExpiredPartitionsGivesUpOnABusyParentDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	table := "qa_drop_wait_" + strconv.FormatInt(time.Now().UnixNano(), 10)
	expired := table + "_p_20000101"
	_, err = pool.Exec(ctx, fmt.Sprintf(`CREATE TABLE public.%s(timestamp timestamptz NOT NULL) PARTITION BY RANGE(timestamp);
 CREATE TABLE public.%s PARTITION OF public.%s FOR VALUES FROM ('2000-01-01 00:00:00+00') TO ('2000-01-02 00:00:00+00');
 CREATE TABLE public.%s PARTITION OF public.%s DEFAULT;`, quoteIdent(table), quoteIdent(expired), quoteIdent(table), quoteIdent(table+"_default"), quoteIdent(table)))
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_, _ = pool.Exec(context.WithoutCancel(ctx), "DROP TABLE public."+quoteIdent(table)+" CASCADE")
	}()
	manager := NewManager(pool, table, Daily, 0)
	manager.lockWait = 100 * time.Millisecond
	cutoff := time.Date(2000, 1, 2, 0, 0, 0, 0, time.UTC)

	// A long reader on the parent, such as a slow report or a backup.
	reader, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reader.Rollback(context.WithoutCancel(ctx)) }()
	if _, err := reader.Exec(ctx, "LOCK TABLE public."+quoteIdent(table)+" IN ACCESS SHARE MODE"); err != nil {
		t.Fatal(err)
	}
	// Without a lock timeout the drop waits for the reader until this deadline
	// cancels it, and every later query on the parent queues behind it.
	dropCtx, stopDrop := context.WithTimeout(ctx, 5*time.Second)
	dropped, err := manager.DropExpiredPartitions(dropCtx, cutoff)
	stopDrop()
	if !errors.Is(err, ErrPartitionBusy) {
		t.Fatalf("drop behind a reader: %v, want ErrPartitionBusy", err)
	}
	if len(dropped) != 0 {
		t.Fatalf("dropped %v behind a reader", dropped)
	}

	// The next run, after the reader finishes, drops the partition.
	if err := reader.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	dropped, err = manager.DropExpiredPartitions(ctx, cutoff)
	if err != nil || len(dropped) != 1 || dropped[0] != expired {
		t.Fatalf("retry dropped %v, %v; want [%s]", dropped, err, expired)
	}
	var exists bool
	if err := pool.QueryRow(ctx, `SELECT to_regclass($1) IS NOT NULL`, "public."+expired).Scan(&exists); err != nil || exists {
		t.Fatalf("expired partition still exists: %v, %v", exists, err)
	}
}

func TestEnsureFuturePartitionsGivesUpOnABusyTableDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	table := "qa_create_wait_" + strconv.FormatInt(time.Now().UnixNano(), 10)
	_, err = pool.Exec(ctx, fmt.Sprintf(`CREATE TABLE public.%s(timestamp timestamptz NOT NULL) PARTITION BY RANGE(timestamp);
 CREATE TABLE public.%s PARTITION OF public.%s DEFAULT;`, quoteIdent(table), quoteIdent(table+"_default"), quoteIdent(table)))
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_, _ = pool.Exec(context.WithoutCancel(ctx), "DROP TABLE public."+quoteIdent(table)+" CASCADE")
	}()
	manager := NewManager(pool, table, Daily, 1)
	manager.lockWait = 100 * time.Millisecond

	// Tomorrow's row sits in the default partition, so creating tomorrow's
	// partition has to move it. Tomorrow stays in range if the test runs past
	// midnight.
	lower := Daily.next(Daily.truncate(time.Now()))
	name := manager.partitionName(lower)
	if _, err := pool.Exec(ctx, "INSERT INTO public."+quoteIdent(table)+" VALUES ($1)", lower); err != nil {
		t.Fatal(err)
	}

	// pg_dump holds this lock on the parent and every partition until it ends.
	reader, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reader.Rollback(context.WithoutCancel(ctx)) }()
	if _, err := reader.Exec(ctx, "LOCK TABLE public."+quoteIdent(table)+" IN ACCESS SHARE MODE"); err != nil {
		t.Fatal(err)
	}
	// Without a lock timeout each call waits for the reader until its deadline
	// cancels it, and every later query on the table queues behind it. The heal
	// is called directly: behind a reader the plain create already gives up.
	for step, run := range map[string]func(context.Context) error{
		"create": manager.EnsureFuturePartitions,
		"heal": func(ctx context.Context) error {
			return manager.healDefaultConflict(ctx, name, lower, Daily.next(lower))
		},
	} {
		stepCtx, stop := context.WithTimeout(ctx, 5*time.Second)
		err := run(stepCtx)
		stop()
		if !errors.Is(err, ErrPartitionBusy) {
			t.Fatalf("%s behind a reader: %v, want ErrPartitionBusy", step, err)
		}
	}

	// The next run, after the reader finishes, creates the partition and moves
	// the row into it.
	if err := reader.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if err := manager.EnsureFuturePartitions(ctx); err != nil {
		t.Fatalf("retry: %v", err)
	}
	var rows int
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM public."+quoteIdent(name)).Scan(&rows); err != nil || rows != 1 {
		t.Fatalf("new partition holds %d rows, %v; want 1", rows, err)
	}
}

// partitionRaceDB returns a table whose default partition holds one row for
// tomorrow, and a pool whose sessions carry the table's name.
func partitionRaceDB(ctx context.Context, t *testing.T) (*pgxpool.Pool, string, time.Time) {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	table := "qa_partition_race_" + strconv.FormatInt(time.Now().UnixNano(), 10)
	config, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	config.MaxConns = 4 // the lock holder, two contenders and the query that watches them
	config.ConnConfig.RuntimeParams["application_name"] = table
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	tomorrow := Daily.next(Daily.truncate(time.Now()))
	if _, err := pool.Exec(ctx, fmt.Sprintf(`CREATE TABLE public.%s("timestamp" timestamptz NOT NULL) PARTITION BY RANGE("timestamp");
 CREATE TABLE public.%s PARTITION OF public.%s DEFAULT;`, quoteIdent(table), quoteIdent(table+"_default"), quoteIdent(table))); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.WithoutCancel(ctx), "DROP TABLE public."+quoteIdent(table)+" CASCADE")
	})
	if _, err := pool.Exec(ctx, "INSERT INTO public."+quoteIdent(table)+" VALUES ($1)", tomorrow); err != nil {
		t.Fatal(err)
	}
	return pool, table, tomorrow
}

const (
	blocked          = `wait_event_type = 'Lock'`
	blockedOrPolling = `(wait_event_type = 'Lock' OR query LIKE '%pg_try_advisory_xact_lock%')`
)

// waitForSessions waits until n of the pool's sessions are in the given state.
func waitForSessions(ctx context.Context, t *testing.T, pool *pgxpool.Pool, table, state string, n int) {
	t.Helper()
	for found := 0; found < n; {
		time.Sleep(10 * time.Millisecond) //nolint:forbidigo // the poll interval; the wait is on pg_stat_activity, an observable lock wait
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE application_name = $1 AND pid <> pg_backend_pid() AND `+state, table).Scan(&found); err != nil {
			t.Fatal(err)
		}
	}
}

// rowsInPartition counts the rows the parent reads from one attached partition.
func rowsInPartition(ctx context.Context, t *testing.T, pool *pgxpool.Pool, table, partition string) int {
	t.Helper()
	var rows int
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM public."+quoteIdent(table)+" WHERE tableoid = to_regclass($1)", "public."+quoteIdent(partition)).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	return rows
}

func TestEnsureFuturePartitionsOnTwoServersDB(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	pool, table, tomorrow := partitionRaceDB(ctx, t)
	manager := NewManager(pool, table, Daily, 1)
	manager.lockWait = 20 * time.Second

	// Hold both servers at their first create, so they race once it is released.
	reader, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reader.Rollback(context.WithoutCancel(ctx)) }()
	if _, err := reader.Exec(ctx, "LOCK TABLE public."+quoteIdent(table)+" IN ACCESS SHARE MODE"); err != nil {
		t.Fatal(err)
	}
	const servers = 2
	results := make(chan error, servers)
	for range servers {
		go func() { results <- manager.EnsureFuturePartitions(ctx) }()
	}
	waitForSessions(ctx, t, pool, table, blockedOrPolling, servers)
	if err := reader.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	for range servers {
		if err := <-results; err != nil {
			t.Errorf("concurrent create: %v", err)
		}
	}
	if rows := rowsInPartition(ctx, t, pool, table, manager.partitionName(tomorrow)); rows != 1 {
		t.Fatalf("tomorrow's partition holds %d rows, want 1", rows)
	}
}

func TestHealDefaultConflictKeepsConcurrentWritesDB(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	pool, table, tomorrow := partitionRaceDB(ctx, t)
	manager := NewManager(pool, table, Daily, 1)
	manager.lockWait = 20 * time.Second
	name := manager.partitionName(tomorrow)
	heal := func() error { return manager.healDefaultConflict(ctx, name, tomorrow, Daily.next(tomorrow)) }

	// This lock stops the heal before its attach but lets writers through, so a
	// write arrives while the heal is under way.
	holder, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Rollback(context.WithoutCancel(ctx)) }()
	if _, err := holder.Exec(ctx, "LOCK TABLE ONLY public."+quoteIdent(table)+" IN SHARE UPDATE EXCLUSIVE MODE"); err != nil {
		t.Fatal(err)
	}
	healed, written := make(chan error, 1), make(chan error, 1)
	go func() { healed <- heal() }()
	waitForSessions(ctx, t, pool, table, blocked, 1)
	go func() {
		_, err := pool.Exec(ctx, "INSERT INTO public."+quoteIdent(table)+" VALUES ($1)", tomorrow)
		written <- err
	}()
	waitForSessions(ctx, t, pool, table, blocked, 2)
	if err := holder.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-healed; err != nil {
		t.Fatalf("heal: %v", err)
	}
	if err := <-written; err != nil {
		t.Fatalf("write during the heal: %v", err)
	}
	// A server whose create failed before another server's heal finished.
	if err := heal(); err != nil {
		t.Fatalf("heal after the partition exists: %v", err)
	}
	if rows := rowsInPartition(ctx, t, pool, table, name); rows != 2 {
		t.Fatalf("tomorrow's partition holds %d rows, want 2", rows)
	}
}
