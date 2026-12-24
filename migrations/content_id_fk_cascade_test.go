package migrations

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
)

// TestContentIDFamilyFKsCascadeOnUpdatePostgres guards the online re-id
// (silo_rename_content_id): every foreign key referencing media_items, seasons
// or episodes must carry ON UPDATE CASCADE, or renaming an item with rows in
// that table fails with a foreign key violation (#933). A new table that
// references the family must declare the cascade itself. Runs against a fully
// migrated database, as the DB pins job provides.
func TestContentIDFamilyFKsCascadeOnUpdatePostgres(t *testing.T) {
	conn := migratedContentIDFamilyConn(t)
	rows, err := conn.Query(t.Context(), `SELECT con.conrelid::regclass::text || '.' || con.conname
FROM pg_constraint con
WHERE con.contype = 'f'
  AND con.confrelid IN ('media_items'::regclass, 'seasons'::regclass, 'episodes'::regclass)
  AND con.confupdtype <> 'c'
ORDER BY 1`)
	if err != nil {
		t.Fatal(err)
	}
	missing, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	if len(missing) > 0 {
		t.Fatalf("content_id-family foreign keys without ON UPDATE CASCADE: %s", strings.Join(missing, ", "))
	}
}

// TestContentIDFamilyReferencesUseCCollationPostgres guards the content ID
// collation (docs/architecture/deterministic-content-id.md): every column with
// a foreign key to a text column of media_items, seasons or episodes must be
// COLLATE "C", as the column it references is. Across two collations a join on
// content_id cannot use the referencing table's index, so a NOT EXISTS against
// it filters a scan of the whole table for each outer row. A new table that
// references the family must declare the collation itself.
func TestContentIDFamilyReferencesUseCCollationPostgres(t *testing.T) {
	conn := migratedContentIDFamilyConn(t)
	rows, err := conn.Query(t.Context(), `SELECT DISTINCT con.conrelid::regclass::text || '.' || a.attname
FROM pg_constraint con
CROSS JOIN LATERAL unnest(con.conkey, con.confkey) AS k(attnum, refnum)
JOIN pg_attribute a ON a.attrelid = con.conrelid AND a.attnum = k.attnum
JOIN pg_attribute r ON r.attrelid = con.confrelid AND r.attnum = k.refnum
WHERE con.contype = 'f'
  AND con.confrelid IN ('media_items'::regclass, 'seasons'::regclass, 'episodes'::regclass)
  AND r.attcollation <> 0
  AND (a.attcollation <> r.attcollation OR r.attcollation <> 'pg_catalog."C"'::regcollation)
ORDER BY 1`)
	if err != nil {
		t.Fatal(err)
	}
	wrong, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	if len(wrong) > 0 {
		t.Fatalf("content_id-family references without COLLATE \"C\": %s", strings.Join(wrong, ", "))
	}
}

// TestContentIDRenameSkipsProgressScanPostgres guards the speed of matching a
// new title. silo_rename_content_ids runs once per match and looks up
// user_watch_progress by title alone, which no index leads with. PostgreSQL
// would read the whole table on a server with many profiles, so the function
// rules that out for a single title. A migration that redefines the function
// can lose this without any error. The high random_page_cost makes PostgreSQL
// prefer the full scan here too, whatever the size of the table.
func TestContentIDRenameSkipsProgressScanPostgres(t *testing.T) {
	conn := migratedContentIDFamilyConn(t)
	tx, err := conn.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err := tx.Exec(t.Context(), `
WITH u AS (
	INSERT INTO users (username, role) VALUES ('rename-scan', 'user') RETURNING id
)
INSERT INTO user_watch_progress (user_id, profile_id, media_item_id, position_seconds, duration_seconds, completed, updated_at)
SELECT id, 'rename-scan', 'rename-scan-old', 1, 1, true, now() FROM u`); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(t.Context(), `SET LOCAL random_page_cost = 1000`); err != nil {
		t.Fatal(err)
	}
	fullScans := func() (n int64) {
		if err := tx.QueryRow(t.Context(), `SELECT seq_scan FROM pg_stat_xact_user_tables WHERE relid = 'user_watch_progress'::regclass`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	before := fullScans()
	if _, err := tx.Exec(t.Context(), `SELECT silo_rename_content_ids(ARRAY['rename-scan-old'], ARRAY['rename-scan-new'])`); err != nil {
		t.Fatal(err)
	}
	if n := fullScans() - before; n > 0 {
		t.Fatalf("silo_rename_content_ids read all of user_watch_progress %d times", n)
	}
	var moved int
	if err := tx.QueryRow(t.Context(), `SELECT count(*) FROM user_watch_progress WHERE media_item_id = 'rename-scan-new'`).Scan(&moved); err != nil {
		t.Fatal(err)
	}
	if moved != 1 {
		t.Fatalf("moved %d progress rows, want 1", moved)
	}

	// A series that moves its episodes along passes many ids at once. One full
	// scan is faster there, so the choice stays with PostgreSQL.
	before = fullScans()
	if _, err := tx.Exec(t.Context(), `SELECT silo_rename_content_ids(ARRAY['rename-scan-new', 'rename-scan-a'], ARRAY['rename-scan-old', 'rename-scan-b'])`); err != nil {
		t.Fatal(err)
	}
	if fullScans() == before {
		t.Fatal("a rename of several ids was kept from reading user_watch_progress in one scan")
	}
}

// migratedContentIDFamilyConn connects to the fully migrated database the DB
// pins job provides.
func migratedContentIDFamilyConn(t *testing.T) *pgx.Conn {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	conn, err := pgx.Connect(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close(context.Background()) })
	var migrated bool
	if err := conn.QueryRow(t.Context(), "SELECT to_regclass('public.media_items') IS NOT NULL").Scan(&migrated); err != nil {
		t.Fatal(err)
	}
	if !migrated {
		t.Skip("database is not migrated")
	}
	return conn
}
