package auth

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/auditmutation"
	"github.com/Silo-Server/silo-server/internal/auditmutation/audittest"
	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/models"
)

// chosen is the password the add tests set.
const chosen = "margin fossil quench"

// passwordless gives user the shape a join through the app leaves: no
// stored password and its own password sign-in off.
func (e *keyEnv) passwordless(t *testing.T, user *models.User) {
	t.Helper()
	e.exec(t, `UPDATE users SET password_hash = NULL, local_password_login_enabled = false WHERE id = $1`, user.ID)
}

// offered answers AddPasswordAvailable for the caller's account and session.
func (e *keyEnv) offered(t *testing.T, caller *Claims) bool {
	t.Helper()
	ok, err := e.signIn.AddPasswordAvailable(t.Context(), caller.UserID, caller.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	return ok
}

// accountPassword reads what AddPassword writes on the account row.
func (e *keyEnv) accountPassword(t *testing.T, userID int) (hash string, localOn, changeRequired bool) {
	t.Helper()
	if err := e.pool.QueryRow(t.Context(), `SELECT COALESCE(password_hash, ''), local_password_login_enabled, password_change_required
		FROM users WHERE id = $1`, userID).Scan(&hash, &localOn, &changeRequired); err != nil {
		t.Fatal(err)
	}
	return hash, localOn, changeRequired
}

// A person whose account has no password sets one from a session of their
// own and then signs in with it, and nothing else of theirs changes; every
// account state that may not add one is refused with nothing written.
// Regression guards: an account that joined with app keys only had no way to
// get a password but an administrator; an account a sign-in provider manages
// switching its password sign-in back on behind the provider; a second
// password slipping past the one the account has.
func TestAddAccountPasswordDB(t *testing.T) {
	env := newKeyEnv(t, "addpassword")
	for _, tc := range []struct {
		name string
		run  func(*testing.T, *keyEnv)
	}{
		{"an account that joined with keys only sets one and signs in", addPasswordJoinedSignsIn},
		{"an account a sign-in provider manages is refused", addPasswordProviderManaged},
		{"the password rules", addPasswordRules},
		{"an account that has a password", addPasswordHasOne},
		{"a session that ended", addPasswordSessionEnded},
		{"a session tied to a removed provider identity", addPasswordProviderGone},
		{"a device sign-in only while it is recent", addPasswordDeviceSignInWindow},
		{"local passwords off", addPasswordLocalOff},
		// Last: it turns the provider into a network provider only.
		{"a network provider", addPasswordNetworkProvider},
	} {
		t.Run(tc.name, func(t *testing.T) { tc.run(t, env) })
	}
}

func addPasswordJoinedSignsIn(t *testing.T, env *keyEnv) {
	ctx := t.Context()
	user := env.localAccount(t, "addpw-joined", models.RoleUser)
	env.passwordless(t, user)
	_, device, _ := env.enroll(t, user)
	other := env.loginSession(t, user, models.SessionOpenedPassword, nil)
	// A device sign-in's session, approved from the person's own app: the
	// only browser session a person with no password and no provider
	// account gets.
	caller, _ := env.deviceSignedIn(t, user, env.keySession)
	if err := env.signIn.SessionMayIssueCredential(ctx, caller); err != nil {
		t.Fatalf("a device sign-in's session may not add a password: %v", err)
	}
	if _, _, err := env.svc.Login(ctx, user.Username, chosen, "test", ""); err == nil {
		t.Fatal("signed in with a password before it was set")
	}
	if !env.offered(t, caller) {
		t.Fatal("add_password not offered to the joined account")
	}
	if err := env.signIn.AddPassword(env.addedCtx(t, "/api/v2/account/password/add", &user.ID), caller, ActingProfile{}, chosen); err != nil {
		t.Fatalf("add: %v", err)
	}
	audittest.One(t, env.pool, auditmutation.ActionPasswordAdded, auditmutation.TargetUser, strconv.Itoa(user.ID))
	if env.offered(t, caller) {
		t.Fatal("add_password still offered once the account has a password")
	}
	if _, signedIn, err := env.svc.Login(ctx, user.Username, chosen, "test", ""); err != nil || signedIn.ID != user.ID {
		t.Fatalf("password sign-in after the add = %v, %v", signedIn, err)
	}
	if _, localOn, changeRequired := env.accountPassword(t, user.ID); !localOn || changeRequired {
		t.Fatalf("local sign-in %v, change required %v; want on and settled", localOn, changeRequired)
	}
	for _, session := range []*Claims{other, caller} {
		if live, err := env.svc.LoginSessionActive(ctx, session.SessionID); err != nil || !live {
			t.Fatalf("session %s after the add: live %v, %v", session.SessionID, live, err)
		}
	}
	if key := env.deviceKeyRow(t, device); key.Status != "active" {
		t.Fatalf("app key after the add = %+v, want active", key)
	}
}

func addPasswordProviderManaged(t *testing.T, env *keyEnv) {
	ctx := t.Context()
	// It reads like a joined account on the flag the predicate must
	// not use: its own password sign-in is off.
	joined := env.localAccount(t, "addpw-flag", models.RoleUser)
	env.passwordless(t, joined)
	_, joinedOn, _ := env.accountPassword(t, joined.ID)
	hash, managedOn, _ := env.accountPassword(t, env.user.ID)
	if joinedOn || managedOn {
		t.Fatalf("own password sign-in: joined %v, provider-managed %v; want both off", joinedOn, managedOn)
	}
	caller := env.loginSession(t, env.user, models.SessionOpenedProvider, &env.identityID)
	if env.offered(t, caller) {
		t.Fatal("add_password offered to a provider-managed account")
	}
	if err := env.signIn.AddPassword(ctx, caller, ActingProfile{}, chosen); !errors.Is(err, ErrPasswordProviderManaged) {
		t.Fatalf("add = %v, want ErrPasswordProviderManaged", err)
	}
	if after, localOn, _ := env.accountPassword(t, env.user.ID); after != hash || localOn {
		t.Fatal("a refused add wrote the account")
	}
	joinedCaller, _ := env.deviceSignedIn(t, joined, env.keySession)
	if err := env.signIn.AddPassword(ctx, joinedCaller, ActingProfile{}, chosen); err != nil {
		t.Fatalf("the joined account with the same flag: %v", err)
	}
}

func addPasswordRules(t *testing.T, env *keyEnv) {
	ctx := t.Context()
	user := env.localAccount(t, "addpw-rules", models.RoleUser)
	env.passwordless(t, user)
	caller := env.loginSession(t, user, models.SessionOpenedPassword, nil)
	for _, password := range []string{"short", strings.Repeat("x", MaximumPasswordBytes+1)} {
		err := env.signIn.AddPassword(ctx, caller, ActingProfile{}, password)
		if _, ok := PasswordRuleMessage(err); !ok {
			t.Fatalf("add %d characters = %v, want a password rule error", len(password), err)
		}
	}
	if hash, localOn, _ := env.accountPassword(t, user.ID); hash != "" || localOn {
		t.Fatal("a refused password was stored")
	}
}

func addPasswordHasOne(t *testing.T, env *keyEnv) {
	ctx := t.Context()
	user := env.localAccount(t, "addpw-has", models.RoleUser)
	before, _, _ := env.accountPassword(t, user.ID)
	if err := env.signIn.AddPassword(ctx, env.loginSession(t, user, models.SessionOpenedPassword, nil), ActingProfile{}, chosen); !errors.Is(err, ErrPasswordAlreadySet) {
		t.Fatalf("add = %v, want ErrPasswordAlreadySet", err)
	}
	if after, _, _ := env.accountPassword(t, user.ID); after != before {
		t.Fatal("the password changed")
	}
}

func addPasswordSessionEnded(t *testing.T, env *keyEnv) {
	ctx := t.Context()
	user := env.localAccount(t, "addpw-ended", models.RoleUser)
	env.passwordless(t, user)
	caller := env.loginSession(t, user, models.SessionOpenedPassword, nil)
	env.exec(t, `UPDATE auth_sessions SET revoked_at = NOW() WHERE id = $1`, caller.SessionID)
	if env.offered(t, caller) {
		t.Fatal("add_password offered to an ended session")
	}
	if err := env.signIn.AddPassword(ctx, caller, ActingProfile{}, chosen); !errors.Is(err, ErrSessionRevoked) {
		t.Fatalf("add = %v, want ErrSessionRevoked", err)
	}
	if hash, _, _ := env.accountPassword(t, user.ID); hash != "" {
		t.Fatal("an ended session stored a password")
	}
}

// The provider's identity is gone from the account (unlinked, or its plugin
// uninstalled: identity_id is set NULL and provider_since stays), so no
// provider manages the account any more, but a session tied to that identity
// (here one opened through the provider) may not give the account a lasting
// password: the way back is through an administrator, as a key enrolled from
// that session is refused.
func addPasswordProviderGone(t *testing.T, env *keyEnv) {
	ctx := t.Context()
	user := env.localAccount(t, "addpw-gone", models.RoleUser)
	env.passwordless(t, user)
	orphan := env.loginSession(t, user, models.SessionOpenedProvider, nil)
	env.exec(t, `UPDATE auth_sessions SET provider_since = NOW() WHERE id = $1`, orphan.SessionID)
	if env.offered(t, orphan) {
		t.Fatal("add_password offered to a session tied to a removed provider identity")
	}
	if err := env.signIn.AddPassword(ctx, orphan, ActingProfile{}, chosen); !errors.Is(err, ErrSessionIdentityGone) {
		t.Fatalf("add = %v, want ErrSessionIdentityGone", err)
	}
	if hash, localOn, _ := env.accountPassword(t, user.ID); hash != "" || localOn {
		t.Fatal("a refused add wrote the account")
	}
}

// A device sign-in's session may add a password only within
// AddPasswordDeviceSignInWindow of being opened, and only when the session
// that approved it may manage the account's keys: the person's own app, a
// password or a provider session, or a sign-in approved in advance. A TV or
// shared device may hold a device sign-in session, and a password outlives
// revoking it; without the approver rule such a session past the window
// could approve another device sign-in and add the password from that fresh
// session. A session with no record of how it was opened is judged the same
// way, and so is one whose approver was not recorded (a server of the
// previous release collected it). The record lives on the session, so it
// holds after the request row is gone. A session the person's own device key
// opened is not limited. The capability still offers the add: the refusal
// tells the person to sign in again.
func addPasswordDeviceSignInWindow(t *testing.T, env *keyEnv) {
	ctx := t.Context()
	for _, tc := range []struct {
		name string
		// approver opens the session that approves the device sign-in;
		// nil approves it in advance from a password session.
		approver func(*testing.T, *models.User) *Claims
		// direct opens the caller's session itself instead of through a
		// device sign-in.
		direct func(*testing.T, *models.User) *Claims
		after  func(*testing.T, *Claims, string)
		want   error
	}{
		{name: "addpw-by-app", approver: env.keySession},
		{name: "addpw-by-password", approver: env.openedBy(models.SessionOpenedPassword)},
		{name: "addpw-by-provider", approver: env.openedBy(models.SessionOpenedProvider)},
		{name: "addpw-in-advance"},
		{name: "addpw-by-device", approver: env.openedBy(models.SessionOpenedDeviceLogin), want: ErrRecentSignInRequired},
		{name: "addpw-by-noorigin", approver: env.noOrigin, want: ErrRecentSignInRequired},
		{name: "addpw-unrecorded", approver: env.keySession, want: ErrRecentSignInRequired,
			after: func(t *testing.T, c *Claims, _ string) {
				env.exec(t, `UPDATE auth_sessions SET device_approver_manages_keys = NULL WHERE id = $1`, c.SessionID)
			}},
		{name: "addpw-request-gone", approver: env.keySession,
			after: func(t *testing.T, _ *Claims, requestID string) {
				env.exec(t, `DELETE FROM device_login_requests WHERE id = $1`, requestID)
			}},
		{name: "addpw-device-old", approver: env.keySession, after: env.agedPastWindow, want: ErrRecentSignInRequired},
		// Inside the window too: nothing records how it was approved.
		{name: "addpw-noorigin-fresh", direct: env.noOrigin, want: ErrRecentSignInRequired},
		{name: "addpw-noorigin-old", direct: env.noOrigin, after: env.agedPastWindow, want: ErrRecentSignInRequired},
		{name: "addpw-appkey-old", direct: env.keySession, after: env.agedPastWindow},
	} {
		user := env.localAccount(t, tc.name, models.RoleUser)
		env.passwordless(t, user)
		var caller *Claims
		var requestID string
		if tc.direct != nil {
			caller = tc.direct(t, user)
		} else {
			caller, requestID = env.deviceSignedIn(t, user, tc.approver)
		}
		if tc.after != nil {
			tc.after(t, caller, requestID)
		}
		if !env.offered(t, caller) {
			t.Fatalf("%s: add_password not offered", tc.name)
		}
		err := env.signIn.AddPassword(ctx, caller, ActingProfile{}, chosen)
		if !errors.Is(err, tc.want) {
			t.Fatalf("%s: add = %v, want %v", tc.name, err, tc.want)
		}
		if hash, _, _ := env.accountPassword(t, user.ID); (hash != "") != (tc.want == nil) {
			t.Fatalf("%s: stored password %v, want %v", tc.name, hash != "", tc.want == nil)
		}
	}
}

// openedBy opens a session of user that the given way of signing in opened.
func (e *keyEnv) openedBy(via string) func(*testing.T, *models.User) *Claims {
	return func(t *testing.T, user *models.User) *Claims {
		t.Helper()
		return e.loginSession(t, user, via, nil)
	}
}

// noOrigin opens a session of user with no record of how it was opened, as
// one from before that record was kept.
func (e *keyEnv) noOrigin(t *testing.T, user *models.User) *Claims {
	t.Helper()
	claims := e.loginSession(t, user, models.SessionOpenedPassword, nil)
	e.exec(t, `UPDATE auth_sessions SET opened_via = NULL WHERE id = $1`, claims.SessionID)
	return claims
}

// keySession opens a session of user with one of its own device keys, as the
// Silo app's key sign-in does.
func (e *keyEnv) keySession(t *testing.T, user *models.User) *Claims {
	t.Helper()
	key, err := e.signIn.keys.InsertDeviceKey(t.Context(), NewDeviceKey{UserID: user.ID, PublicKey: newTestKey(t).pub,
		Kind: models.DeviceKeyKindDevice, Name: "Phone", EnrolledVia: models.AppKeyEnrolledSession})
	if err != nil {
		t.Fatal(err)
	}
	session := models.AuthSession{ID: uuid.NewString(), UserID: user.ID, DeviceName: "Phone",
		ExpiresAt: time.Now().Add(time.Hour), DeviceKeyID: &key.ID, OpenedVia: models.SessionOpenedAppKey}
	if err := e.svc.sessions.Create(t.Context(), session); err != nil {
		t.Fatal(err)
	}
	return &Claims{UserID: user.ID, Role: user.Role, SessionID: session.ID, TokenType: TokenTypeAccess}
}

// agedPastWindow moves the session's opening back past
// AddPasswordDeviceSignInWindow.
func (e *keyEnv) agedPastWindow(t *testing.T, caller *Claims, _ string) {
	t.Helper()
	e.exec(t, `UPDATE auth_sessions SET created_at = clock_timestamp() - make_interval(secs => $2) - INTERVAL '1 minute'
		WHERE id = $1`, caller.SessionID, AddPasswordDeviceSignInWindow.Seconds())
}

// deviceSignedIn signs a device in to user's account the way a TV does: it
// starts a device sign-in, a session approver opens approves it (nil: a
// password session approves it in advance), and the device collects its
// session. It returns the device's claims and the request's ID.
func (e *keyEnv) deviceSignedIn(t *testing.T, user *models.User, approver func(*testing.T, *models.User) *Claims) (*Claims, string) {
	t.Helper()
	devices := NewDeviceLoginService(e.pool, NewUserRepository(e.pool), e.jwt, NewSessionRepository(e.pool), nil, nil)
	var deviceCode, secret, requestID string
	if approver == nil {
		deviceCode, secret, requestID = e.approvedInAdvance(t, devices, user)
	} else {
		deviceCode, secret, requestID = e.approvedWaiting(t, devices, user, approver(t, user))
	}
	t.Cleanup(func() {
		_, _ = e.pool.Exec(context.WithoutCancel(t.Context()), `DELETE FROM device_login_requests WHERE id = $1`, requestID)
	})
	poll, err := devices.Poll(t.Context(), deviceCode, secret)
	if err != nil || poll.TokenPair == nil {
		t.Fatalf("collect: %+v, %v", poll, err)
	}
	return &Claims{UserID: user.ID, Role: user.Role, SessionID: poll.TokenPair.SessionID, TokenType: TokenTypeAccess}, requestID
}

// approvedInAdvance has a password session of user approve a device sign-in
// in advance. It returns the device code, the binding secret and the
// request's ID.
func (e *keyEnv) approvedInAdvance(t *testing.T, devices *DeviceLoginService, user *models.User) (deviceCode, secret, requestID string) {
	t.Helper()
	by := e.loginSession(t, user, models.SessionOpenedPassword, nil)
	secret, binding := preapprovalSecret(t)
	preapproved, err := devices.Preapprove(WithClaims(t.Context(), by), DevicePreapprovalInput{DeviceName: "TV " + e.suffix, Binding: binding}, user.ID)
	if err != nil {
		t.Fatalf("approve in advance: %v", err)
	}
	return preapproved.DeviceCode, secret, preapproved.ID
}

// approvedWaiting starts a device sign-in and has the session by approve it
// while it waits. It returns the device code, no binding secret and the
// request's ID.
func (e *keyEnv) approvedWaiting(t *testing.T, devices *DeviceLoginService, user *models.User, by *Claims) (deviceCode, secret, requestID string) {
	t.Helper()
	start, err := devices.Start(t.Context(), DeviceLoginStartInput{DeviceName: "TV " + e.suffix})
	if err != nil {
		t.Fatal(err)
	}
	if err := devices.Approve(WithClaims(t.Context(), by), DeviceLoginLookupInput{UserCode: start.UserCode}, user.ID); err != nil {
		t.Fatalf("approve: %v", err)
	}
	if err := e.pool.QueryRow(t.Context(), `SELECT id FROM device_login_requests WHERE auth_session_id IS NULL AND approved_by_user_id = $1 AND status = $2`,
		user.ID, DeviceLoginStatusApproved).Scan(&requestID); err != nil {
		t.Fatal(err)
	}
	return start.DeviceCode, "", requestID
}

func addPasswordLocalOff(t *testing.T, env *keyEnv) {
	ctx := t.Context()
	env.setSettingRestored(t, config.AuthLocalPasswordLoginSettingKey, "false")
	member := env.localAccount(t, "addpw-off", models.RoleUser)
	env.passwordless(t, member)
	memberSession := env.loginSession(t, member, models.SessionOpenedPassword, nil)
	if env.offered(t, memberSession) {
		t.Fatal("add_password offered with local passwords off")
	}
	if err := env.signIn.AddPassword(ctx, memberSession, ActingProfile{}, chosen); !errors.Is(err, ErrLocalLoginDisabled) {
		t.Fatalf("add = %v, want ErrLocalLoginDisabled", err)
	}
	if hash, _, _ := env.accountPassword(t, member.ID); hash != "" {
		t.Fatal("a refused add stored a password")
	}
	// The break-glass administrator is the recovery account: its
	// password always signs in, so it may add one.
	admin := env.localAccount(t, "addpw-glass", models.RoleAdmin)
	env.exec(t, `UPDATE users SET break_glass = true WHERE id = $1`, admin.ID)
	env.passwordless(t, admin)
	if err := env.signIn.AddPassword(ctx, env.loginSession(t, admin, models.SessionOpenedPassword, nil), ActingProfile{}, chosen); err != nil {
		t.Fatalf("break-glass add: %v", err)
	}
	if _, signedIn, err := env.svc.Login(ctx, admin.Username, chosen, "test", ""); err != nil || signedIn.ID != admin.ID {
		t.Fatalf("break-glass sign-in with local passwords off = %v, %v", signedIn, err)
	}
}

func addPasswordNetworkProvider(t *testing.T, env *keyEnv) {
	ctx := t.Context()
	env.exec(t, `UPDATE plugin_auth_bindings SET capability_id = 'tailscale' WHERE plugin_installation_id = $1`, env.installationID)
	env.exec(t, `INSERT INTO plugin_capabilities (plugin_installation_id, capability_type, capability_id, metadata)
		VALUES ($1, 'auth_provider.v1', 'tailscale', '{"auth_modes":["network"]}') ON CONFLICT DO NOTHING`, env.installationID)
	env.exec(t, `UPDATE plugin_auth_bindings SET enabled = true WHERE plugin_installation_id = $1`, env.installationID)
	env.exec(t, `UPDATE plugin_installations SET enabled = true WHERE id = $1`, env.installationID)
	// A network link leaves the password alone, so it doesn't manage
	// the account; its refusal is password sign-in's own rule.
	env.exec(t, `UPDATE plugin_auth_identities SET last_check_status = $2, pending_refusal = '' WHERE id = $1`, env.identityID, CheckStatusNotPermitted)
	caller := env.loginSession(t, env.user, models.SessionOpenedPassword, nil)
	if env.offered(t, caller) {
		t.Fatal("add_password offered while the network provider refuses")
	}
	if err := env.signIn.AddPassword(ctx, caller, ActingProfile{}, chosen); !errors.Is(err, ErrNotPermitted) {
		t.Fatalf("add while the network provider refuses = %v, want ErrNotPermitted", err)
	}
	env.exec(t, `UPDATE plugin_auth_identities SET last_check_status = $2 WHERE id = $1`, env.identityID, CheckStatusActive)
	if err := env.signIn.AddPassword(ctx, caller, ActingProfile{}, chosen); err != nil {
		t.Fatalf("add once permitted: %v", err)
	}
}

// A person adding a password and an administrator setting one at the same
// moment end with exactly one of the two, whichever the account lock lets
// write first, and the other is told so: never a silent overwrite either way.
// The administrator first: the person's add finds a password (409). The
// person first: the administrator's write, made against the revision it read
// before, is refused (412 precondition_failed at the route). Row-lock queueing
// orders the two deterministically.
func TestAddAccountPasswordRacesAdminDB(t *testing.T) {
	env := newKeyEnv(t, "addpwrace")
	ctx := t.Context()
	users := NewUserRepository(env.pool)
	const personChose, adminChose = "person chosen password", "admin chosen password"
	adminSets := func(id int, revision int64) error {
		// As updateAdminUser sends it: a password turns local sign-in on and
		// signs the account out everywhere.
		_, err := users.MutateAdminAccount(ctx, id, revision, &models.UpdateUserInput{Password: new(adminChose), LocalPasswordLoginEnabled: new(true)},
			func(*models.User, pgx.Tx) (bool, error) { return true, nil })
		return err
	}
	signsIn := func(t *testing.T, user *models.User, password string) bool {
		t.Helper()
		_, _, err := env.svc.Login(ctx, user.Username, password, "test", "")
		return err == nil
	}

	t.Run("the administrator first", func(t *testing.T) {
		user := env.localAccount(t, "addpwrace-admin", models.RoleUser)
		env.passwordless(t, user)
		caller := env.loginSession(t, user, models.SessionOpenedPassword, nil)
		blocker, err := env.pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = blocker.Rollback(ctx) }()
		if _, err := blocker.Exec(ctx, `SELECT 1 FROM users WHERE id = $1 FOR UPDATE`, user.ID); err != nil {
			t.Fatal(err)
		}
		adminDone, addDone := make(chan error, 1), make(chan error, 1)
		go func() { adminDone <- adminSets(user.ID, -1) }()
		waitForLockWaitersWhile(t, env.pool, 1, adminDone)
		go func() { addDone <- env.signIn.AddPassword(ctx, caller, ActingProfile{}, personChose) }()
		waitForLockWaitersWhile(t, env.pool, 2, addDone)
		if err := blocker.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
		if err := <-adminDone; err != nil {
			t.Fatalf("administrator's write: %v", err)
		}
		if err := <-addDone; !errors.Is(err, ErrPasswordAlreadySet) {
			t.Fatalf("person's add after it = %v, want ErrPasswordAlreadySet", err)
		}
		if !signsIn(t, user, adminChose) || signsIn(t, user, personChose) {
			t.Fatal("the stored password is not the administrator's")
		}
	})

	t.Run("the person first", func(t *testing.T) {
		user := env.localAccount(t, "addpwrace-person", models.RoleUser)
		env.passwordless(t, user)
		read, err := users.GetAdminSnapshot(ctx, user.ID)
		if err != nil {
			t.Fatal(err)
		}
		if err := env.signIn.AddPassword(ctx, env.loginSession(t, user, models.SessionOpenedPassword, nil), ActingProfile{}, personChose); err != nil {
			t.Fatalf("person's add: %v", err)
		}
		if err := adminSets(user.ID, read.Revision); !errors.Is(err, ErrAdminUserRevision) {
			t.Fatalf("administrator's write against the revision it read = %v, want ErrAdminUserRevision", err)
		}
		if !signsIn(t, user, personChose) || signsIn(t, user, adminChose) {
			t.Fatal("the stored password is not the person's")
		}
	})
}
