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
	const queue = `SELECT public.catalog_item_change_queue('added', ARRAY['item-change-plan', NULL], ARRAY[NULL, 'item-change-plan'], ARRAY[1, 1])`
	wholeTableReads := func() (n int) {
		t.Helper()
		if err := tx.QueryRow(ctx, `SELECT sum(seq_scan) FROM pg_stat_xact_user_tables WHERE relid IN ('public.media_items'::regclass, 'public.episodes'::regclass)`).Scan(&n); err != nil {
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
			t.Fatal("queuing one change read all of media_items or episodes")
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

// A plan made while the catalog is empty stays until the next ANALYZE. Every
// index looks equally cheap then, and one that doesn't start with content_id is
// read whole for each lookup once the catalog has grown.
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
	const calls = 8 // Postgres considers keeping a plan after five.
	queue := func() {
		t.Helper()
		for range calls {
			exec(`SELECT public.catalog_item_change_queue('added', ARRAY['queue-plan-show', NULL], ARRAY[NULL, 'queue-plan-episode'], ARRAY[1, 1])`)
		}
	}
	// Rolled back with everything else.
	exec(`TRUNCATE media_items, episodes CASCADE`)
	exec(`ANALYZE media_items, episodes`)
	queue()
	exec(`INSERT INTO media_items (content_id, type, title) VALUES ('queue-plan-show', 'series', 'Title')`)
	exec(`INSERT INTO seasons (content_id, series_id, season_number, title) VALUES ('queue-plan-season', 'queue-plan-show', 1, 'Title')`)
	exec(`INSERT INTO episodes (content_id, series_id, season_id, season_number, episode_number, title) VALUES ('queue-plan-episode', 'queue-plan-show', 'queue-plan-season', 1, 1, 'Title')`)
	scans := func() (byID, other int) {
		t.Helper()
		if err := tx.QueryRow(ctx, `
			SELECT sum(pg_stat_get_xact_numscans(indexrelid)) FILTER (WHERE key.attname = 'content_id'),
				sum(pg_stat_get_xact_numscans(indexrelid)) FILTER (WHERE key.attname IS DISTINCT FROM 'content_id')
					+ (SELECT sum(seq_scan) FROM pg_stat_xact_user_tables WHERE relid IN ('media_items'::regclass, 'episodes'::regclass))
			FROM pg_index LEFT JOIN pg_attribute key ON key.attrelid = indrelid AND key.attnum = indkey[0]
			WHERE indrelid IN ('media_items'::regclass, 'episodes'::regclass)`).Scan(&byID, &other); err != nil {
			t.Fatal(err)
		}
		return byID, other
	}
	byID, other := scans()
	queue()
	byIDAfter, otherAfter := scans()
	// The item, the episode and its show.
	if got := byIDAfter - byID; got != 3*calls {
		t.Errorf("%d calls looked %d rows up by content_id, want %d", calls, got, 3*calls)
	}
	if got := otherAfter - other; got != 0 {
		t.Errorf("%d calls read another index or a whole table %d times", calls, got)
	}
}
