package opslog

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func testPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	pool, err := pgxpool.New(context.Background(), dsn)
	if err != nil {
		t.Fatalf("connect test database: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// A cursor page must skip the daily partitions newer than the cursor instead
// of opening an index scan on every one of them.
func TestListCursorPrunesNewerPartitionsDB(t *testing.T) {
	pool := testPool(t)
	query, args, _, err := buildListQuery(ListOptions{Cursor: encodeCursor(time.Now().AddDate(0, 0, -30), 1)})
	if err != nil {
		t.Fatal(err)
	}
	rows, err := pool.Query(context.Background(), "EXPLAIN (COSTS OFF) "+query, args...)
	if err != nil {
		t.Fatal(err)
	}
	var plan strings.Builder
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatal(err)
		}
		plan.WriteString(line + "\n")
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(plan.String(), "operational_logs_p_") {
		t.Fatalf("cursor page scans partitions newer than the cursor:\n%s", plan.String())
	}
}

const (
	// cutoffPlanOtherRows and cutoffPlanOtherComponents size the plan fixture:
	// many rows of other components, so the bucket is selective enough for the
	// planner to prefer the bucket index over the timestamp index.
	cutoffPlanOtherRows       = 20_000
	cutoffPlanOtherComponents = 200
	cutoffPlanBucketRows      = 5
)

// The cutoff of one retention bucket must read that bucket's index in order,
// with no sort. The unused tie-break can add sorting and heap reads. This test
// forces a generic plan with the parameters unbound.
func TestCutoffQueryReadsBucketIndexWithoutSortDB(t *testing.T) {
	pool := testPool(t)
	component := seedCutoffPlanFixture(t, pool)
	query, _ := cutoffQuery(component, "info", 0)

	conn, err := pool.Acquire(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	// GENERIC_PLAN needs the simple query protocol to leave $n unbound.
	results, err := conn.Conn().PgConn().Exec(t.Context(), "EXPLAIN (GENERIC_PLAN, COSTS OFF) "+query).ReadAll()
	if err != nil || len(results) != 1 {
		t.Fatalf("explain generic plan: %v", err)
	}
	var plan []string
	for _, row := range results[0].Rows {
		plan = append(plan, string(row[0]))
	}
	planText := strings.Join(plan, "\n")

	bounded := false
	for i, line := range plan {
		trimmed := strings.TrimSpace(line)
		if strings.Contains(trimmed, "Index Cond:") && strings.Contains(trimmed, "component =") {
			bounded = true
		}
		// Only node lines name a node: the first line, and lines that start
		// with "->". A Merge Append prints a "Sort Key:" property that is not
		// a sort.
		if i != 0 && !strings.HasPrefix(trimmed, "->") {
			continue
		}
		node := strings.TrimSpace(strings.TrimPrefix(trimmed, "->"))
		if strings.HasPrefix(node, "Sort") || strings.HasPrefix(node, "Incremental Sort") {
			t.Errorf("cutoff plan sorts (%q):\n%s", node, planText)
		}
	}
	if !bounded {
		t.Errorf("cutoff plan does not bound component in an index condition:\n%s", planText)
	}
}

// seedCutoffPlanFixture inserts many rows of other components and a few rows of
// one test-unique bucket, analyzes the table, and returns the bucket's
// component. It deletes the rows and analyzes again when the test ends.
func seedCutoffPlanFixture(t *testing.T, pool *pgxpool.Pool) string {
	t.Helper()
	prefix := fmt.Sprintf("cutoff-plan-%d", time.Now().UnixNano())
	component := prefix + "-bucket"
	t.Cleanup(func() {
		ctx := context.Background()
		_, _ = pool.Exec(ctx, `DELETE FROM operational_logs WHERE starts_with(component, $1::text)`, prefix)
		_, _ = pool.Exec(ctx, `ANALYZE operational_logs`)
	})
	if _, err := pool.Exec(t.Context(), `
		INSERT INTO operational_logs ("timestamp", level, component, message)
		SELECT now() - (n % 3600) * interval '1 second', 'info', $1::text || '-other-' || (n % $3::int), 'plan fixture'
		FROM generate_series(1, $2::int) AS n`,
		prefix, cutoffPlanOtherRows, cutoffPlanOtherComponents); err != nil {
		t.Fatalf("insert other components: %v", err)
	}
	if _, err := pool.Exec(t.Context(), `
		INSERT INTO operational_logs ("timestamp", level, component, message)
		SELECT now() - n * interval '1 minute', 'info', $1::text, 'plan fixture'
		FROM generate_series(1, $2::int) AS n`,
		component, cutoffPlanBucketRows); err != nil {
		t.Fatalf("insert bucket rows: %v", err)
	}
	if _, err := pool.Exec(t.Context(), `ANALYZE operational_logs`); err != nil {
		t.Fatalf("analyze: %v", err)
	}
	return component
}

// A row cap keeps the newest rows, and rows tied at the cutoff timestamp are
// deleted together, so the survivors do not depend on how ties are ordered. Of
// five rows with the 3rd and 4th tied and the 5th older, a cap of 3 leaves the
// two strictly newer rows.
//
// The test also stops a second failure the plan pin cannot see: pruneByRowCap
// skips the cap when the cutoff query fails (cleanup.go), and the plan pin
// binds no arguments. A wrong placeholder number or argument order in
// cutoffQuery would stop row-cap pruning with only a warning in the log; this
// test then sees nothing deleted.
func TestRowCapKeepsNewestRowsAcrossTimestampTieDB(t *testing.T) {
	pool := testPool(t)
	ctx := t.Context()
	component := fmt.Sprintf("cutoff-tie-%d", time.Now().UnixNano())
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM operational_logs WHERE component = $1`, component)
	})

	// Positions 0 and 1 are strictly newest, 2 and 3 share one timestamp, 4 is
	// strictly older.
	base := time.Now().UTC().Truncate(time.Second)
	offsets := []time.Duration{time.Hour, 2 * time.Hour, 3 * time.Hour, 3 * time.Hour, 4 * time.Hour}
	ids := make([]int64, len(offsets))
	for position, offset := range offsets {
		err := pool.QueryRow(ctx, `
			INSERT INTO operational_logs ("timestamp", level, component, message)
			VALUES ($1, 'info', $2, 'tie fixture') RETURNING id`,
			base.Add(-offset), component).Scan(&ids[position])
		if err != nil {
			t.Fatalf("insert position %d: %v", position, err)
		}
	}

	pruneByRowCap(ctx, pool, 3, component, "info")

	rows, err := pool.Query(ctx, `SELECT id FROM operational_logs WHERE component = $1 ORDER BY id`, component)
	if err != nil {
		t.Fatal(err)
	}
	got, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		t.Fatal(err)
	}
	want := []int64{ids[0], ids[1]}
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("surviving ids = %v, want the ids of positions 0 and 1 = %v (all ids by position: %v)", got, want, ids)
	}
}

// failCutoffTracer fails the cutoff read of a prune and nothing else. The
// cutoff query is the only statement of a prune with an OFFSET, so the count,
// the size sample and the deletes of the same pass still run.
type failCutoffTracer struct{}

func (failCutoffTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if !strings.Contains(data.SQL, "OFFSET") {
		return ctx
	}
	ctx, cancel := context.WithCancel(ctx)
	cancel()
	return ctx
}

func (failCutoffTracer) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// failCutoffPool returns a pool on the test database whose cutoff read fails
// with a canceled context. testPool has already skipped the test when no test
// database is set.
func failCutoffPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	cfg, err := pgxpool.ParseConfig(os.Getenv("SILO_TEST_DATABASE_URL"))
	if err != nil {
		t.Fatalf("parse test database url: %v", err)
	}
	cfg.ConnConfig.Tracer = failCutoffTracer{}
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatalf("connect failing test pool: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// opslogRecord is one log record of the opslog package, as the handler saw it.
type opslogRecord struct {
	message string
	level   slog.Level
	attrs   map[string]any
}

// opslogRecorder keeps the records whose message starts with "opslog ", the
// prefix of every warning of the cleanup code.
type opslogRecorder struct {
	mu      sync.Mutex
	records []opslogRecord
}

func (h *opslogRecorder) Enabled(context.Context, slog.Level) bool { return true }
func (h *opslogRecorder) WithAttrs([]slog.Attr) slog.Handler       { return h }
func (h *opslogRecorder) WithGroup(string) slog.Handler            { return h }

func (h *opslogRecorder) Handle(_ context.Context, r slog.Record) error {
	if !strings.HasPrefix(r.Message, "opslog ") {
		return nil
	}
	attrs := map[string]any{}
	r.Attrs(func(a slog.Attr) bool {
		attrs[a.Key] = a.Value.Any()
		return true
	})
	h.mu.Lock()
	defer h.mu.Unlock()
	h.records = append(h.records, opslogRecord{message: r.Message, level: r.Level, attrs: attrs})
	return nil
}

func (h *opslogRecorder) seen() []opslogRecord {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.records)
}

// cutoffLogCase is one prune of a seeded bucket whose cutoff read either fails
// or finds no row.
type cutoffLogCase struct {
	name         string
	rows         int
	messageBytes int
	prune        func(ctx context.Context, pool *pgxpool.Pool, component string) int64
	failRead     bool
	wantWarning  string // empty: the prune stays silent
}

// A prune that cannot read its cutoff skips its cap and says so, naming the
// bucket and the error. A cutoff read that finds no row stays silent: there is
// nothing beyond the cap. The row cap and the size cap each log under their own
// message. The size cap has no silent case here: it reads the cutoff only after
// it counted more rows than the cap keeps, so the read always finds a row.
//
// The test replaces the default logger, so it and its cases do not run in
// parallel.
func TestCutoffReadFailureIsLoggedDB(t *testing.T) {
	pool := testPool(t)
	failing := failCutoffPool(t)

	recorder := &opslogRecorder{}
	prev := slog.Default()
	t.Cleanup(func() { slog.SetDefault(prev) })
	slog.SetDefault(slog.New(recorder))

	cases := []cutoffLogCase{
		{
			name: "row cap cutoff read fails", rows: 3, messageBytes: 10, failRead: true,
			prune: func(ctx context.Context, pool *pgxpool.Pool, component string) int64 {
				return pruneByRowCap(ctx, pool, 2, component, "info")
			},
			wantWarning: "opslog row-cap cutoff error",
		},
		{
			// 14 rows of about 100 kB are over the 1 MB cap, which keeps about 10.
			name: "size cap cutoff read fails", rows: 14, messageBytes: 100_000, failRead: true,
			prune: func(ctx context.Context, pool *pgxpool.Pool, component string) int64 {
				return pruneBySizeCap(ctx, pool, 1, component, "info")
			},
			wantWarning: "opslog size-cap cutoff error",
		},
		{
			name: "row cap no row at the offset", rows: 3, messageBytes: 10,
			prune: func(ctx context.Context, pool *pgxpool.Pool, component string) int64 {
				return pruneByRowCap(ctx, pool, 5, component, "info")
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) { tc.run(t, pool, failing, recorder) })
	}
}

// run seeds a bucket, prunes it once, and expects nothing deleted and the
// logged records the case names. For a failing case it first prunes the same
// bucket on the healthy pool and expects rows to go, which shows the fixture
// reaches the cutoff read on the real path; a fixture that does not fails with
// its own message, before the warning assertions.
//
// The message is md5 text, which neither pglz nor lz4 shrinks: a repeated
// character compresses to about 1 kB, and the size cap measures the stored size
// (pg_column_size), so it would stay under its cap and never read the cutoff.
func (tc cutoffLogCase) run(t *testing.T, pool, failing *pgxpool.Pool, recorder *opslogRecorder) {
	ctx := t.Context()
	component := fmt.Sprintf("cutoff-log-%d", time.Now().UnixNano())
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM operational_logs WHERE component = $1`, component)
	})
	if _, err := pool.Exec(ctx, `
		INSERT INTO operational_logs ("timestamp", level, component, message)
		SELECT now() - n * interval '1 minute', 'info', $1::text,
			left((SELECT string_agg(md5(n::text || ':' || i::text), '')
				FROM generate_series(1, ($3::int + 31) / 32) AS i), $3::int)
		FROM generate_series(1, $2::int) AS n`,
		component, tc.rows, tc.messageBytes); err != nil {
		t.Fatalf("insert fixture: %v", err)
	}
	count := func() int {
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM operational_logs WHERE component = $1`, component).Scan(&n); err != nil {
			t.Fatalf("count bucket rows: %v", err)
		}
		return n
	}

	runPool := pool
	if tc.failRead {
		runPool = failing
	}
	before := len(recorder.seen())
	if deleted := tc.prune(ctx, runPool, component); deleted != 0 {
		t.Errorf("deleted = %d, want 0", deleted)
	}
	logged := recorder.seen()[before:]
	if left := count(); left != tc.rows {
		t.Errorf("bucket rows after the pass = %d, want all %d", left, tc.rows)
	}

	if tc.failRead {
		tc.prune(ctx, pool, component)
		if left := count(); left >= tc.rows {
			t.Fatalf("healthy pass left %d of %d rows, want fewer: the fixture does not reach the cutoff read", left, tc.rows)
		}
	}

	if tc.wantWarning == "" {
		if len(logged) != 0 {
			t.Fatalf("opslog logged %+v, want nothing", logged)
		}
		return
	}
	if len(logged) != 1 {
		t.Fatalf("opslog logged %+v, want one %q warning", logged, tc.wantWarning)
	}
	rec := logged[0]
	if rec.message != tc.wantWarning || rec.level != slog.LevelWarn {
		t.Errorf("logged %q at %v, want %q at %v", rec.message, rec.level, tc.wantWarning, slog.LevelWarn)
	}
	if err, _ := rec.attrs["error"].(error); !errors.Is(err, context.Canceled) {
		t.Errorf("error attr = %v, want the failed cutoff read (context canceled)", rec.attrs["error"])
	}
	for key, want := range map[string]any{"component": "opslog", "target_component": component, "target_level": "info"} {
		if rec.attrs[key] != want {
			t.Errorf("attr %s = %v, want %v", key, rec.attrs[key], want)
		}
	}
}
