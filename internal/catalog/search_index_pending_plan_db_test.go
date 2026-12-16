package catalog

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
)

// searchPendingSQLCapture records the statement and arguments of the last query
// the pool sent.
type searchPendingSQLCapture struct {
	query string
	args  []any
}

func (c *searchPendingSQLCapture) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	c.query, c.args = data.SQL, slices.Clone(data.Args)
	return ctx
}

func (*searchPendingSQLCapture) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

type searchPendingPlanNode struct {
	NodeType string                  `json:"Node Type"`
	Relation string                  `json:"Relation Name"`
	Index    string                  `json:"Index Name"`
	Children []searchPendingPlanNode `json:"Plans"`
}

func (n searchPendingPlanNode) contains(match func(searchPendingPlanNode) bool) bool {
	return match(n) || slices.ContainsFunc(n.Children, func(child searchPendingPlanNode) bool { return child.contains(match) })
}

// The sync task asks every minute whether any event is pending. After a burst of
// events lands behind a long processed history, the table's statistics show
// about one row in eight pending. A reused generic plan for EXISTS then reads the
// processed history with a sequential scan before it reaches the first pending
// row. Pin that the pending check reads the oldest pending row from the ready
// index instead. The data lives in one rolled-back transaction, so the shared
// outbox keeps no rows of this test.
func TestSearchIndexPendingCheckUsesReadyIndexDB(t *testing.T) {
	const processed, pending = 100000, 15000
	capture := &searchPendingSQLCapture{}
	pool := searchOptimizationPool(t, capture)
	ctx := t.Context()
	// The rolled-back seed leaves dead rows, and ANALYZE's row count survives the
	// rollback; leave the shared outbox as other tests expect it. Only the id
	// sequence stays advanced. Cleanups run last in, first out: this one runs
	// after the rollback below and before the pool closes.
	t.Cleanup(func() {
		if _, err := pool.Exec(context.Background(), `VACUUM ANALYZE catalog_search_index_events`); err != nil {
			t.Errorf("vacuum outbox: %v", err)
		}
	})

	// Capture the production statement. Only its text and arguments matter here:
	// the data it runs over is the transaction's below.
	if _, err := NewSearchIndexEventRepository(pool).HasPending(ctx, SearchProviderMeilisearch); err != nil {
		t.Fatal(err)
	}
	query, args := capture.query, capture.args
	if !strings.Contains(query, "catalog_search_index_events") || len(args) != 1 {
		t.Fatalf("captured statement %q with %d arguments, want the pending check's statement with one", query, len(args))
	}

	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	tx, err := conn.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// Runs before the release above: the connection goes back with no open
	// transaction and no prepared statement.
	defer func() {
		_ = tx.Rollback(context.Background())
		_, _ = conn.Exec(context.Background(), "DEALLOCATE ALL")
	}()

	// A hot title's processed history, then a burst of pending events, as the
	// outbox holds them after a library scan. ANALYZE writes its column
	// statistics inside the transaction, so they roll back with the rows.
	if _, err := tx.Exec(ctx, `
		INSERT INTO catalog_search_index_events (provider, action, content_id, processed_at)
		SELECT $1, 'upsert', 'plan-pin-hot-title', now() FROM generate_series(1, $2)`,
		SearchProviderMeilisearch, processed); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO catalog_search_index_events (provider, action, content_id)
		SELECT $1, 'upsert', 'plan-pin-' || n FROM generate_series(1, $2) n`,
		SearchProviderMeilisearch, pending); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `ANALYZE catalog_search_index_events`); err != nil {
		t.Fatal(err)
	}

	// pgx keeps a prepared statement per query text and reuses its generic plan,
	// so explain the generic plan.
	if _, err := tx.Exec(ctx, "SET LOCAL plan_cache_mode = force_generic_plan"); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, "PREPARE pending_check_plan AS "+query); err != nil {
		t.Fatal(err)
	}
	var raw []byte
	// EXECUTE takes its arguments as SQL text, so pgx interpolates them.
	explain := "EXPLAIN (ANALYZE, FORMAT JSON) EXECUTE pending_check_plan($1)"
	if err := tx.QueryRow(ctx, explain, append([]any{pgx.QueryExecModeSimpleProtocol}, args...)...).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var documents []struct {
		Plan searchPendingPlanNode `json:"Plan"`
	}
	if err := json.Unmarshal(raw, &documents); err != nil || len(documents) != 1 {
		t.Fatalf("decoding the plan: %v (%d documents)\n%s", err, len(documents), raw)
	}
	plan := documents[0].Plan

	if plan.contains(func(n searchPendingPlanNode) bool {
		return n.Relation == "catalog_search_index_events" && n.NodeType == "Seq Scan"
	}) {
		t.Errorf("the pending check scans catalog_search_index_events sequentially; want its ready index\n%s", raw)
	}
	if !plan.contains(func(n searchPendingPlanNode) bool { return n.Index == "idx_catalog_search_index_events_ready" }) {
		t.Errorf("the pending check does not use idx_catalog_search_index_events_ready\n%s", raw)
	}
}
