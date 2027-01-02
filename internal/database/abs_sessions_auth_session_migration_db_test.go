package database

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/migrations"
)

// An Audiobookshelf sign-in made before tokens recorded their login session
// stays signed in, under a listed login session of its own that covers the
// tokens still in use and lasts as long as one an older server may renew, and
// has a family, which ties playback to it; the old session, which ended nothing, goes. A sign-in that is
// already over gets none, and other apps' sessions stay as they were, also
// one that reports the same device name. Running the migration again, as goose
// does when recording it failed, changes nothing. It takes several seconds
// because it migrates a database of its own.
func TestABSSessionsAuthSessionMigrationDB(t *testing.T) {
	const before, after = 20261227083827, 20261228202904
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	name := fmt.Sprintf("silo_abs_login_migration_%d", time.Now().UnixNano())
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+pgx.Identifier{name}.Sanitize()); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if _, err := admin.Exec(context.Background(), "DROP DATABASE "+pgx.Identifier{name}.Sanitize()+" WITH (FORCE)"); err != nil {
			t.Error(err)
		}
	}()
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.Database = name
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	provider, err := newMigrationProvider(pool, migrations.FS, "sql")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = provider.Close() }()
	if _, err := provider.UpTo(ctx, before); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO users (id, username, email, password_hash, role) VALUES (1, 'reader', 'reader@example.test', 'x', 'user');
		INSERT INTO auth_sessions (id, user_id, device_name, expires_at) VALUES
			('old', 1, 'abs-compat', now() + interval '1 day'), ('web', 1, 'Firefox', now() + interval '1 day');
		INSERT INTO auth_sessions (id, user_id, device_name, ip_address, expires_at) VALUES
			('namesake', 1, 'abs-compat', '192.0.2.1', now() + interval '1 day');
		INSERT INTO abs_sessions (user_id, token_hash, device_id, token_type, family_id, created_at, expires_at, revoked_at) VALUES
			(1, 'family-first', 'd', 'refresh', 'fam', now() - interval '9 days', now() + interval '21 days', now()),
			(1, 'family-access', 'd', 'access', 'fam', now() - interval '1 day', now() + interval '1 hour', NULL),
			(1, 'family-refresh', 'd', 'refresh', 'fam', now() - interval '27 days', now() + interval '3 days', NULL),
			(1, 'legacy-access', 'd', 'access', NULL, now() - interval '2 days', now() + interval '1 hour', NULL),
			(1, 'legacy-refresh', 'd', 'refresh', NULL, now() - interval '2 days', now() + interval '28 days', NULL),
			(1, 'ended', 'd', 'refresh', 'gone', now() - interval '3 days', now() + interval '27 days', now()),
			(1, 'expired', 'd', 'refresh', 'late', now() - interval '40 days', now() - interval '10 days', NULL)`); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := provider.UpTo(ctx, after); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `DELETE FROM goose_db_version WHERE version_id = $1`, after); err != nil {
			t.Fatal(err)
		}
	}

	link := map[string]string{}
	var encoded []byte
	if err := pool.QueryRow(ctx, `SELECT json_object_agg(token_hash, COALESCE(auth_session_id, '')) FROM abs_sessions`).Scan(&encoded); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(encoded, &link); err != nil {
		t.Fatal(err)
	}
	family, legacy := link["family-refresh"], link["legacy-refresh"]
	if family == "" || legacy == "" || family == legacy {
		t.Fatalf("live sign-ins' sessions = %q and %q, want one each", family, legacy)
	}
	for token, want := range map[string]string{"family-first": "", "family-access": family, "legacy-access": legacy, "ended": "", "expired": ""} {
		if link[token] != want {
			t.Errorf("%s: session %q, want %q", token, link[token], want)
		}
	}
	var families []string
	if err := pool.QueryRow(ctx, `SELECT array_agg(COALESCE(family_id, '') ORDER BY token_hash) FROM abs_sessions
		WHERE auth_session_id IS NOT NULL`).Scan(&families); err != nil {
		t.Fatal(err)
	}
	if want := []string{"fam", "fam", legacy, legacy}; !slices.Equal(families, want) {
		t.Errorf("families of the live sign-ins' tokens = %q, want %q", families, want)
	}
	rows, err := pool.Query(ctx, `SELECT s.id FROM auth_sessions s WHERE s.revoked_at IS NULL AND s.user_id = 1
		AND (s.expires_at > now() + interval '29 days' OR NOT EXISTS (SELECT 1 FROM abs_sessions a WHERE a.auth_session_id = s.id))`)
	if err != nil {
		t.Fatal(err)
	}
	live, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, id := range live {
		got[id] = true
	}
	if len(live) != 4 || !got["web"] || !got["namesake"] || !got[family] || !got[legacy] {
		t.Errorf("live login sessions = %v, want web, namesake, %s and %s", live, family, legacy)
	}
}
