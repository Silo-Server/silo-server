package migrations

import (
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
)

const demoSessionsMigration = "20261128214539_record_demo_sign_in_sessions"

// demoSessionsFixture stages auth_sessions, device_login_requests, users and
// server_settings as the previous migration leaves them. demoUsername is the
// SQL for the stored demo.username value, or "" for no row. Account 1 is the
// demo account, account 2 another, and account 3 has an empty username.
func demoSessionsFixture(t *testing.T, demoUsername string) (pgx.Tx, string) {
	t.Helper()
	tx, schema := adminMigrationFixture(t)
	migrationExec(t, tx, `
		CREATE TABLE users (id integer PRIMARY KEY, username citext NOT NULL UNIQUE);
		INSERT INTO users VALUES (1, 'demo-visitor'), (2, 'someone-else'), (3, '');
		CREATE TABLE server_settings (key text PRIMARY KEY, value text NOT NULL);
		CREATE TABLE auth_sessions (
			id text PRIMARY KEY,
			user_id integer NOT NULL,
			opened_via text CONSTRAINT auth_sessions_opened_via_check
				CHECK (opened_via IN ('password', 'provider', 'device_login', 'app_key', 'impersonation')),
			via_device_sign_in boolean,
			impersonator_user_id integer,
			revoked_at timestamptz,
			CONSTRAINT auth_sessions_opened_via_matches_flag
				CHECK (opened_via IS NULL OR via_device_sign_in IS NULL OR via_device_sign_in = (opened_via = 'device_login')));
		INSERT INTO auth_sessions (id, user_id, opened_via, via_device_sign_in) VALUES
			('password', 2, 'password', false), ('provider', 2, 'provider', false), ('device', 2, 'device_login', true),
			('key', 2, 'app_key', false), ('acting', 2, 'impersonation', false),
			('none', 2, NULL, NULL), ('flag-only', 2, NULL, true), ('flag-false', 2, NULL, false),
			('blank-account', 3, NULL, NULL),
			('visitor-none', 1, NULL, NULL), ('visitor-device', 1, NULL, true), ('visitor-flag-false', 1, NULL, false),
			('visitor-password', 1, 'password', false), ('visitor-device-login', 1, 'device_login', true);
		INSERT INTO auth_sessions (id, user_id, opened_via, via_device_sign_in, revoked_at) VALUES
			('ended', 2, 'password', false, '2026-01-01T00:00:00Z'), ('visitor-ended', 1, NULL, NULL, '2026-01-01T00:00:00Z'),
			('visitor-device-login-ended', 1, 'device_login', true, '2026-01-01T00:00:00Z');
		INSERT INTO auth_sessions (id, user_id, impersonator_user_id) VALUES ('visitor-acted-as', 1, 9);
		CREATE TABLE device_login_requests (
			id text PRIMARY KEY, status text NOT NULL, denied_at timestamptz, updated_at timestamptz,
			preapproved_at timestamptz, preapproved_session_id text REFERENCES auth_sessions(id));
		INSERT INTO device_login_requests (id, status) VALUES
			('old-approved', 'approved'), ('old-pending', 'pending'), ('old-collected', 'consumed');
		INSERT INTO device_login_requests (id, status, denied_at) VALUES ('old-denied', 'denied', '2026-01-01T00:00:00Z');
		INSERT INTO device_login_requests (id, status, preapproved_at, preapproved_session_id) VALUES
			('old-preapproved', 'approved', '2026-01-01T00:00:00Z', 'password');`)
	if demoUsername != "" {
		migrationExec(t, tx, `INSERT INTO server_settings VALUES ('demo.username', `+demoUsername+`)`)
	}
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
	return tx, schema
}

func demoSessionRows(t *testing.T, tx pgx.Tx) []string {
	t.Helper()
	return migrationRows(t, tx, `SELECT id || ' ' || COALESCE(opened_via, '-') || ' ' || COALESCE(via_device_sign_in::text, '-') || ' ' ||
		CASE WHEN revoked_at IS NULL THEN 'live' WHEN revoked_at = '2026-01-01T00:00:00Z' THEN 'ended' ELSE 'revoked' END
		FROM auth_sessions ORDER BY id`)
}

// The demo session migration widens what may be stored and marks the demo
// account's sessions from before it: a live session with no recorded origin
// or opened by a device sign-in, on the account demo.username names (trimmed,
// any case), becomes a demo session, its device sign-in flag false. Every other session and request
// keeps its row, and a request already stored reads as not approved by a
// demo session. A server of the previous release cannot collect a demo
// approval, since it never sets demo_collection_checked. Rolling back ends
// every demo session, the marked ones included (revoked, origin cleared so
// the narrower check holds), withdraws an uncollected approval a demo session
// gave (denied, with its denial time), and leaves every other row as it was,
// so the migration can be applied again afterwards. Goose re-runs a failed
// migration that runs outside a transaction from the top, so the first Up
// runs twice.
func TestDemoSignInSessionsMigrationPostgres(t *testing.T) {
	tx, schema := demoSessionsFixture(t, `E'\t DEMO-Visitor' || U&'\00A0'`)
	up := func() { migrationExec(t, tx, adminMigrationSQL(t, demoSessionsMigration, schema, false)) }
	down := func() { migrationExec(t, tx, adminMigrationSQL(t, demoSessionsMigration, schema, true)) }
	sessions := func() []string { return demoSessionRows(t, tx) }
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
	replace := func(rows []string, pairs ...string) []string {
		return strings.Split(strings.NewReplacer(pairs...).Replace(strings.Join(rows, "\n")), "\n")
	}
	// Each round stores a demo session, one marked like a device's, and two
	// requests a demo session approved: one waiting and one this release
	// collected.
	addDemoRows := func(round string) {
		t.Helper()
		migrationExec(t, tx, `INSERT INTO auth_sessions (id, user_id, opened_via, via_device_sign_in) VALUES
				('demo-`+round+`', 1, 'demo', false), ('demo-device-`+round+`', 1, 'demo', false);
			INSERT INTO device_login_requests (id, status, approved_by_demo_session) VALUES ('demo-approved-`+round+`', 'approved', true);
			INSERT INTO device_login_requests (id, status, approved_by_demo_session, demo_collection_checked) VALUES
				('demo-collected-`+round+`', 'consumed', true, true);`)
		// The flag check refuses a demo session marked as a device sign-in.
		requireMigrationSQLState(t, tx, `INSERT INTO auth_sessions (id, user_id, opened_via, via_device_sign_in) VALUES ('demo-flagged', 1, 'demo', true)`, "23514")
		// A server of the previous release collects without setting
		// demo_collection_checked: refused for a demo approval, allowed for
		// any other.
		olderCollect := `UPDATE device_login_requests SET status = 'consumed', updated_at = NOW() WHERE id = `
		requireMigrationSQLState(t, tx, olderCollect+`'demo-approved-`+round+`'`, "23514")
		savepoint, err := tx.Begin(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := savepoint.Exec(t.Context(), olderCollect+`'old-approved'`); err != nil {
			t.Fatalf("older release's collection of an ordinary approval: %v", err)
		}
		_ = savepoint.Rollback(t.Context())
	}
	rollBack := func(round string, sessionsBefore, requestsBefore []string) ([]string, []string) {
		t.Helper()
		down()
		wantSessions := demoRollbackSessions(sessionsBefore, round)
		wantRequests := plus(requestsBefore, "demo-approved-"+round+" denied denied-now", "demo-collected-"+round+" consumed -")
		same("sessions after rollback "+round, sessions(), wantSessions)
		same("requests after rollback "+round, requests(), wantRequests)
		requireMigrationSQLState(t, tx, `INSERT INTO auth_sessions (id, user_id, opened_via) VALUES ('demo-again', 1, 'demo')`, "23514")
		var left int
		if err := tx.QueryRow(t.Context(), `SELECT count(*) FROM information_schema.columns
			WHERE table_schema = $1 AND column_name IN ('approved_by_demo_session', 'demo_collection_checked')`, schema).Scan(&left); err != nil || left != 0 {
			t.Fatalf("after rollback %s, %d of the new columns remain (%v)", round, left, err)
		}
		return wantSessions, wantRequests
	}
	applyAgain := func(step string, sessionsWant, requestsBefore []string) {
		t.Helper()
		same("sessions after "+step, sessions(), sessionsWant)
		same("requests after "+step, requests(), requestsBefore)
		if demo := migrationRows(t, tx, `SELECT id FROM device_login_requests WHERE approved_by_demo_session OR demo_collection_checked`); len(demo) != 0 {
			t.Fatalf("after %s, stored requests read as approved by a demo session or collected by this release: %v", step, demo)
		}
		// Each check is added NOT VALID and validated by its own statement.
		for _, check := range []string{"auth_sessions_opened_via_check", "device_login_requests_demo_collection_check"} {
			var validated bool
			if err := tx.QueryRow(t.Context(), `SELECT convalidated FROM pg_constraint
				WHERE conname = $1 AND connamespace = $2::regnamespace`, check, schema).Scan(&validated); err != nil || !validated {
				t.Fatalf("after %s, %s is not validated (%v)", step, check, err)
			}
		}
	}

	sessionsBefore, requestsBefore := sessions(), requests()
	up()
	up()
	// The demo account's live sessions with no recorded origin or opened by a
	// device sign-in become demo sessions, flag false; a revoked one, one an
	// administrator opened acting as the account, one with another origin and
	// every other account's (a device sign-in's included) keep theirs.
	marked := replace(sessionsBefore,
		"visitor-none - - live", "visitor-none demo - live",
		"visitor-device - true live", "visitor-device demo false live",
		"visitor-flag-false - false live", "visitor-flag-false demo false live",
		"visitor-device-login device_login true live", "visitor-device-login demo false live")
	applyAgain("the Up", marked, requestsBefore)
	addDemoRows("1")
	sessionsBefore, requestsBefore = rollBack("1", marked, requestsBefore)

	// The marked sessions were revoked by the rollback, so applying it again
	// marks nothing.
	up()
	applyAgain("applying it again", sessionsBefore, requestsBefore)
	addDemoRows("2")
	rollBack("2", sessionsBefore, requestsBefore)
}

// demoRollbackSessions is the session list after a rollback of round: every
// live demo session, the round's two included, is revoked with no origin.
func demoRollbackSessions(before []string, round string) []string {
	out := make([]string, 0, len(before)+2)
	for _, row := range before {
		if fields := strings.Fields(row); fields[1] == "demo" {
			fields[1], fields[3] = "-", "revoked"
			row = strings.Join(fields, " ")
		}
		out = append(out, row)
	}
	out = append(out, "demo-"+round+" - false revoked", "demo-device-"+round+" - false revoked")
	slices.Sort(out)
	return out
}

// With demo.username unset, empty or blank, the Up marks no session, not
// even one on an account whose username is empty.
func TestDemoSignInSessionsMigrationMarksNothingWithoutDemoUsernamePostgres(t *testing.T) {
	for name, value := range map[string]string{
		"unset": "",
		"empty": `''`,
		"blank": `E' \t\n' || U&'\3000'`,
	} {
		t.Run(name, func(t *testing.T) {
			tx, schema := demoSessionsFixture(t, value)
			before := demoSessionRows(t, tx)
			migrationExec(t, tx, adminMigrationSQL(t, demoSessionsMigration, schema, false))
			if after := demoSessionRows(t, tx); !slices.Equal(after, before) {
				t.Fatalf("sessions after the Up:\n%s\nwant:\n%s", strings.Join(after, "\n"), strings.Join(before, "\n"))
			}
		})
	}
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
