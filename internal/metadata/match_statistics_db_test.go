package metadata_test

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/metadata"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/scanner"
)

// oneFileQueue holds one file for each pass.
type oneFileQueue struct {
	metadata.MovieFileClaimer
	claimed bool
}

func (q *oneFileQueue) ClaimByFolderAndPathPrefix(_ context.Context, folderID int, _ string, _ int, _ time.Time) ([]models.MovieMatchJob, error) {
	q.claimed = !q.claimed
	if !q.claimed {
		return nil, nil
	}
	return []models.MovieMatchJob{{File: &models.MediaFile{ID: 1, MediaFolderID: folderID}}}, nil
}

// A scan ends before its titles are matched. Nothing but matching can then
// tell Postgres about them, and the next scan joins them.
func TestMatchingRefreshesStatisticsDB(t *testing.T) {
	ctx := t.Context()
	config := scanCostClone(t)
	config.MaxConns = 1 // one session, so the test can have it report its changes
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	files := scanner.NewFileRepository(pool)
	service := metadata.NewMetadataService(nil, nil, nil, catalog.NewItemRepository(pool), nil, nil, nil, nil,
		catalog.NewFolderRepository(pool), nil, files, nil, nil, nil)
	worker := metadata.NewMatchWorker(service, files, 1, 10, 0)
	worker.SetMovieFileClaimer(&oneFileQueue{})

	// The file of a disabled library needs no provider.
	var folderID int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('movies', 'Movies', false) RETURNING id`).Scan(&folderID); err != nil {
		t.Fatal(err)
	}
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`ALTER TABLE media_items SET (autovacuum_enabled = false)`)
	addTitles := func(total int) {
		t.Helper()
		exec(`INSERT INTO media_items (content_id, type, title)
			SELECT 'title-' || n, 'movie', 'Title' FROM generate_series((SELECT count(*) + 1 FROM media_items), $1::int) n`, total)
	}
	countedAfterMatching := func() (titles float64) {
		t.Helper()
		if _, err := worker.ProcessAllByFolderAndPathPrefix(ctx, folderID, "/movies", time.Now()); err != nil {
			t.Fatal(err)
		}
		if err := pool.QueryRow(ctx, `SELECT reltuples FROM pg_class WHERE oid = 'media_items'::regclass`).Scan(&titles); err != nil {
			t.Fatal(err)
		}
		return titles
	}

	// The second time, Postgres has already counted the titles of an import.
	for _, titles := range []int{2000, 10000} {
		addTitles(titles)
		if counted := countedAfterMatching(); counted < float64(titles) {
			t.Errorf("Postgres counts %.0f titles after matching, want %d", counted, titles)
		}
	}

	// Matching updates every title. The next import fills the space that frees,
	// and Postgres only hears of it from the session's report.
	exec(`UPDATE media_items SET title = 'Matched'`)
	countedAfterMatching()
	exec(`VACUUM media_items`)
	addTitles(20500)
	exec(`SELECT pg_stat_force_next_flush()`)
	if counted := countedAfterMatching(); counted < 20500 {
		t.Errorf("Postgres counts %.0f titles after refilling freed space, want 20500", counted)
	}

	// A table someone has locked exclusively doesn't hold up the others. Nor does
	// a lock in another database, where a copy of a table has the same OID.
	lock := func(config *pgx.ConnConfig, table string) (unlock func()) {
		t.Helper()
		conn, err := pgx.ConnectConfig(ctx, config)
		if err != nil {
			t.Fatal(err)
		}
		unlock = func() { _ = conn.Close(context.Background()) }
		t.Cleanup(unlock)
		if _, err := conn.Exec(ctx, `BEGIN; LOCK TABLE `+table+` IN ACCESS EXCLUSIVE MODE`); err != nil {
			t.Fatal(err)
		}
		return unlock
	}
	unlockSeasons := lock(config.ConnConfig, "seasons")
	unlockCopy := lock(scanCostClone(t).ConnConfig, "media_items")
	addTitles(42000)
	exec(`SELECT pg_stat_force_next_flush()`)
	if counted := countedAfterMatching(); counted < 41000 {
		t.Errorf("Postgres counts %.0f titles while other tables are locked, want about 42000", counted)
	}
	unlockSeasons()
	unlockCopy()

	// A queue fills and drains all the time and stays small. Analyzing it for
	// that would never end.
	exec(`DELETE FROM media_items WHERE ctid <> (SELECT max(ctid) FROM media_items)`)
	exec(`VACUUM ANALYZE media_items`)
	analyzed := func() (count int) {
		t.Helper()
		if err := pool.QueryRow(ctx, `SELECT pg_stat_get_analyze_count('media_items'::regclass)`).Scan(&count); err != nil {
			t.Fatal(err)
		}
		return count
	}
	before := analyzed()
	addTitles(300)
	exec(`DELETE FROM media_items WHERE ctid <> (SELECT max(ctid) FROM media_items)`)
	exec(`SELECT pg_stat_force_next_flush()`)
	countedAfterMatching()
	if after := analyzed(); after != before {
		t.Errorf("matching analyzed a drained table %d times", after-before)
	}
}
