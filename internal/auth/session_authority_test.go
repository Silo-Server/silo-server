package auth

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/models"
)

// originRow answers ReadSessionOrigin's one read: opened_via, device_key_id
// and the key's enrolled_via, each nil when the column is NULL. It leaves the
// demo-account column NULL: the session is not on the demo account.
type originRow struct{ openedVia, keyID, enrolledVia *string }

func (r originRow) QueryRow(context.Context, string, ...any) pgx.Row { return r }

func (r originRow) Scan(dest ...any) error {
	for i, v := range []*string{r.openedVia, r.keyID, r.enrolledVia} {
		*dest[i].(**string) = v
	}
	return nil
}

// TestReadSessionOriginGrantKey: GrantKey decides every other-app refusal,
// so it must agree with LimitedToItself and fail closed. Regression: a
// session naming a key whose row is missing read as the person's own key.
func TestReadSessionOriginGrantKey(t *testing.T) {
	str := func(s string) *string { return &s }
	appKey, grant, session := str(models.SessionOpenedAppKey), str(models.AppKeyEnrolledGrant), str(models.AppKeyEnrolledSession)
	for _, tc := range []struct {
		name string
		row  originRow
		want bool
	}{
		{"own key", originRow{appKey, str("k"), session}, false},
		{"grant key", originRow{appKey, str("k"), grant}, true},
		{"key row missing", originRow{appKey, str("k"), nil}, true},
		{"no key", originRow{str(models.SessionOpenedPassword), nil, nil}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			origin, err := ReadSessionOrigin(t.Context(), tc.row, &Claims{UserID: 1, SessionID: "s"})
			if err != nil || origin.GrantKey != tc.want {
				t.Fatalf("GrantKey = %v (%v), want %v", origin.GrantKey, err, tc.want)
			}
		})
	}
}

// failedRead fails ReadSessionOrigin's read, as a lost connection does.
type failedRead struct{}

func (failedRead) QueryRow(context.Context, string, ...any) pgx.Row { return failedRead{} }

func (failedRead) Query(context.Context, string, ...any) (pgx.Rows, error) {
	return nil, errors.New("connection lost")
}

func (failedRead) Scan(...any) error { return errors.New("connection lost") }

// TestFailedOriginReadRefuses: a read of how the session was opened that
// fails, the demo account's setting included, refuses every rule that reads
// it and never answers the no-origin fallback. Regression: a failed read of
// whether a session with no recorded origin is on the demo account let it
// issue credentials as a session older than the record.
func TestFailedOriginReadRefuses(t *testing.T) {
	claims := &Claims{UserID: 1, SessionID: "s", TokenType: TokenTypeAccess}
	if err := SessionMayIssueCredential(t.Context(), failedRead{}, claims); err == nil {
		t.Error("SessionMayIssueCredential passed on a failed read")
	}
	for _, action := range []SessionAction{ActionApproveDeviceSignIn, ActionIssueCredential, ActionManageKeys, ActionReadKeys} {
		if err := SessionAllows(t.Context(), failedRead{}, claims, action); err == nil {
			t.Errorf("SessionAllows(%d) passed on a failed read", action)
		}
	}
	if _, err := ReadSessionKeyAccess(t.Context(), failedRead{}, claims); err == nil {
		t.Error("ReadSessionKeyAccess answered on a failed read")
	}
}

// everySessionOpenedVia is every value auth_sessions.opened_via may hold,
// and "" for a session older than the column.
// TestSessionOpenedViaMatchesSchemaDB holds it to the check constraint, and
// TestSessionOriginAllows decides every value in it.
var everySessionOpenedVia = []string{
	"",
	models.SessionOpenedPassword,
	models.SessionOpenedProvider,
	models.SessionOpenedDeviceLogin,
	models.SessionOpenedAppKey,
	models.SessionOpenedImpersonation,
	models.SessionOpenedDemo,
}

// TestSessionOriginAllows is the table of which session may do what, by how
// it was opened, and which sessions see and end only themselves. A demo
// session may approve a device sign-in waiting now and nothing that creates
// lasting access; a session older than the record keeps what it kept before
// demo sessions were recorded; another app's key may do none of it. A kind
// added to everySessionOpenedVia without a row here fails. Regression: demo
// sign-in recorded no origin, so its session kept issuing credentials.
func TestSessionOriginAllows(t *testing.T) {
	type row struct{ manage, approve, read, issue, limited bool }
	full := row{manage: true, approve: true, read: true, issue: true}
	want := map[string]row{
		"":                                {approve: true, issue: true},
		models.SessionOpenedPassword:      full,
		models.SessionOpenedProvider:      full,
		models.SessionOpenedAppKey:        full,
		models.SessionOpenedDeviceLogin:   {approve: true, issue: true, limited: true},
		models.SessionOpenedImpersonation: {approve: true, issue: true},
		models.SessionOpenedDemo:          {approve: true, limited: true},
	}
	for _, via := range everySessionOpenedVia {
		w, ok := want[via]
		if !ok {
			t.Errorf("no decision for sessions opened via %q", via)
			continue
		}
		o := SessionOrigin{OpenedVia: via}
		got := row{o.Allows(ActionManageKeys), o.Allows(ActionApproveDeviceSignIn), o.Allows(ActionReadKeys), o.Allows(ActionIssueCredential),
			LimitedToItself(via, nil, "", SessionDeviceKey{})}
		if got != w {
			t.Errorf("opened via %q: got %+v, want %+v", via, got, w)
		}
	}
	// An origin a newer release writes, read by this build during a rolling
	// deploy, may mint nothing and reaches only itself.
	newer := SessionOrigin{OpenedVia: "opened_by_a_newer_release"}
	if got := (row{newer.Allows(ActionManageKeys), newer.Allows(ActionApproveDeviceSignIn), newer.Allows(ActionReadKeys),
		newer.Allows(ActionIssueCredential), LimitedToItself(newer.OpenedVia, nil, "", SessionDeviceKey{})}); got != (row{limited: true}) {
		t.Errorf("unknown origin: got %+v, want nothing allowed and limited", got)
	}
	grant := SessionOrigin{OpenedVia: models.SessionOpenedAppKey, GrantKey: true}
	for _, action := range []SessionAction{ActionManageKeys, ActionApproveDeviceSignIn, ActionReadKeys, ActionIssueCredential} {
		if grant.Allows(action) {
			t.Errorf("another app's key allowed action %d", action)
		}
	}
}

// A sign-in path that builds its session without saying how it was opened
// is refused before anything is written: such a session would read as one
// older than the record and keep what those keep. Catches a new session
// builder that forgets OpenedVia, as demo sign-in once did.
func TestNewSessionRequiresOrigin(t *testing.T) {
	var repo SessionRepository
	err := repo.createWithQuerier(t.Context(), nil, models.AuthSession{UserID: 1, DeviceName: "TV"})
	if !errors.Is(err, errSessionOriginMissing) {
		t.Fatalf("err = %v, want errSessionOriginMissing", err)
	}
}
