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

// A plan made while the catalog is empty stays until the next ANALYZE. It has
// to look items and episodes up by ID, not walk an index for each of them.
func TestItemChangeQueuePlanFromAnEmptyCatalogDB(t *testing.T) {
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
	// Rolled back with everything else.
	exec(`TRUNCATE media_items, episodes CASCADE`)
	exec(`ANALYZE media_items, episodes`)
	queue := func(n int) {
		t.Helper()
		exec(fmt.Sprintf(`DO $$ BEGIN FOR i IN 1..%d LOOP
			PERFORM public.catalog_item_change_queue('added', ARRAY['queue-plan-' || i], NULL, ARRAY[1]);
			PERFORM public.catalog_item_change_queue('added', NULL, ARRAY['queue-plan-' || i], ARRAY[1]);
		END LOOP; END $$`, n))
	}
	indexEntries := func() (n int) {
		t.Helper()
		if err := tx.QueryRow(ctx, `SELECT sum(pg_stat_get_xact_tuples_returned(indexrelid)) FROM pg_index
			WHERE indrelid IN ('media_items'::regclass, 'episodes'::regclass)`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	queue(8)
	const titles, calls = 1000, 20
	exec(fmt.Sprintf(`INSERT INTO media_items (content_id, type, title) SELECT 'queue-plan-' || n, 'movie', 'Title' FROM generate_series(1, %d) n`, titles))
	exec(`INSERT INTO media_items (content_id, type, title) VALUES ('queue-plan-show', 'series', 'Title')`)
	exec(`INSERT INTO seasons (content_id, series_id, season_number, title) VALUES ('queue-plan-season', 'queue-plan-show', 1, 'Title')`)
	exec(fmt.Sprintf(`INSERT INTO episodes (content_id, series_id, season_id, season_number, episode_number, title)
		SELECT 'queue-plan-' || n, 'queue-plan-show', 'queue-plan-season', 1, n, 'Title' FROM generate_series(1, %d) n`, titles))
	before := indexEntries()
	queue(calls)
	// One entry for each movie, and two for each episode and its show.
	if read := indexEntries() - before; read > 10*calls {
		t.Errorf("queuing %d movies and %d episodes read %d index entries of a catalog that grew since the plan was made", calls, calls, read)
	}
}
