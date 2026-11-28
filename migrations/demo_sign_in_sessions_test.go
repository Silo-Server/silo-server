package migrations

import (
	"slices"
	"strings"
	"testing"
)

// The demo session migration only widens what may be stored: every session
// of an existing kind, with or without a recorded origin, keeps its row, and
// a request already stored reads as not approved by a demo session. Rolling
// back ends every demo session (revoked, origin cleared so the narrower
// check holds), withdraws an uncollected approval a demo session gave, and
// leaves every other row as it was. Goose re-runs a failed migration that
// runs outside a transaction from the top, so the Up runs twice.
func TestDemoSignInSessionsMigrationPostgres(t *testing.T) {
	tx, schema := adminMigrationFixture(t)
	migrationExec(t, tx, `
		CREATE TABLE auth_sessions (
			id text PRIMARY KEY,
			opened_via text CONSTRAINT auth_sessions_opened_via_check
				CHECK (opened_via IN ('password', 'provider', 'device_login', 'app_key', 'impersonation')),
			via_device_sign_in boolean,
			revoked_at timestamptz,
			CONSTRAINT auth_sessions_opened_via_matches_flag
				CHECK (opened_via IS NULL OR via_device_sign_in IS NULL OR via_device_sign_in = (opened_via = 'device_login')));
		INSERT INTO auth_sessions (id, opened_via, via_device_sign_in) VALUES
			('password', 'password', false), ('provider', 'provider', false), ('device', 'device_login', true),
			('key', 'app_key', false), ('acting', 'impersonation', false),
			('none', NULL, NULL), ('flag-only', NULL, true), ('flag-false', NULL, false);
		INSERT INTO auth_sessions (id, opened_via, via_device_sign_in, revoked_at) VALUES ('ended', 'password', false, '2026-01-01T00:00:00Z');
		CREATE TABLE device_login_requests (id text PRIMARY KEY, status text NOT NULL, updated_at timestamptz);
		INSERT INTO device_login_requests (id, status) VALUES ('old-approved', 'approved'), ('old-pending', 'pending');`)
	const migration = "20261128214539_record_demo_sign_in_sessions"
	sessions := func() []string {
		t.Helper()
		rows, err := tx.Query(t.Context(), `SELECT id || ' ' || COALESCE(opened_via, '-') || ' ' || COALESCE(via_device_sign_in::text, '-') || ' ' ||
			CASE WHEN revoked_at IS NULL THEN 'live' WHEN revoked_at = '2026-01-01T00:00:00Z' THEN 'ended' ELSE 'revoked' END
			FROM auth_sessions ORDER BY id`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var row string
			if err := rows.Scan(&row); err != nil {
				t.Fatal(err)
			}
			out = append(out, row)
		}
		return out
	}
	before := sessions()

	for range 2 {
		migrationExec(t, tx, adminMigrationSQL(t, migration, schema, false))
	}
	if got := sessions(); !slices.Equal(got, before) {
		t.Fatalf("the Up changed stored sessions:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(before, "\n"))
	}
	var demoApprovals int
	if err := tx.QueryRow(t.Context(), `SELECT count(*) FROM device_login_requests WHERE approved_by_demo_session`).Scan(&demoApprovals); err != nil || demoApprovals != 0 {
		t.Fatalf("stored requests read as approved by a demo session: %d (%v)", demoApprovals, err)
	}
	// A demo session is stored with the flag false; the flag check refuses
	// it marked as a device sign-in.
	migrationExec(t, tx, `INSERT INTO auth_sessions (id, opened_via, via_device_sign_in) VALUES ('demo', 'demo', false), ('demo-device', 'demo', false);
		INSERT INTO device_login_requests (id, status, approved_by_demo_session) VALUES
			('demo-approved', 'approved', true), ('demo-collected', 'consumed', true);`)
	requireMigrationSQLState(t, tx, `INSERT INTO auth_sessions (id, opened_via, via_device_sign_in) VALUES ('demo-flagged', 'demo', true)`, "23514")

	migrationExec(t, tx, adminMigrationSQL(t, migration, schema, true))
	want := append(slices.Clone(before), "demo - false revoked", "demo-device - false revoked")
	slices.Sort(want)
	if got := sessions(); !slices.Equal(got, want) {
		t.Fatalf("after rollback:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	requireMigrationSQLState(t, tx, `INSERT INTO auth_sessions (id, opened_via) VALUES ('demo-again', 'demo')`, "23514")
	rows, err := tx.Query(t.Context(), `SELECT id || ' ' || status FROM device_login_requests ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	var requests []string
	for rows.Next() {
		var row string
		if err := rows.Scan(&row); err != nil {
			t.Fatal(err)
		}
		requests = append(requests, row)
	}
	rows.Close()
	wantRequests := []string{"demo-approved denied", "demo-collected consumed", "old-approved approved", "old-pending pending"}
	if !slices.Equal(requests, wantRequests) {
		t.Fatalf("requests after rollback = %v, want %v", requests, wantRequests)
	}
	var left int
	if err := tx.QueryRow(t.Context(), `SELECT count(*) FROM information_schema.columns
		WHERE table_schema = $1 AND column_name = 'approved_by_demo_session'`, schema).Scan(&left); err != nil || left != 0 {
		t.Fatalf("after rollback %d approved_by_demo_session columns remain (%v)", left, err)
	}
}
