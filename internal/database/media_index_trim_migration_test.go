package database

import (
	"context"
	"maps"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
)

// TestMediaIndexTrimRestoresAndReplacesPostgres takes the trimmed indexes back
// and forth, retrying each direction as goose does after an interrupted run:
// neither may rebuild what it has built.
func TestMediaIndexTrimRestoresAndReplacesPostgres(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	db := stdlib.OpenDBFromPool(pool)
	t.Cleanup(func() { _ = db.Close() })

	indexes := func() map[string]uint32 {
		rows, err := pool.Query(ctx, `
			SELECT c.relname, c.oid FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid
			WHERE i.indisvalid AND i.indrelid IN ('public.media_files'::regclass, 'public.episode_catalog_entries'::regclass)`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		found := map[string]uint32{}
		for rows.Next() {
			var name string
			var oid uint32
			if err := rows.Scan(&name, &oid); err != nil {
				t.Fatal(err)
			}
			found[name] = oid
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return found
	}
	trimmed := indexes()
	t.Cleanup(func() {
		if err := trimMediaIndexes(context.Background(), db); err != nil {
			t.Errorf("leaving the indexes as migrated: %v", err)
		}
	})

	for range 2 {
		if err := restoreMediaIndexes(ctx, db); err != nil {
			t.Fatal(err)
		}
	}
	restored := indexes()
	for _, index := range mediaTrimmedIndexes {
		if restored[index.name] == 0 || index.replacement != "" && restored[index.replacement] != 0 {
			t.Errorf("after the rollback %s exists %v and %s exists %v", index.name, restored[index.name] != 0, index.replacement, restored[index.replacement] != 0)
		}
	}
	if err := trimMediaIndexes(ctx, db); err != nil {
		t.Fatal(err)
	}
	built := indexes()
	if err := trimMediaIndexes(ctx, db); err != nil {
		t.Fatal(err)
	}
	if again := indexes(); !maps.Equal(again, built) {
		t.Error("a retry rebuilt indexes the first run built")
	}
	if len(built) != len(trimmed) {
		t.Errorf("%d indexes after a rollback and upgrade, %d before", len(built), len(trimmed))
	}

	// The audiobook scan matches paths that differ only in case; without an
	// index it reads every file for every book.
	var plan []string
	if err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SET LOCAL enable_seqscan = off`); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `EXPLAIN SELECT id FROM media_files WHERE lower(file_path) = lower('/a')`)
		if err != nil {
			return err
		}
		plan, err = pgx.CollectRows(rows, pgx.RowTo[string])
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(plan, "\n"), "idx_media_files_lower_file_path") {
		t.Errorf("the case-insensitive path lookup cannot use its index:\n%s", strings.Join(plan, "\n"))
	}
}
