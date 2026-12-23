package scanner

import (
	"context"
	"testing"
)

func TestLargeImportRefreshesPlannerStatisticsDB(t *testing.T) {
	pool := newScannerTestPool(t)
	l := newBatchedScanLibrary(t, pool, "series", batchedScanFiles, 2)
	l.scanner.statisticsMinFiles = len(batchedScanFiles)
	// The refresh skips a table autovacuum is busy with, and autovacuum's own
	// ANALYZE would look like the scan's.
	setAutovacuum := func(ctx context.Context, action string) {
		t.Helper()
		if _, err := pool.Exec(ctx, `ALTER TABLE media_files `+action); err != nil {
			t.Fatalf("%s: %v", action, err)
		}
	}
	setAutovacuum(t.Context(), `SET (autovacuum_enabled = false)`)
	t.Cleanup(func() { setAutovacuum(context.Background(), `RESET (autovacuum_enabled)`) })
	// What Postgres records for a table no one has filled yet.
	forget := func() {
		t.Helper()
		if _, err := pool.Exec(t.Context(),
			`UPDATE pg_class SET reltuples = 0 WHERE oid = 'media_files'::regclass`); err != nil {
			t.Fatalf("reset row estimate: %v", err)
		}
	}
	estimate := func() (rows float64) {
		t.Helper()
		if err := pool.QueryRow(t.Context(),
			`SELECT reltuples FROM pg_class WHERE oid = 'media_files'::regclass`).Scan(&rows); err != nil {
			t.Fatalf("read row estimate: %v", err)
		}
		return rows
	}

	forget()
	l.scan("import")
	if got := estimate(); got < float64(len(batchedScanFiles)) {
		t.Fatalf("row estimate after the import = %v, want at least %d", got, len(batchedScanFiles))
	}

	forget()
	l.scan("rescan")
	if got := estimate(); got != 0 {
		t.Fatalf("an unchanged rescan analyzed media_files (row estimate %v)", got)
	}
}
