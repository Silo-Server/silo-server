package metadata

import (
	"context"
	"os"
	"strconv"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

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
}
