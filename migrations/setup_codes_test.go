package migrations

import (
	"slices"
	"strings"
	"testing"
)

const setupCodesMigration = "20261222062601_setup_codes"

// setupCodesSQL is the migration's Up or Down for the fixture's schema,
// without CONCURRENTLY so it fits the fixture's transaction.
func setupCodesSQL(t *testing.T, schema string, down bool) string {
	t.Helper()
	return strings.ReplaceAll(adminMigrationSQL(t, setupCodesMigration, schema, down), " CONCURRENTLY", "")
}

// The Down ends everything a setup code let in before any column goes: the
// phone, the TV it approved and the device that TV approved, a TV whose
// phone's row is already deleted (found by setup_code_limited alone), and the
// phone's uncollected approval. It deletes setup codes and leaves every
// other session, approval and code as it was. Run again, as after an
// interruption, it changes nothing more; Up after it works.
func TestSetupCodesMigrationPostgres(t *testing.T) {
	tx, schema := adminMigrationFixture(t)
	migrationExec(t, tx, `
		CREATE TABLE auth_app_codes (code_hash bytea PRIMARY KEY,
			kind text NOT NULL CONSTRAINT auth_app_codes_kind_check CHECK (kind IN ('join', 'session', 'sign_in_link')));
		CREATE TABLE auth_sessions (
			id text PRIMARY KEY,
			opened_via text CONSTRAINT auth_sessions_opened_via_check
				CHECK (opened_via IN ('password', 'provider', 'device_login', 'app_key', 'impersonation', 'demo')),
			revoked_at timestamptz);
		CREATE TABLE device_login_requests (id text PRIMARY KEY, status text NOT NULL, denied_at timestamptz, updated_at timestamptz);
		INSERT INTO auth_sessions (id, opened_via) VALUES ('password', 'password'), ('none', NULL);`)
	up := func() { migrationExec(t, tx, setupCodesSQL(t, schema, false)) }
	down := func() { migrationExec(t, tx, setupCodesSQL(t, schema, true)) }

	up()
	up()
	requireMigrationSQLState(t, tx, `INSERT INTO auth_sessions (id, opened_via) VALUES ('unknown', 'nonsense')`, "23514")
	migrationExec(t, tx, `
		INSERT INTO auth_sessions (id, opened_via, approved_by_session_id, setup_code_limited) VALUES
			('phone', 'setup_code', NULL, false),
			('tv', 'device_login', 'phone', true),
			('tv-next', 'device_login', 'tv', true),
			('tv-orphan', 'device_login', 'deleted-phone', true),
			('password-tv', 'device_login', 'password', false);
		INSERT INTO device_login_requests (id, status, approved_by_session_id) VALUES
			('phone-waiting', 'approved', 'phone'), ('password-waiting', 'approved', 'password');
		INSERT INTO auth_app_codes (code_hash, kind, redeemed_session_id) VALUES ('\x01', 'setup', 'phone'), ('\x02', 'session', NULL);`)

	rows := func() []string {
		t.Helper()
		sessions := migrationRows(t, tx, `SELECT id || ' ' || COALESCE(opened_via, '-') || ' ' ||
			CASE WHEN revoked_at IS NULL THEN 'live' ELSE 'ended' END FROM auth_sessions ORDER BY id`)
		requests := migrationRows(t, tx, `SELECT id || ' ' || status FROM device_login_requests ORDER BY id`)
		codes := migrationRows(t, tx, `SELECT kind FROM auth_app_codes ORDER BY kind`)
		return append(append(sessions, requests...), codes...)
	}
	want := []string{
		"none - live", "password password live", "password-tv device_login live",
		"phone - ended", "tv device_login ended", "tv-next device_login ended", "tv-orphan device_login ended",
		"password-waiting approved", "phone-waiting denied",
		"session",
	}
	down()
	if got := rows(); !slices.Equal(got, want) {
		t.Fatalf("after the Down:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	down()
	if got := rows(); !slices.Equal(got, want) {
		t.Fatalf("after the Down again:\n%s", strings.Join(got, "\n"))
	}
	requireMigrationSQLState(t, tx, `INSERT INTO auth_sessions (id, opened_via) VALUES ('again', 'setup_code')`, "23514")
	requireMigrationSQLState(t, tx, `INSERT INTO auth_app_codes (code_hash, kind) VALUES ('\x03', 'setup')`, "23514")
	if got := migrationRows(t, tx, `SELECT column_name::text FROM information_schema.columns
		WHERE table_schema = '`+schema+`' AND table_name = 'auth_sessions' ORDER BY 1`); !slices.Equal(got, []string{"id", "opened_via", "revoked_at"}) {
		t.Fatalf("auth_sessions columns after the Down = %v", got)
	}

	up()
	migrationExec(t, tx, `INSERT INTO auth_sessions (id, opened_via, setup_code_limited) VALUES ('setup-again', 'setup_code', false);
		INSERT INTO auth_app_codes (code_hash, kind) VALUES ('\x04', 'setup')`)
}
