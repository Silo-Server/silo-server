package scanner

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/database/pglock"
)

// Outdated statistics make the next scan read a whole index for every file. A
// rule that fires too easily would analyze a large library in every small scan,
// or on every server at once. Takes about a second: every insert maintains all
// indexes of the file table.
func TestImportStatisticsFollowChangesDB(t *testing.T) {
	ctx := t.Context()
	pool := newScannerTestPool(t)
	folderID := seedDeadRootTestFolder(t, pool, "movies", "Import statistics")
	// One session, so its own flush publishes every change.
	writer, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Release()
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := writer.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	// Autovacuum would do the same work now and then.
	exec(`ALTER TABLE media_files SET (autovacuum_enabled = false)`)
	t.Cleanup(func() {
		_, _ = pool.Exec(context.WithoutCancel(ctx), `ALTER TABLE media_files RESET (autovacuum_enabled)`)
	})
	exec(`ANALYZE ` + strings.Join(importTables, ", "))
	counted := func() (rows int) {
		t.Helper()
		if err := pool.QueryRow(ctx, `SELECT reltuples FROM pg_class WHERE oid = 'media_files'::regclass`).Scan(&rows); err != nil {
			t.Fatal(err)
		}
		return rows
	}
	added := 0
	add := func(files int) {
		t.Helper()
		exec(`INSERT INTO media_files (media_folder_id, file_path, file_size)
			SELECT $1, $2 || n || '.mkv', n FROM generate_series(1, $3::int) n`,
			folderID, fmt.Sprintf("/test/import-statistics-%d-%d/", time.Now().UnixNano(), added), files)
		added += files
	}
	statistics := NewImportStatistics(pool, nil)
	refresh := func(wantChecked bool, want int, step string) {
		t.Helper()
		exec(`SELECT pg_stat_force_next_flush()`)
		checked, err := statistics.analyzeChanged(ctx)
		if err != nil {
			t.Fatalf("%s: %v", step, err)
		}
		if checked != wantChecked {
			t.Errorf("%s: checked = %t, want %t", step, checked, wantChecked)
		}
		if got := counted(); got != want {
			t.Errorf("%s: Postgres counts %d files, want %d", step, got, want)
		}
	}

	before := counted()
	add(before + 2*importStatisticsMin)
	grown := before + added
	refresh(true, grown, "a first import")
	add(importStatisticsMin)
	refresh(true, grown, "a few files more")

	lock, acquired, err := pglock.TryAcquire(ctx, pool, importStatisticsLock)
	if err != nil || !acquired {
		t.Fatalf("take the lock as another server: %t, %v", acquired, err)
	}
	add(grown)
	refresh(false, grown, "while another server analyzes")
	if err := lock.Release(ctx); err != nil {
		t.Fatal(err)
	}
	refresh(true, before+added, "after the other server")

	// The update makes up for files that other tests left in the table.
	exec(`UPDATE media_files SET file_size = file_size + 1 WHERE media_folder_id = $1`, folderID)
	exec(`DELETE FROM media_files WHERE media_folder_id = $1`, folderID)
	refresh(true, before, "after the files left")

	// Storage too slow for the time limit: sampling a row takes longer than it.
	slow := func(seconds string) {
		t.Helper()
		exec(`CREATE OR REPLACE FUNCTION import_statistics_slow(text) RETURNS text LANGUAGE plpgsql IMMUTABLE AS 'BEGIN PERFORM pg_sleep(` + seconds + `); RETURN $1; END'`)
	}
	slow("0")
	exec(`CREATE INDEX import_statistics_slow ON media_files (import_statistics_slow(file_path))`)
	t.Cleanup(func() {
		_, _ = pool.Exec(context.WithoutCancel(ctx), `DROP FUNCTION IF EXISTS import_statistics_slow(text) CASCADE`)
	})
	add(before + 2*importStatisticsMin)
	exec(`SELECT pg_stat_force_next_flush()`)
	slow("0.2")
	canceled, cancel := context.WithCancel(ctx)
	time.AfterFunc(100*time.Millisecond, cancel)
	if _, err := statistics.analyzeChanged(canceled); err == nil {
		t.Fatal("the canceled refresh finished")
	}
	// A larger table comes after media_files, and gets no turn before the limit.
	exec(`INSERT INTO skipped_media_roots (media_folder_id, root_path, reason, sample_file_path, file_count)
		SELECT $1, '/test/import-statistics/' || n, 'no_provider_id', '', 1 FROM generate_series(1, $2::int) n`, folderID, 2*importStatisticsMin)
	exec(`SELECT pg_restore_relation_stats('schemaname', 'public', 'relname', 'skipped_media_roots', 'relpages', 1000000, 'reltuples', 0::real), pg_stat_force_next_flush()`)
	t.Cleanup(func() {
		_, _ = pool.Exec(context.WithoutCancel(ctx), `DELETE FROM skipped_media_roots WHERE media_folder_id = $1`, folderID)
		_, _ = pool.Exec(context.WithoutCancel(ctx), `ANALYZE skipped_media_roots`)
	})
	limited, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	if checked, err := statistics.analyzeChanged(limited); err == nil {
		t.Fatal("the refresh after a canceled one did not try, or finished in time")
	} else if checked {
		t.Error("a refresh that ran out of time counts as complete, so the tables left wait for more files")
	}
	slow("0")
	refresh(true, before, "right after the time limit")
	var roots int
	if err := pool.QueryRow(ctx, `SELECT reltuples FROM pg_class WHERE oid = 'skipped_media_roots'::regclass`).Scan(&roots); err != nil {
		t.Fatal(err)
	}
	if roots < 2*importStatisticsMin {
		t.Errorf("Postgres counts %d skipped roots after the next refresh, want at least %d: the table was held back for another one's time limit", roots, 2*importStatisticsMin)
	}
	add(before + 2*importStatisticsMin)
	refresh(true, before+2*(before+2*importStatisticsMin), "with twice the changes")
}

// Without a connection the refresh learns nothing about the tables, so the next
// one must not wait for 200 more files.
func TestImportStatisticsRetryWithoutAConnectionDB(t *testing.T) {
	pool := newScannerTestPool(t)
	statistics := NewImportStatistics(pool, nil)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if checked, err := statistics.analyzeChanged(ctx); err == nil || checked {
		t.Fatalf("a refresh that could not read the tables: checked = %t, err = %v", checked, err)
	}
}

// A session keeps its row counts to itself for up to a second, so the last
// refresh of an import that ends in a burst has to ask for them. A check in the
// middle of that burst must not take the last one's turn either.
func TestImportStatisticsCountTheLastBurstDB(t *testing.T) {
	ctx := t.Context()
	pool := newScannerTestPool(t)
	folderID := seedDeadRootTestFolder(t, pool, "movies", "Last burst")
	writer, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	release := sync.OnceFunc(writer.Release)
	defer release()
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := writer.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`ALTER TABLE media_files SET (autovacuum_enabled = false)`)
	t.Cleanup(func() {
		_, _ = pool.Exec(context.WithoutCancel(ctx), `ALTER TABLE media_files RESET (autovacuum_enabled)`)
	})
	exec(`SELECT pg_stat_force_next_flush()`)
	exec(`ANALYZE media_files`)
	// This report starts the second in which the session stays silent.
	exec(`SELECT pg_stat_force_next_flush()`)
	count := func(query string) (rows int) {
		t.Helper()
		if err := pool.QueryRow(ctx, query).Scan(&rows); err != nil {
			t.Fatal(err)
		}
		return rows
	}
	want := 2*count(`SELECT count(*) FROM media_files`) + 300

	var files atomic.Int64
	statistics := NewImportStatistics(pool, files.Load)
	stop := statistics.Watch(ctx)
	exec(`INSERT INTO media_files (media_folder_id, file_path, file_size)
		SELECT $1, $2 || n || '.mkv', n FROM generate_series(1, $3::int - (SELECT count(*) FROM media_files)) n`,
		folderID, fmt.Sprintf("/test/last-burst-%d/", time.Now().UnixNano()), want)
	files.Store(200)
	statistics.refresh(ctx, false)
	files.Store(300)
	release()
	stop()
	if got := count(`SELECT reltuples FROM pg_class WHERE oid = 'media_files'::regclass`); got != want {
		t.Errorf("Postgres counts %d files after the import, want %d", got, want)
	}
}
