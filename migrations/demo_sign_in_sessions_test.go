package migrations

import (
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
)

// The demo session migration only widens what may be stored: every session
// of an existing kind, with or without a recorded origin, and every request
// keep their rows, and a request already stored reads as not approved by a
// demo session. Rolling back ends every demo session (revoked, origin cleared
// so the narrower check holds), withdraws an uncollected approval a demo
// session gave (denied, with its denial time), and leaves every other row as
// it was, so the migration can be applied again afterwards. Goose re-runs a
// failed migration that runs outside a transaction from the top, so the
// first Up runs twice.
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
		CREATE TABLE device_login_requests (
			id text PRIMARY KEY, status text NOT NULL, denied_at timestamptz, updated_at timestamptz,
			preapproved_at timestamptz, preapproved_session_id text REFERENCES auth_sessions(id));
		INSERT INTO device_login_requests (id, status) VALUES
			('old-approved', 'approved'), ('old-pending', 'pending'), ('old-collected', 'consumed');
		INSERT INTO device_login_requests (id, status, denied_at) VALUES ('old-denied', 'denied', '2026-01-01T00:00:00Z');
		INSERT INTO device_login_requests (id, status, preapproved_at, preapproved_session_id) VALUES
			('old-preapproved', 'approved', '2026-01-01T00:00:00Z', 'password');`)
	// The rollback revokes sessions, which fires this trigger on a real
	// database; it must run under the rollback's locks and find nothing.
	migrationExec(t, tx, `
		CREATE FUNCTION withdraw_session_device_preapprovals() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			UPDATE device_login_requests SET status = 'denied', denied_at = NOW(), updated_at = NOW()
			WHERE preapproved_session_id = NEW.id AND preapproved_at IS NOT NULL AND status = 'approved';
			RETURN NULL;
		END;
		$$;
		CREATE TRIGGER auth_sessions_withdraw_preapprovals AFTER UPDATE OF revoked_at ON auth_sessions
			FOR EACH ROW WHEN (OLD.revoked_at IS NULL AND NEW.revoked_at IS NOT NULL)
			EXECUTE FUNCTION withdraw_session_device_preapprovals();`)
	const migration = "20261128214539_record_demo_sign_in_sessions"
	up := func() { migrationExec(t, tx, adminMigrationSQL(t, migration, schema, false)) }
	down := func() { migrationExec(t, tx, adminMigrationSQL(t, migration, schema, true)) }
	sessions := func() []string {
		t.Helper()
		return migrationRows(t, tx, `SELECT id || ' ' || COALESCE(opened_via, '-') || ' ' || COALESCE(via_device_sign_in::text, '-') || ' ' ||
			CASE WHEN revoked_at IS NULL THEN 'live' WHEN revoked_at = '2026-01-01T00:00:00Z' THEN 'ended' ELSE 'revoked' END
			FROM auth_sessions ORDER BY id`)
	}
	requests := func() []string {
		t.Helper()
		return migrationRows(t, tx, `SELECT id || ' ' || status || ' ' ||
			CASE WHEN denied_at IS NULL THEN '-' WHEN denied_at = '2026-01-01T00:00:00Z' THEN 'denied-before' ELSE 'denied-now' END
			FROM device_login_requests ORDER BY id`)
	}
	same := func(step string, got, want []string) {
		t.Helper()
		if !slices.Equal(got, want) {
			t.Fatalf("%s:\n%s\nwant:\n%s", step, strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
	}
	plus := func(rows []string, extra ...string) []string {
		out := append(slices.Clone(rows), extra...)
		slices.Sort(out)
		return out
	}
	// Each round stores a demo session, one marked like a device's, and two
	// requests a demo session approved: one waiting and one collected.
	addDemoRows := func(round string) {
		t.Helper()
		migrationExec(t, tx, `INSERT INTO auth_sessions (id, opened_via, via_device_sign_in) VALUES
				('demo-`+round+`', 'demo', false), ('demo-device-`+round+`', 'demo', false);
			INSERT INTO device_login_requests (id, status, approved_by_demo_session) VALUES
				('demo-approved-`+round+`', 'approved', true), ('demo-collected-`+round+`', 'consumed', true);`)
		// The flag check refuses a demo session marked as a device sign-in.
		requireMigrationSQLState(t, tx, `INSERT INTO auth_sessions (id, opened_via, via_device_sign_in) VALUES ('demo-flagged', 'demo', true)`, "23514")
	}
	wantAfterDown := func(sessionsBefore, requestsBefore []string, round string) ([]string, []string) {
		return plus(sessionsBefore, "demo-"+round+" - false revoked", "demo-device-"+round+" - false revoked"),
			plus(requestsBefore, "demo-approved-"+round+" denied denied-now", "demo-collected-"+round+" consumed -")
	}
	rollBack := func(round string, sessionsBefore, requestsBefore []string) ([]string, []string) {
		t.Helper()
		down()
		wantSessions, wantRequests := wantAfterDown(sessionsBefore, requestsBefore, round)
		same("sessions after rollback "+round, sessions(), wantSessions)
		same("requests after rollback "+round, requests(), wantRequests)
		requireMigrationSQLState(t, tx, `INSERT INTO auth_sessions (id, opened_via) VALUES ('demo-again', 'demo')`, "23514")
		var left int
		if err := tx.QueryRow(t.Context(), `SELECT count(*) FROM information_schema.columns
			WHERE table_schema = $1 AND column_name = 'approved_by_demo_session'`, schema).Scan(&left); err != nil || left != 0 {
			t.Fatalf("after rollback %s, %d approved_by_demo_session columns remain (%v)", round, left, err)
		}
		return wantSessions, wantRequests
	}
	applyAgain := func(step string, sessionsBefore, requestsBefore []string) {
		t.Helper()
		same("sessions after "+step, sessions(), sessionsBefore)
		same("requests after "+step, requests(), requestsBefore)
		if demo := migrationRows(t, tx, `SELECT id FROM device_login_requests WHERE approved_by_demo_session`); len(demo) != 0 {
			t.Fatalf("after %s, stored requests read as approved by a demo session: %v", step, demo)
		}
		// The check is added NOT VALID and validated by its own statement.
		var validated bool
		if err := tx.QueryRow(t.Context(), `SELECT convalidated FROM pg_constraint
			WHERE conname = 'auth_sessions_opened_via_check' AND connamespace = $1::regnamespace`, schema).Scan(&validated); err != nil || !validated {
			t.Fatalf("after %s, the opened_via check is not validated (%v)", step, err)
		}
	}

	sessionsBefore, requestsBefore := sessions(), requests()
	up()
	up()
	applyAgain("the Up", sessionsBefore, requestsBefore)
	addDemoRows("1")
	sessionsBefore, requestsBefore = rollBack("1", sessionsBefore, requestsBefore)

	up()
	applyAgain("applying it again", sessionsBefore, requestsBefore)
	addDemoRows("2")
	rollBack("2", sessionsBefore, requestsBefore)
}

func migrationRows(t *testing.T, tx pgx.Tx, query string) []string {
	t.Helper()
	rows, err := tx.Query(t.Context(), query)
	if err != nil {
		t.Fatal(err)
	}
	out, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	return out
}
