package historyimport

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func queueTestPool(t *testing.T, seedDuplicates bool) *pgxpool.Pool {
	t.Helper()
	pool := queueTestPoolBeforePersonalMigration(t, seedDuplicates)
	applyPersonalQueueMigration(t, pool)
	return pool
}

func applyPersonalQueueMigration(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	migration, err := os.ReadFile("../../migrations/sql/20260905204703_add_personal_history_import_durability.sql")
	if err != nil {
		t.Fatal(err)
	}
	up, _, _ := strings.Cut(string(migration), "-- +goose Down")
	if _, err = pool.Exec(t.Context(), up); err != nil {
		t.Fatal(err)
	}
	// Later run columns that the queue writes on every admission.
	for _, file := range []string{"20261017042553_add_history_import_run_played_since.sql", "20261109104259_add_history_import_run_checkpoints.sql"} {
		migration, err = os.ReadFile("../../migrations/sql/" + file)
		if err != nil {
			t.Fatal(err)
		}
		up, _, _ = strings.Cut(string(migration), "-- +goose Down")
		if _, err = pool.Exec(t.Context(), up); err != nil {
			t.Fatal(err)
		}
	}
}

func queueTestPoolBeforePersonalMigration(t *testing.T, seedDuplicates bool) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	admin, err := pgxpool.New(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(admin.Close)
	schema := fmt.Sprintf("history_queue_%d", time.Now().UnixNano())
	quoted := pgx.Identifier{schema}.Sanitize()
	if _, err = admin.Exec(t.Context(), "CREATE SCHEMA "+quoted); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = admin.Exec(context.Background(), "DROP SCHEMA "+quoted+" CASCADE") })
	config, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	config.ConnConfig.RuntimeParams["search_path"] = schema + ",public"
	pool, err := pgxpool.NewWithConfig(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	_, err = pool.Exec(t.Context(), `CREATE TABLE history_import_user_mappings(id integer PRIMARY KEY);
 INSERT INTO history_import_user_mappings VALUES(1),(2);
 CREATE TABLE history_import_runs (
 id text PRIMARY KEY,user_id integer NOT NULL DEFAULT 1,profile_id text NOT NULL DEFAULT 'p',
 source_type text NOT NULL DEFAULT 'plex',connection_mode text NOT NULL DEFAULT 'admin_token',
 status text NOT NULL CONSTRAINT history_import_runs_status_check CHECK (status IN ('queued','running','completed','failed','cancelled')),
 mapping_id integer REFERENCES history_import_user_mappings(id) ON DELETE SET NULL,
 fetched integer NOT NULL DEFAULT 0,matched integer NOT NULL DEFAULT 0,unmatched integer NOT NULL DEFAULT 0,
 progress_updated integer NOT NULL DEFAULT 0,history_created integer NOT NULL DEFAULT 0,
 watchlist_added integer NOT NULL DEFAULT 0,favorites_imported integer NOT NULL DEFAULT 0,ratings_imported integer NOT NULL DEFAULT 0,skipped integer NOT NULL DEFAULT 0,
 warnings jsonb NOT NULL DEFAULT '[]',unmatched_samples jsonb NOT NULL DEFAULT '[]',error_message text,
 created_at timestamptz NOT NULL DEFAULT now(),started_at timestamptz,completed_at timestamptz,last_heartbeat_at timestamptz
 )`)
	if err != nil {
		t.Fatal(err)
	}
	if seedDuplicates {
		if _, err = pool.Exec(t.Context(), `INSERT INTO history_import_runs(id,status,mapping_id) VALUES('legacy-a','queued',1),('legacy-b','running',1)`); err != nil {
			t.Fatal(err)
		}
	}
	migration, err := os.ReadFile("../../migrations/sql/20260905195839_add_history_import_durable_queue.sql")
	if err != nil {
		t.Fatal(err)
	}
	up, _, _ := strings.Cut(string(migration), "-- +goose Down")
	if _, err = pool.Exec(t.Context(), up); err != nil {
		t.Fatal(err)
	}
	return pool
}
