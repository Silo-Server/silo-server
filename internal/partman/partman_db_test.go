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

// partitionConflictDB returns a table whose default partition holds one row for
// tomorrow, so creating tomorrow's partition has to move it, and a pool whose
// sessions carry the table's name. Tomorrow stays in range if a test runs past
// midnight.
func partitionConflictDB(ctx context.Context, t *testing.T) (*pgxpool.Pool, string, time.Time) {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	table := "qa_partition_conflict_" + strconv.FormatInt(time.Now().UnixNano(), 10)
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

func TestEnsureFuturePartitionsGivesUpOnABusyTableDB(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	pool, table, tomorrow := partitionConflictDB(ctx, t)
	manager := NewManager(pool, table, Daily, 1)
	manager.lockWait = 100 * time.Millisecond
	name := manager.partitionName(tomorrow)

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
			return manager.healDefaultConflict(ctx, name, tomorrow, Daily.next(tomorrow))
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
	if rows := rowsInPartition(ctx, t, pool, table, name); rows != 1 {
		t.Fatalf("new partition holds %d rows, want 1", rows)
	}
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
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE application_name = $1 AND pid <> pg_backend_pid() AND state <> 'idle' AND `+state, table).Scan(&found); err != nil {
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
	pool, table, tomorrow := partitionConflictDB(ctx, t)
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
	pool, table, tomorrow := partitionConflictDB(ctx, t)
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

// A reader on a leaf can outlive the index build, and a rollback can
// remove the replacement before cleanup retires the original.
func TestReplaceIndexesKeepsOldIndexAfterRollbackDB(t *testing.T) {
	ctx := t.Context()
	pool, table, _ := partitionConflictDB(ctx, t)
	pair := IndexReplacement{Old: table + "_old", New: table + "_new"}
	if _, err := pool.Exec(ctx, fmt.Sprintf(`CREATE INDEX %s ON public.%s ("timestamp" DESC);
        CREATE INDEX %s ON ONLY public.%s ("timestamp")`,
		quoteIdent(pair.Old), quoteIdent(table), quoteIdent(pair.New), quoteIdent(table))); err != nil {
		t.Fatal(err)
	}
	manager := NewManager(pool, table, Daily, 0)
	if err := manager.EnsureIndexes(ctx, pair.New); err != nil {
		t.Fatal(err)
	}

	reader, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reader.Rollback(context.WithoutCancel(ctx)) }()
	if _, err := reader.Exec(ctx, "LOCK TABLE public."+quoteIdent(table+"_default")+" IN ACCESS SHARE MODE"); err != nil {
		t.Fatal(err)
	}
	if err := manager.dropReplacedIndex(ctx, pair); !errors.Is(err, ErrPartitionBusy) {
		t.Fatalf("drop behind a reader: %v, want ErrPartitionBusy", err)
	}
	if err := reader.Rollback(ctx); err != nil {
		t.Fatal(err)
	}

	if _, err := pool.Exec(ctx, "DROP INDEX public."+quoteIdent(pair.New)); err != nil {
		t.Fatal(err)
	}
	if err := manager.dropReplacedIndex(ctx, pair); err != nil {
		t.Fatal(err)
	}
	var valid bool
	if err := pool.QueryRow(ctx, `SELECT indisvalid FROM pg_index WHERE indexrelid = to_regclass($1)`,
		"public."+pair.Old).Scan(&valid); err != nil || !valid {
		t.Fatalf("old index after rollback: valid=%v, err=%v", valid, err)
	}
}

// A concurrent index build can wait for a scan's transaction. Serving an
// unrelated request must still be possible with a one-connection pool.
func TestReplaceIndexesLeavesOneConnectionPoolAvailableDB(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	admin, table, _ := partitionConflictDB(ctx, t)
	cfg := admin.Config()
	cfg.MaxConns = 1
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	expired := table + "_p_20000101"
	pair := IndexReplacement{Old: table + "_old", New: table + "_new"}
	if _, err := admin.Exec(ctx, fmt.Sprintf(`CREATE TABLE public.%s PARTITION OF public.%s
			FOR VALUES FROM ('2000-01-01 00:00:00+00') TO ('2000-01-02 00:00:00+00');
		CREATE INDEX %s ON public.%s ("timestamp" DESC);
		CREATE INDEX %s ON ONLY public.%s ("timestamp");
		CREATE INDEX %s ON public.%s ("timestamp");
		ALTER INDEX public.%s ATTACH PARTITION public.%s`,
		quoteIdent(expired), quoteIdent(table), quoteIdent(pair.Old), quoteIdent(table), quoteIdent(pair.New), quoteIdent(table),
		quoteIdent(table+"_ready"), quoteIdent(table+"_default"), quoteIdent(pair.New), quoteIdent(table+"_ready"))); err != nil {
		t.Fatal(err)
	}

	writer, err := admin.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = writer.Rollback(context.WithoutCancel(ctx)) }()
	if _, err := writer.Exec(ctx, "INSERT INTO public."+quoteIdent(expired)+" VALUES ('2000-01-01 12:00:00+00')"); err != nil {
		t.Fatal(err)
	}

	manager := NewManager(pool, table, Daily, 0)
	done := make(chan error, 1)
	go func() {
		done <- NewManager(pool, table, Daily, 0).ReplaceIndexes(ctx, []IndexReplacement{pair})
	}()
	waitForSessions(ctx, t, admin, table, blocked, 1)
	if pool.Stat().AcquiredConns() != 0 {
		t.Error("index build occupied the only connection while waiting for a writer")
	}
	// Retention can catch up with the partition being indexed. The drop
	// must defer rather than tie up the same pool until the build ends.
	manager.lockWait = 100 * time.Millisecond
	cutoff := time.Date(2000, 1, 2, 0, 0, 0, 0, time.UTC)
	short, stop := context.WithTimeout(ctx, time.Second)
	defer stop()
	if _, err := manager.DropExpiredPartitions(short, cutoff); !errors.Is(err, ErrPartitionBusy) {
		t.Errorf("dropping a partition being indexed: %v, want ErrPartitionBusy", err)
	}
	if err := writer.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if dropped, err := manager.DropExpiredPartitions(ctx, cutoff); err != nil || len(dropped) != 1 || dropped[0] != expired {
		t.Fatalf("drop after indexing: %v, %v", dropped, err)
	}
}

// A backup can hold a read lock on a newly built leaf before ATTACH runs.
// Waiting for that reader would queue subsequent inserts behind ATTACH.
func TestReplaceIndexesDefersBusyAttachmentDB(t *testing.T) {
	ctx := t.Context()
	admin, table, _ := partitionConflictDB(ctx, t)
	pair := IndexReplacement{Old: table + "_old", New: table + "_new"}
	leaf := table + "_default"
	var oid uint32
	if err := admin.QueryRow(ctx, "SELECT to_regclass($1)::oid", "public."+leaf).Scan(&oid); err != nil {
		t.Fatal(err)
	}
	child := fmt.Sprintf("%s_p_%d", pair.New, oid)
	if _, err := admin.Exec(ctx, fmt.Sprintf(`CREATE INDEX %s ON public.%s ("timestamp" DESC);
		CREATE INDEX %s ON ONLY public.%s ("timestamp");
		CREATE INDEX %s ON public.%s ("timestamp")`,
		quoteIdent(pair.Old), quoteIdent(table), quoteIdent(pair.New), quoteIdent(table), quoteIdent(child), quoteIdent(leaf))); err != nil {
		t.Fatal(err)
	}
	reader, err := admin.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reader.Rollback(context.WithoutCancel(ctx)) }()
	if _, err := reader.Exec(ctx, "SELECT count(*) FROM public."+quoteIdent(leaf)); err != nil {
		t.Fatal(err)
	}
	var held bool
	if err := reader.QueryRow(ctx, `SELECT EXISTS (SELECT FROM pg_locks WHERE pid = pg_backend_pid()
		AND relation = to_regclass($1) AND granted)`, "public."+child).Scan(&held); err != nil || !held {
		t.Fatalf("reader holds child index: %v, %v", held, err)
	}
	finished := make(chan error, 1)
	go func() {
		finished <- NewManager(admin, table, Daily, 0).ReplaceIndexes(ctx, []IndexReplacement{pair})
	}()
	// Outlast several attempts, so one that queued for the lock would show.
	for start := time.Now(); time.Since(start) < 750*time.Millisecond; {
		limited, cancel := context.WithTimeout(ctx, time.Second)
		_, err := admin.Exec(limited, "INSERT INTO public."+quoteIdent(table)+" VALUES (now())")
		cancel()
		if err != nil {
			t.Fatalf("insert during a deferred attachment: %v", err)
		}
	}
	if err := reader.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	// The same pass picks up the table once the reader is gone.
	if err := <-finished; err != nil {
		t.Fatal(err)
	}
	var done bool
	if err := admin.QueryRow(ctx, `SELECT to_regclass($1) IS NULL AND EXISTS (
		SELECT FROM pg_inherits WHERE inhparent = to_regclass($2) AND inhrelid = to_regclass($3))`,
		"public."+pair.Old, "public."+pair.New, "public."+child).Scan(&done); err != nil || !done {
		t.Fatalf("replacement after the reader left: %v, %v", done, err)
	}
}

// A concurrent index build holds its partition until every older transaction
// in the database ends. Creating or dropping a partition needs that lock too.
// Waiting for it while holding the parent would stall every reader and writer
// of the log, and not waiting at all would let any autovacuum defeat retention.
func TestPartitionChangesWaitForMaintenanceWithoutBlockingWritesDB(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	for step, run := range map[string]func(context.Context, *Manager, time.Time) error{
		"create": func(ctx context.Context, m *Manager, _ time.Time) error {
			return m.EnsureFuturePartitions(ctx)
		},
		"heal": func(ctx context.Context, m *Manager, day time.Time) error {
			return m.healDefaultConflict(ctx, m.partitionName(day), day, Daily.next(day))
		},
		"drop": func(ctx context.Context, m *Manager, _ time.Time) error {
			_, err := m.DropExpiredPartitions(ctx, time.Date(2000, 1, 2, 0, 0, 0, 0, time.UTC))
			return err
		},
	} {
		t.Run(step, func(t *testing.T) {
			pool, table, tomorrow := partitionConflictDB(ctx, t)
			if _, err := pool.Exec(ctx, fmt.Sprintf(`CREATE TABLE public.%s PARTITION OF public.%s
				FOR VALUES FROM ('2000-01-01 00:00:00+00') TO ('2000-01-02 00:00:00+00')`,
				quoteIdent(table+"_p_20000101"), quoteIdent(table))); err != nil {
				t.Fatal(err)
			}
			// The lock a build or a vacuum of the default partition holds.
			maintenance, err := pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = maintenance.Rollback(context.WithoutCancel(ctx)) }()
			if _, err := maintenance.Exec(ctx, "LOCK TABLE public."+quoteIdent(table+"_default")+" IN SHARE UPDATE EXCLUSIVE MODE"); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { done <- run(ctx, NewManager(pool, table, Daily, 1), tomorrow) }()
			waitForSessions(ctx, t, pool, table, blocked, 1)
			limited, stop := context.WithTimeout(ctx, time.Second)
			_, err = pool.Exec(limited, "INSERT INTO public."+quoteIdent(table)+" VALUES ('2000-01-01 12:00:00+00')")
			stop()
			if err != nil {
				t.Errorf("insert during maintenance: %v", err)
			}
			if err := maintenance.Rollback(ctx); err != nil {
				t.Fatal(err)
			}
			if err := <-done; err != nil {
				t.Fatalf("after maintenance ended: %v", err)
			}
		})
	}
}
