package migrations

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// A file update can already be running the old refresh when it takes its
// first lock on the entry. Let that writer finish before changing the columns
// in either direction. The backfill must see its committed direct bitrate.
func TestEpisodeFileSortMigrationWaitsForWriterPostgres(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	schema := fmt.Sprintf("episode_file_sort_test_%d", time.Now().UnixNano())
	if _, err := pool.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE") })
	if _, err := pool.Exec(ctx, fmt.Sprintf(`
		CREATE TABLE %[1]s.media_items (LIKE public.media_items);
		CREATE TABLE %[1]s.episodes (LIKE public.episodes);
		CREATE TABLE %[1]s.episode_libraries (LIKE public.episode_libraries);
		CREATE FUNCTION %[1]s.episode_catalog_entries_episode_libraries_trigger() RETURNS trigger
			LANGUAGE plpgsql AS 'BEGIN RETURN NULL; END';
		CREATE TRIGGER trg_episode_catalog_entries_episode_libraries AFTER INSERT OR UPDATE OR DELETE
			ON %[1]s.episode_libraries FOR EACH ROW EXECUTE FUNCTION %[1]s.episode_catalog_entries_episode_libraries_trigger();
		CREATE TABLE %[1]s.media_files (media_folder_id integer, episode_id text, bitrate integer, resolution text, missing_since timestamptz);
		CREATE TABLE %[1]s.episode_catalog_entries AS TABLE public.episode_catalog_entries WITH NO DATA;
		ALTER TABLE %[1]s.episode_catalog_entries DROP COLUMN IF EXISTS file_sort_override,
			DROP COLUMN IF EXISTS direct_resolution_rank, DROP COLUMN IF EXISTS direct_bitrate;
		CREATE FUNCTION %[1]s.episode_catalog_resolution_rank(text) RETURNS integer LANGUAGE sql AS 'SELECT 2';
		INSERT INTO %[1]s.media_files VALUES (1, 'second', 1000, '720p', NULL);
		INSERT INTO %[1]s.episode_catalog_entries(media_folder_id,episode_id,sort_key,max_bitrate,max_resolution_rank) VALUES (1, 'second', 'second', 9000, 5);`, schema)); err != nil {
		t.Fatal(err)
	}

	const migration = "20261228094857_episode_direct_file_sort_keys"
	for _, down := range []bool{false, true} {
		sql := adminMigrationSQL(t, migration, schema, down)
		writer, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = writer.Rollback(context.Background()) }()
		migrationExec(t, writer, "UPDATE "+schema+".media_files SET bitrate = 3000")
		migrator, err := pool.Acquire(ctx)
		if err != nil {
			t.Fatal(err)
		}
		// The migration must read the writer's commit even when the server
		// defaults to a transaction-wide snapshot.
		if _, err := migrator.Exec(ctx, "SET default_transaction_isolation = 'repeatable read'"); err != nil {
			migrator.Release()
			t.Fatal(err)
		}
		pid := migrator.Conn().PgConn().PID()
		done := make(chan error, 1)
		go func() {
			defer migrator.Release()
			_, err := migrator.Exec(ctx, sql)
			done <- err
		}()
		for {
			var waiting bool
			if err := writer.QueryRow(ctx, "SELECT pg_backend_pid() = ANY(pg_blocking_pids($1))", pid).Scan(&waiting); err != nil {
				t.Fatal(err)
			}
			if waiting {
				break
			}
			select {
			case err := <-done:
				t.Fatalf("down=%t: migration finished ahead of the file writer (err=%v)", down, err)
			case <-time.After(10 * time.Millisecond):
			}
		}
		// The writer must still be able to enter the refresh.
		migrationExec(t, writer, "LOCK TABLE "+schema+".episode_catalog_entries IN ROW SHARE MODE NOWAIT")
		if err := writer.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if !down {
			var direct int
			if err := pool.QueryRow(ctx, "SELECT direct_bitrate FROM "+schema+".episode_catalog_entries").Scan(&direct); err != nil {
				t.Fatal(err)
			}
			if direct != 3000 {
				t.Fatalf("backfilled bitrate = %d, want 3000", direct)
			}
		}
	}
}
