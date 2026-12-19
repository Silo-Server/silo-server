package migrations

import (
	"slices"
	"strings"
	"testing"
)

const setupCodeSessionsMigration = "20261219202651_setup_code_session_sign_in"

// The Up lets a session record setup_code and a code name the session it
// opened; running it twice is harmless. The Down revokes every setup_code
// session and clears its origin, because an older build would read it as a
// session older than the record and let it leave lasting access behind,
// leaves every other session as it was, restores the narrower check and
// drops the column. Up again after a Down works.
func TestSetupCodeSessionSignInMigrationPostgres(t *testing.T) {
	tx, schema := adminMigrationFixture(t)
	migrationExec(t, tx, `
		CREATE TABLE auth_app_codes (code_hash bytea PRIMARY KEY);
		CREATE TABLE auth_sessions (
			id text PRIMARY KEY,
			opened_via text CONSTRAINT auth_sessions_opened_via_check
				CHECK (opened_via IN ('password', 'provider', 'device_login', 'app_key', 'impersonation', 'demo')),
			via_device_sign_in boolean,
			revoked_at timestamptz);
		INSERT INTO auth_sessions (id, opened_via, via_device_sign_in) VALUES
			('password', 'password', false), ('device', 'device_login', true), ('demo', 'demo', false), ('none', NULL, NULL);
		INSERT INTO auth_sessions (id, opened_via, via_device_sign_in, revoked_at) VALUES
			('password-ended', 'password', false, '2026-01-01T00:00:00Z');`)
	up := func() { migrationExec(t, tx, adminMigrationSQL(t, setupCodeSessionsMigration, schema, false)) }
	down := func() { migrationExec(t, tx, adminMigrationSQL(t, setupCodeSessionsMigration, schema, true)) }
	rows := func() []string {
		t.Helper()
		return migrationRows(t, tx, `SELECT id || ' ' || COALESCE(opened_via, '-') || ' ' ||
			CASE WHEN revoked_at IS NULL THEN 'live' WHEN revoked_at = '2026-01-01T00:00:00Z' THEN 'ended-before' ELSE 'ended-now' END
			FROM auth_sessions ORDER BY id`)
	}
	before := rows()

	up()
	up()
	requireMigrationSQLState(t, tx, `INSERT INTO auth_sessions (id, opened_via) VALUES ('unknown', 'nonsense')`, "23514")
	migrationExec(t, tx, `INSERT INTO auth_sessions (id, opened_via, via_device_sign_in) VALUES
			('setup', 'setup_code', false), ('setup-ended', 'setup_code', false);
		UPDATE auth_sessions SET revoked_at = '2026-01-01T00:00:00Z' WHERE id = 'setup-ended';
		INSERT INTO auth_app_codes (code_hash, redeemed_session_id) VALUES ('\x01', 'setup');`)

	down()
	want := append(slices.Clone(before), "setup - ended-now", "setup-ended - ended-before")
	slices.Sort(want)
	if got := rows(); !slices.Equal(got, want) {
		t.Fatalf("after the Down:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	requireMigrationSQLState(t, tx, `INSERT INTO auth_sessions (id, opened_via) VALUES ('again', 'setup_code')`, "23514")
	if got := migrationRows(t, tx, `SELECT column_name::text FROM information_schema.columns
		WHERE table_schema = '`+schema+`' AND table_name = 'auth_app_codes' ORDER BY 1`); !slices.Equal(got, []string{"code_hash"}) {
		t.Fatalf("auth_app_codes columns after the Down = %v", got)
	}

	up()
	migrationExec(t, tx, `INSERT INTO auth_sessions (id, opened_via, via_device_sign_in) VALUES ('setup-again', 'setup_code', false)`)
}
