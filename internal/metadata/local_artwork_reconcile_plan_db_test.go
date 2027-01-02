package metadata

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strconv"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/models"
)

// reconcileSQLCapture keeps the last statement its pool sent.
type reconcileSQLCapture struct {
	query string
	args  []any
}

func (c *reconcileSQLCapture) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	c.query, c.args = data.SQL, slices.Clone(data.Args)
	return ctx
}

func (*reconcileSQLCapture) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

type reconcilePlan struct {
	Loops          float64         `json:"Actual Loops"`
	JoinFilterRows float64         `json:"Rows Removed by Join Filter"`
	Children       []reconcilePlan `json:"Plans"`
}

// pairsRejected counts the row pairs the plan's joins compared and rejected.
func (p reconcilePlan) pairsRejected() float64 {
	rejected := p.JoinFilterRows * p.Loops
	for _, child := range p.Children {
		rejected += child.pairsRejected()
	}
	return rejected
}

// ReconcileTargets runs on a scope that is one folder on one check and a whole
// library on the next. A named prepared statement would move to PostgreSQL's
// generic plan after five runs, and the generic plan of the season and episode
// queries did not finish a whole-library check on a 100,000-episode library
// within 180 s. The test runs each query seven times on one connection, which
// is where a statement is prepared, and then lists that connection's prepared
// statements: none may hold a reconcile query.
func TestReconcileTargetsPlansEachRunDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := context.Background()
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatalf("parse the test database URL: %v", err)
	}
	cfg.MaxConns = 1
	capture := &reconcileSQLCapture{}
	cfg.ConnConfig.Tracer = capture
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("connect test database: %v", err)
	}
	t.Cleanup(pool.Close)
	repo := &LocalSidecarRepository{pool: pool}

	for _, targetType := range []string{RefreshTargetItem, RefreshTargetSeason, RefreshTargetEpisode} {
		for run := 1; run <= 7; run++ {
			_, err := repo.ReconcileTargets(ctx, reconcileQuery{
				FolderID: 1, ScopePath: "/reconcile-plan-test", TargetType: targetType,
				ItemTypes: []string{matchContentTypeMovie}, Seed: "seed-" + strconv.Itoa(run), Limit: 5,
			})
			if err != nil {
				t.Fatalf("run %d of the %s query: %v", run, targetType, err)
			}
		}
	}

	for range 7 {
		if _, err := repo.ReconcileMayFindTargets(ctx, 1, []string{"movie-reconcile-plan-test"}); err != nil {
			t.Fatalf("check whether there is artwork to reconcile: %v", err)
		}
	}

	// Simple protocol: the check itself prepares nothing, so it cannot list itself.
	rows, err := pool.Query(ctx,
		`SELECT custom_plans, generic_plans, statement FROM pg_prepared_statements WHERE statement LIKE '%local_artwork_observations%'`,
		pgx.QueryExecModeSimpleProtocol)
	if err != nil {
		t.Fatalf("list the connection's prepared statements: %v", err)
	}
	defer rows.Close()
	for rows.Next() {
		var custom, generic int64
		var statement string
		if err := rows.Scan(&custom, &generic, &statement); err != nil {
			t.Fatalf("scan a prepared statement: %v", err)
		}
		t.Errorf("a named prepared statement holds a reconcile query (custom plans %d, generic plans %d), want none: after five runs PostgreSQL may take its generic plan\n%s",
			custom, generic, statement)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("list the connection's prepared statements: %v", err)
	}

	t.Run("no_pairwise_join", func(t *testing.T) { reconcileQueriesJoinNoPairs(t, pool, capture) })
}

// A season or episode query that joins its members aggregate back to the rows
// in scope can run the aggregate once per row. PostgreSQL does so when it
// expects one row, which can happen for a folder that is a small part of a
// large library or was added since the last ANALYZE, and a scan of a long
// series then takes seconds. With only nested loops allowed, such a join
// compares the rows pair by pair, so a few dozen of them show it.
func reconcileQueriesJoinNoPairs(t *testing.T, pool *pgxpool.Pool, capture *reconcileSQLCapture) {
	const seasons, episodes = 8, 40
	ctx := context.Background()
	f := newSelectionFixture(t)
	series := fmt.Sprintf("series-reconcile-plan-%d", f.nonce)
	f.seeded = append(f.seeded, series)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := f.pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("seed a series two libraries hold: %v", err)
		}
	}
	libraries := []int{f.a.id, f.b.id}
	exec(`INSERT INTO media_items (content_id, type, title, status) VALUES ($1, 'series', 'Show', 'matched')`, series)
	exec(`INSERT INTO seasons (content_id, series_id, season_number, title)
		SELECT $1::text || '-s' || n, $1::text, n, 'Season' FROM generate_series(1, $2::int) n`, series, seasons)
	exec(`INSERT INTO episodes (content_id, series_id, season_id, season_number, episode_number, title)
		SELECT $1::text || '-e' || n, $1::text, $1::text || '-s' || (1 + (n - 1) % $2::int), 1 + (n - 1) % $2::int, n, 'Episode'
		FROM generate_series(1, $3::int) n`, series, seasons, episodes)
	exec(`INSERT INTO media_item_libraries (content_id, media_folder_id) SELECT $1::text, unnest($2::int[])`, series, libraries)
	exec(`INSERT INTO episode_libraries (episode_id, media_folder_id)
		SELECT content_id, unnest($2::int[]) FROM episodes WHERE series_id = $1`, series, libraries)
	exec(`INSERT INTO media_files (media_folder_id, file_path, content_id, episode_id)
		SELECT $2::int, $3::text || '/' || content_id || '.mkv', $1::text, content_id FROM episodes WHERE series_id = $1::text`,
		series, f.a.id, f.a.root)

	repo := &LocalSidecarRepository{pool: pool}
	for _, query := range []struct {
		targetType string
		targets    int
	}{{RefreshTargetSeason, seasons}, {RefreshTargetEpisode, episodes}} {
		*capture = reconcileSQLCapture{}
		found, err := repo.ReconcileTargets(ctx, reconcileQuery{
			FolderID: f.a.id, ScopePath: f.a.root, TargetType: query.targetType, Seed: "seed", Limit: 100,
		})
		if err != nil || len(found) != query.targets {
			t.Fatalf("the %s query returned %d targets, %v, want %d", query.targetType, len(found), err, query.targets)
		}
		// Copied now: the statements of the EXPLAIN reach the tracer too.
		sent := *capture
		if sent.query == "" {
			t.Fatalf("the pool traced no statement for the %s query", query.targetType)
		}
		if got := explainWithNestedLoops(t, pool, sent).pairsRejected(); got > float64(query.targets) {
			t.Errorf("the %s query's joins rejected %.0f row pairs for %d targets, want no join that compares every pair",
				query.targetType, got, query.targets)
		}
	}
}

// explainWithNestedLoops runs the captured query under EXPLAIN ANALYZE while the
// planner may join only by nested loops over indexes.
func explainWithNestedLoops(t *testing.T, pool *pgxpool.Pool, sent reconcileSQLCapture) reconcilePlan {
	t.Helper()
	ctx := context.Background()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	for _, setting := range []string{"enable_hashjoin", "enable_mergejoin", "enable_material", "enable_memoize", "enable_seqscan"} {
		if _, err := tx.Exec(ctx, "SET LOCAL "+setting+" = off"); err != nil {
			t.Fatalf("turn %s off: %v", setting, err)
		}
	}
	var raw []byte
	if err := tx.QueryRow(ctx, "EXPLAIN (ANALYZE, FORMAT JSON) "+sent.query, sent.args...).Scan(&raw); err != nil {
		t.Fatalf("explain the query: %v", err)
	}
	var documents []struct {
		Plan reconcilePlan `json:"Plan"`
	}
	if err := json.Unmarshal(raw, &documents); err != nil || len(documents) != 1 {
		t.Fatalf("decode %d query plans: %v\n%s", len(documents), err, raw)
	}
	return documents[0].Plan
}

// A scan of one film should not trigger reconciliation because a different
// film, outside the scan, is shared with another library.
func TestReconcileMayFindTargetsOnlyChecksScannedTitlesDB(t *testing.T) {
	f := newSelectionFixture(t)
	shared := f.id + "-shared"
	f.seed(f.id, models.MediaItem{}, f.a)
	f.seed(shared, models.MediaItem{}, f.a, f.b)

	may, err := f.repo.ReconcileMayFindTargets(t.Context(), f.a.id, []string{f.id})
	if err != nil || may {
		t.Fatalf("scanned only an unshared title: may reconcile = %v, error %v", may, err)
	}
	may, err = f.repo.ReconcileMayFindTargets(t.Context(), f.a.id, []string{f.id, shared})
	if err != nil || !may {
		t.Fatalf("scanned a shared title: may reconcile = %v, error %v", may, err)
	}
}
