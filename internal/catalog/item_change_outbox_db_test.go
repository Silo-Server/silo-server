package catalog

import (
	"fmt"
	"os"
	"testing"

	"github.com/jackc/pgx/v5"
)

// Triggers call catalog_item_change_queue for every file, episode and film a
// scan adds. Planning its INSERT takes several times as long as running it, so
// the function has to keep the plan, and one that uses keys. A migration that
// replaces the function without its settings loses that.
func TestItemChangeQueueKeepsItsPlanDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(ctx) }()
	tx, err := conn.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	exec := func(sql string) {
		t.Helper()
		if _, err := tx.Exec(ctx, sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	const queue = `SELECT public.catalog_item_change_queue('added', ARRAY['item-change-plan'], NULL, ARRAY[1])`
	wholeTableReads := func() (n int) {
		t.Helper()
		if err := tx.QueryRow(ctx, `SELECT seq_scan FROM pg_stat_xact_user_tables WHERE relid = 'public.media_items'::regclass`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	// Reading the whole table looks cheapest here, as it does while a library is
	// still nearly empty.
	exec(`SET LOCAL random_page_cost = 1000000`)
	exec(`SET LOCAL jit = off`)
	useIndexes := func(on bool) {
		t.Helper()
		for _, setting := range []string{"enable_indexscan", "enable_indexonlyscan", "enable_bitmapscan"} {
			exec(fmt.Sprintf(`SET LOCAL %s = %t`, setting, on))
		}
	}
	kept := false
	// Autovacuum may drop a kept plan between two calls, but not every time.
	for try := 0; try < 3 && !kept; try++ {
		exec(`DISCARD PLANS`)
		useIndexes(true)
		before := wholeTableReads()
		// Postgres considers keeping a plan after five calls.
		for range 8 {
			exec(queue)
		}
		if wholeTableReads() != before {
			t.Fatal("queuing one change read all of media_items")
		}
		// Now a new plan has to read the whole table. A kept one still finds the
		// item by its key.
		useIndexes(false)
		exec(queue)
		kept = wholeTableReads() == before
	}
	if !kept {
		t.Error("the change queue planned its INSERT again")
	}
	var queued int
	if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM catalog_item_change_events WHERE content_id = 'item-change-plan'`).Scan(&queued); err != nil {
		t.Fatal(err)
	}
	if queued == 0 {
		t.Error("nothing was queued")
	}
}
