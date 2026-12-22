package activitylog

import (
	"context"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/database"
	"github.com/Silo-Server/silo-server/internal/partman"
	"github.com/Silo-Server/silo-server/migrations"
)

// genericPlans runs each query, after recording the plan PostgreSQL makes for
// it without knowing the arguments, as it may for a prepared statement.
type genericPlans struct {
	*pgxpool.Conn
	plan string
}

func (g *genericPlans) Query(ctx context.Context, query string, args ...any) (pgx.Rows, error) {
	results, err := g.Conn.Conn().PgConn().Exec(ctx, "EXPLAIN (GENERIC_PLAN, COSTS OFF) "+query).ReadAll()
	if err != nil {
		return nil, err
	}
	g.plan = ""
	for _, row := range results[0].Rows {
		g.plan += string(row[0]) + "\n"
	}
	return g.Conn.Query(ctx, query, args...) //nolint:rowserrcheck // The repository under test checks it.
}

// migratedDatabase returns a pool on a new database at the current schema,
// dropped when the test ends.
func migratedDatabase(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(admin.Close)
	name := pgx.Identifier{fmt.Sprintf("silo_activity_indexes_%d", time.Now().UnixNano())}.Sanitize()
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := admin.Exec(context.Background(), "DROP DATABASE "+name+" WITH (FORCE)"); err != nil {
			t.Error(err)
		}
	})
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.Database = strings.Trim(name, `"`)
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if err := database.MigrateOnly(ctx, pool, migrations.FS, "sql"); err != nil {
		t.Fatal(err)
	}
	return pool
}

// TestReplaceIndexesKeepsLookupsIndexedDB swaps the activity_log indexes in a
// database of its own and checks that every lookup they served still returns
// the same rows from an index.
func TestReplaceIndexesKeepsLookupsIndexedDB(t *testing.T) {
	ctx := t.Context()
	pool := migratedDatabase(t)
	// Rows in the partitions of this week and the next two, and the default one.
	if _, err := pool.Exec(ctx, `
		INSERT INTO activity_log (timestamp, client_ip, method, path, request_id, playback_session_id)
		SELECT now() + make_interval(days => (g % 4 - 1) * 7, secs => g / 2), '192.0.2.1', 'GET', '/', 'request-' || g,
		       CASE WHEN g % 10 = 0 THEN 'session-' || g % 4 ELSE '' END
		FROM generate_series(1, 3000) g`); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `ANALYZE activity_log`); err != nil {
		t.Fatal(err)
	}

	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	plans := &genericPlans{Conn: conn}
	repo := &Repo{pool: plans}
	lookups := map[string]ListOptions{
		"idx_activity_log_timestamp_id":        {Limit: 50},
		"idx_activity_log_request_id":          {RequestID: "request-1234"},
		"idx_activity_log_playback_session_id": {PlaybackSessionID: "session-2", Limit: 50},
	}
	before := map[string]ListResult{}
	for index, opts := range lookups {
		if before[index], err = repo.List(ctx, opts); err != nil {
			t.Fatal(err)
		}
		if len(before[index].Entries) == 0 {
			t.Fatalf("lookup served by %s found nothing", index)
		}
	}

	manager := partman.NewManager(pool, "activity_log", partman.Weekly, 2)
	// A transaction that has the log open keeps its indexes from being dropped,
	// which is no failure: all three wait for a later run.
	busy, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := busy.Exec(ctx, `LOCK TABLE activity_log IN ACCESS SHARE MODE`); err != nil {
		t.Fatal(err)
	}
	timeout := dropIndexLockTimeout
	dropIndexLockTimeout = 50 * time.Millisecond
	if err := ReplaceIndexes(ctx, pool, manager); err != nil {
		t.Errorf("replacing indexes of a busy log: %v", err)
	}
	dropIndexLockTimeout = timeout
	if err := busy.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	for range 2 { // The second run finds nothing left to replace.
		if err := ReplaceIndexes(ctx, pool, manager); err != nil {
			t.Fatal(err)
		}
	}
	for _, index := range replacedIndexes {
		var dropped, valid bool
		if err := pool.QueryRow(ctx, `
			SELECT to_regclass($1) IS NULL, (SELECT indisvalid FROM pg_index WHERE indexrelid = to_regclass($2))`,
			"public."+index.old, "public."+index.replacement).Scan(&dropped, &valid); err != nil {
			t.Fatal(err)
		}
		if !dropped || !valid {
			t.Errorf("%s dropped %v, %s valid %v; want both", index.old, dropped, index.replacement, valid)
		}
		after, err := repo.List(ctx, lookups[index.old])
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(after, before[index.old]) {
			t.Errorf("the lookup %s served returns other rows from %s", index.old, index.replacement)
		}
		// Partition indexes are named after their parent. A plan that lost the
		// partial index walks the time index instead, so the name matters.
		if !strings.Contains(plans.plan, index.replacement+"_p_") || strings.Contains(plans.plan, "Seq Scan") || strings.Contains(plans.plan, "->  Sort") && index.replacement == "activity_log_time_idx" {
			t.Errorf("the lookup %s served does not use %s:\n%s", index.old, index.replacement, plans.plan)
		}
	}
}
