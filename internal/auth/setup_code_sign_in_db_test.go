package auth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/auditmutation"
	"github.com/Silo-Server/silo-server/internal/auditmutation/audittest"
	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/models"
)

// newSetupCodeEnv is a key env on a server that doesn't enroll app keys
// (SILO_SYNC_ENABLED off, the default) with the auth.app_key_sign_in switch
// off too: setup codes must work there.
func newSetupCodeEnv(t *testing.T, label string) *keyEnv {
	t.Helper()
	env := newKeyEnv(t, label)
	env.signIn = NewAppKeySignIn(env.pool, env.svc, ExistingAppKeysOnly)
	env.signIn.now = func() time.Time { return env.now }
	env.setSettingRestored(t, config.AuthAppKeySignInSettingKey, "false")
	return env
}

// issueSetupCode issues a setup code from claims, acting as no profile.
func (e *keyEnv) issueSetupCode(t *testing.T, claims *Claims) IssuedAppCode {
	t.Helper()
	issued, err := e.signIn.IssueSessionAppCode(t.Context(), claims, ActingProfile{}, AppCodePurposeSetup)
	if err != nil {
		t.Fatalf("issue setup code: %v", err)
	}
	return issued
}

// signInWithCode trades code for a session from a phone that reported its
// device in the X-Silo-Device-* headers.
func (e *keyEnv) signInWithCode(t *testing.T, code string) (*TokenPair, error) {
	t.Helper()
	h := http.Header{}
	h.Set("X-Silo-Device-Id", "8d2f6a4e-3c1b-4e5f-9a7d-0b1c2d3e4f50")
	h.Set("X-Silo-Device-Name", "Alex's iPhone")
	h.Set("X-Silo-Device-Platform", "ios")
	return e.signIn.SignInWithSetupCode(WithClientDevice(t.Context(), h), SetupCodeSignIn{Code: code, IP: "203.0.113.9", DeviceName: "Silo/1.0"})
}

// codeSpent reports whether code's row is redeemed.
func (e *keyEnv) codeSpent(t *testing.T, handle string) bool {
	t.Helper()
	var spent bool
	if err := e.pool.QueryRow(t.Context(), `SELECT redeemed_at IS NOT NULL FROM auth_app_codes WHERE handle = $1`, handle).Scan(&spent); err != nil {
		t.Fatal(err)
	}
	return spent
}

// One-tap sign-in without Silo Sync: a setup code is issued, previewed and
// traded for an ordinary login session on a server that enrolls no app keys
// and has the app key switch off. The session records the phone and the
// issuing session's provider binding, the panel's status names it, the code
// works once, and "Not you? Remove it" ends the session.
func TestSignInWithSetupCodeDB(t *testing.T) {
	env := newSetupCodeEnv(t, "setupsignin")
	ctx := t.Context()
	user := env.localAccount(t, "setupsignin-alex", models.RoleUser)
	issuing := env.loginSession(t, user, models.SessionOpenedPassword, nil)
	issued := env.issueSetupCode(t, issuing)
	if !issued.LinkAllowed {
		t.Fatalf("issued = %+v, want a link-allowed code", issued)
	}
	if preview, err := env.signIn.PreviewAppCode(ctx, issued.Code, AppCodePreviewFor{Session: true}); err != nil || preview.AccountName != user.Username {
		t.Fatalf("preview = %+v, %v", preview, err)
	}
	pair, err := env.signInWithCode(t, issued.Code)
	if err != nil {
		t.Fatalf("sign in: %v", err)
	}
	if pair.AccessToken == "" || pair.RefreshToken == "" || pair.User == nil || pair.User.ID != user.ID {
		t.Fatalf("pair = %+v", pair)
	}
	session, err := env.svc.sessions.GetByID(ctx, pair.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	var openedVia string
	if err := env.pool.QueryRow(ctx, `SELECT opened_via FROM auth_sessions WHERE id = $1`, pair.SessionID).Scan(&openedVia); err != nil {
		t.Fatal(err)
	}
	if openedVia != models.SessionOpenedSetupCode || session.DeviceName != "Alex's iPhone" || session.DevicePlatform != "ios" ||
		session.IdentityID != nil || session.UserID != user.ID {
		t.Fatalf("session = %+v", session)
	}
	if _, err := env.signInWithCode(t, issued.Code); !errors.Is(err, ErrAppCodeInvalid) {
		t.Fatalf("second sign-in: %v", err)
	}
	if _, err := env.signIn.PreviewAppCode(ctx, issued.Code, AppCodePreviewFor{Session: true}); !errors.Is(err, ErrAppCodeInvalid) {
		t.Fatalf("preview of a used code: %v", err)
	}
	status, err := env.signIn.ReadSessionAppCode(ctx, issuing, issued.Handle)
	if err != nil || status.State != AppCodeStateUsed || status.Device != nil || status.Session == nil ||
		status.Session.ID != pair.SessionID || status.Session.DeviceName != "Alex's iPhone" || status.Session.Platform != "ios" {
		t.Fatalf("status = %+v, %v", status, err)
	}

}

// "Not you? Remove it" on a code traded for a session ends that session,
// and only it, and is audited once: a repeat ends nothing more.
func TestUndoSetupCodeSignInDB(t *testing.T) {
	env := newSetupCodeEnv(t, "setupsigninundo")
	ctx := t.Context()
	user := env.localAccount(t, "setupsigninundo-alex", models.RoleUser)
	issuing := env.loginSession(t, user, models.SessionOpenedPassword, nil)
	issued := env.issueSetupCode(t, issuing)
	pair, err := env.signInWithCode(t, issued.Code)
	if err != nil {
		t.Fatalf("sign in: %v", err)
	}
	undoCtx := env.addedCtx(t, "/api/v2/auth/app-codes/{id}/undo", &user.ID)
	replaced, ended, err := env.signIn.UndoSetupAppCode(undoCtx, issuing, issued.Handle)
	if err != nil || replaced || len(ended) != 1 || ended[0] != pair.SessionID {
		t.Fatalf("undo = %v, ended %v, %v; want the code's session %s ended", replaced, ended, err, pair.SessionID)
	}
	if live, err := env.svc.LoginSessionActive(ctx, pair.SessionID); err != nil || live {
		t.Fatalf("the code's session is live after the undo: %v, %v", live, err)
	}
	if live, err := env.svc.LoginSessionActive(ctx, issuing.SessionID); err != nil || !live {
		t.Fatalf("the undo ended the issuing session: %v, %v", live, err)
	}
	if status, err := env.signIn.ReadSessionAppCode(ctx, issuing, issued.Handle); err != nil || status.Session != nil {
		t.Fatalf("status after the undo = %+v, %v", status, err)
	}
	row := audittest.One(t, env.pool, auditmutation.ActionAppCodeSetupUndone, auditmutation.TargetUser, strconv.Itoa(user.ID))
	if got := audittest.Value(row.Change(t, auditFieldEndedLoginSession).Before); got != `"`+pair.SessionID+`"` {
		t.Fatalf("ended session = %s, want %s", got, pair.SessionID)
	}
	// A repeat ends nothing more, so it records nothing more.
	if _, _, err := env.signIn.UndoSetupAppCode(env.addedCtx(t, "/api/v2/auth/app-codes/{id}/undo", &user.ID), issuing, issued.Handle); err != nil {
		t.Fatalf("a repeated undo: %v", err)
	}
	audittest.One(t, env.pool, auditmutation.ActionAppCodeSetupUndone, auditmutation.TargetUser, strconv.Itoa(user.ID))
}

// Every refusal is the same ErrAppCodeInvalid, and a refusal after the code
// is read leaves it good: only a setup code signs in, never an
// administrator's, a disabled account's, one that must change its password,
// an expired one, one whose issuing session ended, or one the sign-in policy
// now refuses.
func TestSignInWithSetupCodeRefusalsDB(t *testing.T) {
	env := newSetupCodeEnv(t, "setuprefuse")
	ctx := t.Context()

	t.Run("an administrator's account", func(t *testing.T) {
		admin := env.localAccount(t, "setuprefuse-admin", models.RoleAdmin)
		if _, err := env.signIn.IssueSessionAppCode(ctx, env.loginSession(t, admin, models.SessionOpenedPassword, nil), ActingProfile{}, AppCodePurposeSetup); !errors.Is(err, ErrSetupCodeAdministrator) {
			t.Fatalf("issue for an administrator: %v", err)
		}
		promoted := env.localAccount(t, "setuprefuse-promoted", models.RoleUser)
		issued := env.issueSetupCode(t, env.loginSession(t, promoted, models.SessionOpenedPassword, nil))
		env.exec(t, `UPDATE users SET role = $1 WHERE id = $2`, models.RoleAdmin, promoted.ID)
		if _, err := env.signInWithCode(t, issued.Code); !errors.Is(err, ErrAppCodeInvalid) {
			t.Fatalf("err = %v", err)
		}
		if env.codeSpent(t, issued.Handle) {
			t.Fatal("a refused sign-in spent the code")
		}
	})
	t.Run("a disabled account, enabled again", func(t *testing.T) {
		user := env.localAccount(t, "setuprefuse-disabled", models.RoleUser)
		issued := env.issueSetupCode(t, env.loginSession(t, user, models.SessionOpenedPassword, nil))
		env.exec(t, `UPDATE users SET enabled = false WHERE id = $1`, user.ID)
		if _, err := env.signInWithCode(t, issued.Code); !errors.Is(err, ErrAppCodeInvalid) {
			t.Fatalf("err = %v", err)
		}
		env.exec(t, `UPDATE users SET enabled = true WHERE id = $1`, user.ID)
		if _, err := env.signInWithCode(t, issued.Code); err != nil {
			t.Fatalf("the refusal didn't leave the code good: %v", err)
		}
	})
	t.Run("a temporary password", func(t *testing.T) {
		user := env.localAccount(t, "setuprefuse-temp", models.RoleUser)
		issued := env.issueSetupCode(t, env.loginSession(t, user, models.SessionOpenedPassword, nil))
		env.exec(t, `UPDATE users SET password_change_required = true WHERE id = $1`, user.ID)
		if _, err := env.signInWithCode(t, issued.Code); !errors.Is(err, ErrAppCodeInvalid) {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("expired", func(t *testing.T) {
		user := env.localAccount(t, "setuprefuse-expired", models.RoleUser)
		issued := env.issueSetupCode(t, env.loginSession(t, user, models.SessionOpenedPassword, nil))
		env.exec(t, `UPDATE auth_app_codes SET expires_at = now() - interval '1 second' WHERE handle = $1`, issued.Handle)
		if _, err := env.signInWithCode(t, issued.Code); !errors.Is(err, ErrAppCodeInvalid) {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("its issuing session ended", func(t *testing.T) {
		user := env.localAccount(t, "setuprefuse-ended", models.RoleUser)
		issuing := env.loginSession(t, user, models.SessionOpenedPassword, nil)
		issued := env.issueSetupCode(t, issuing)
		env.exec(t, `UPDATE auth_sessions SET revoked_at = now() WHERE id = $1`, issuing.SessionID)
		if _, err := env.signInWithCode(t, issued.Code); !errors.Is(err, ErrAppCodeInvalid) {
			t.Fatalf("err = %v", err)
		}
		if env.codeSpent(t, issued.Handle) {
			t.Fatal("a refused sign-in spent the code")
		}
	})
	t.Run("local password sign-in turned off", func(t *testing.T) {
		t.Cleanup(saveSettings(t, env.pool, config.AuthLocalPasswordLoginSettingKey))
		user := env.localAccount(t, "setuprefuse-policy", models.RoleUser)
		issued := env.issueSetupCode(t, env.loginSession(t, user, models.SessionOpenedPassword, nil))
		env.setSetting(t, config.AuthLocalPasswordLoginSettingKey, "false")
		if _, err := env.signIn.PreviewAppCode(ctx, issued.Code, AppCodePreviewFor{Session: true}); !errors.Is(err, ErrAppCodeInvalid) {
			t.Fatalf("preview: %v", err)
		}
		if _, err := env.signInWithCode(t, issued.Code); !errors.Is(err, ErrAppCodeInvalid) {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("an unknown code", func(t *testing.T) {
		if _, err := env.signInWithCode(t, "q0yR3lbxN7D5mE4pTH2n6Qv8sK1aWcJfUgXoYdZiBtM"); !errors.Is(err, ErrAppCodeInvalid) {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("an Open in Silo code needs enrollment", func(t *testing.T) {
		user := env.localAccount(t, "setuprefuse-nosync", models.RoleUser)
		if _, err := env.signIn.IssueSessionAppCode(ctx, env.loginSession(t, user, models.SessionOpenedPassword, nil), ActingProfile{}, ""); !errors.Is(err, ErrAppKeySignInDisabled) {
			t.Fatalf("err = %v", err)
		}
	})
}

// Only a setup code signs in: an Open in Silo code and a sign-in link's code
// enroll keys, so the sign-in refuses them even where app keys enroll.
func TestSignInWithSetupCodeRefusesOtherCodesDB(t *testing.T) {
	synced := newKeyEnv(t, "setuprefusesync")
	t.Run("an Open in Silo code", func(t *testing.T) {
		synced.setSettingRestored(t, config.AuthAppKeySignInSettingKey, "true")
		user := synced.localAccount(t, "setuprefuse-open", models.RoleUser)
		code := synced.issueAppCode(t, synced.loginSession(t, user, models.SessionOpenedPassword, nil))
		if _, err := synced.signInWithCode(t, code); !errors.Is(err, ErrAppCodeInvalid) {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("a sign-in link's code", func(t *testing.T) {
		synced.setSettingRestored(t, config.AuthAppKeySignInSettingKey, "true")
		user := synced.localAccount(t, "setuprefuse-link", models.RoleUser)
		got := synced.linkCode(t, user)
		if got.AppCode == nil {
			t.Fatalf("no code: %+v", got)
		}
		if _, err := synced.signInWithCode(t, got.AppCode.Code); !errors.Is(err, ErrAppCodeInvalid) {
			t.Fatalf("err = %v", err)
		}
	})
}

// A provider session's code signs in with local passwords off, and the new
// session continues the provider identity, as a key it enrolled would.
func TestSignInWithSetupCodeKeepsProviderBindingDB(t *testing.T) {
	env := newSetupCodeEnv(t, "setupprovider")
	t.Cleanup(saveSettings(t, env.pool, config.AuthLocalPasswordLoginSettingKey))
	env.setSetting(t, config.AuthLocalPasswordLoginSettingKey, "false")
	issued := env.issueSetupCode(t, env.loginSession(t, env.user, models.SessionOpenedProvider, &env.identityID))
	pair, err := env.signInWithCode(t, issued.Code)
	if err != nil {
		t.Fatalf("sign in: %v", err)
	}
	session, err := env.svc.sessions.GetByID(t.Context(), pair.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	if session.IdentityID == nil || *session.IdentityID != env.identityID || session.ProviderSince == nil {
		t.Fatalf("session = %+v, want identity %d", session, env.identityID)
	}
}

// A setup code may have traveled in a link, so its session may leave
// nothing behind that outlives it: it can't issue another code, read or
// manage keys, or be handed a credential, and it sees only itself among the
// account's sessions. It may approve a device sign-in, which "Not you?
// Remove it" ends with it (TestSetupCodeSessionApprovalsAreUndoneDB).
func TestSetupCodeSessionIsLimitedDB(t *testing.T) {
	env := newSetupCodeEnv(t, "setuplimited")
	ctx := t.Context()
	user := env.localAccount(t, "setuplimited-alex", models.RoleUser)
	issued := env.issueSetupCode(t, env.loginSession(t, user, models.SessionOpenedPassword, nil))
	pair, err := env.signInWithCode(t, issued.Code)
	if err != nil {
		t.Fatal(err)
	}
	claims := &Claims{UserID: user.ID, Role: user.Role, SessionID: pair.SessionID, TokenType: TokenTypeAccess}
	// Its refusals are ErrSetupCodeSessionNotAllowed, which is also
	// ErrSessionNotAllowed, so every existing check still holds.
	setupRefusal := func(what string, err error) {
		t.Helper()
		if !errors.Is(err, ErrSetupCodeSessionNotAllowed) || !errors.Is(err, ErrSessionNotAllowed) {
			t.Errorf("%s: %v", what, err)
		}
	}
	for _, action := range []SessionAction{ActionManageKeys, ActionReadKeys, ActionIssueCredential} {
		setupRefusal(fmt.Sprintf("action %d", action), SessionAllows(ctx, env.pool, claims, action))
	}
	if err := SessionAllows(ctx, env.pool, claims, ActionApproveDeviceSignIn); err != nil {
		t.Errorf("approving a device sign-in: %v", err)
	}
	setupRefusal("credential", SessionMayIssueCredential(ctx, env.pool, claims))
	_, err = env.signIn.IssueSessionAppCode(ctx, claims, ActingProfile{}, AppCodePurposeSetup)
	setupRefusal("issue from the code's session", err)
	// A device sign-in's session keeps the plain refusal.
	device := env.loginSession(t, user, models.SessionOpenedDeviceLogin, nil)
	if err := SessionAllows(ctx, env.pool, device, ActionManageKeys); !errors.Is(err, ErrSessionNotAllowed) || errors.Is(err, ErrSetupCodeSessionNotAllowed) {
		t.Errorf("device sign-in: %v", err)
	}
	if limited, err := env.svc.SessionLimitedToItself(ctx, pair.SessionID); err != nil || !limited {
		t.Errorf("limited = %v, %v", limited, err)
	}
	// Ending another of the account's sessions is out of its reach, with
	// its own refusal; a device sign-in's keeps the plain one.
	other := env.loginSession(t, user, models.SessionOpenedPassword, nil)
	err = env.svc.RevokeSessionChecked(ctx, pair.SessionID, other.SessionID, user.ID, nil)
	if !errors.Is(err, ErrSetupCodeSessionOutOfReach) || !errors.Is(err, ErrSessionOutOfReach) || !errors.Is(err, ErrSetupCodeSessionNotAllowed) {
		t.Errorf("ending another session: %v", err)
	}
	tv := env.loginSession(t, user, models.SessionOpenedDeviceLogin, nil)
	if err := env.svc.RevokeSessionChecked(ctx, tv.SessionID, other.SessionID, user.ID, nil); !errors.Is(err, ErrSessionOutOfReach) || errors.Is(err, ErrSetupCodeSessionNotAllowed) {
		t.Errorf("a device sign-in ending another session: %v", err)
	}
	access, err := ReadSessionKeyAccess(ctx, env.pool, claims)
	if err != nil || access.List || access.Manage || !access.SignInAgain {
		t.Errorf("key access = %+v, %v", access, err)
	}
}

// recordingAttempts counts the addresses a sign-in trusts for the account's
// password guesses.
type recordingAttempts struct {
	mu      sync.Mutex
	trusted int
}

func (r *recordingAttempts) Reserve(context.Context, string, string, string) (SignInLane, time.Duration, bool) {
	return SignInLane(0), 0, true
}
func (r *recordingAttempts) Reset(context.Context, string, string, SignInLane) {}
func (r *recordingAttempts) Trust(context.Context, []string, string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.trusted++
}
func (r *recordingAttempts) Known(context.Context, string, string) bool { return false }

func (r *recordingAttempts) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.trusted
}

// Neither a setup code's sign-in nor its session's refreshes trust the
// address for the account's password guesses: the code may have traveled in
// a link, and the undo couldn't take that trust back. A password session's
// refresh still trusts its address. After the undo the session's refresh
// token is refused.
func TestSetupCodeSignInTrustAndRefreshDB(t *testing.T) {
	env := newSetupCodeEnv(t, "setuptrust")
	ctx := t.Context()
	attempts := &recordingAttempts{}
	env.svc.SetSignInAttempts(attempts)
	t.Cleanup(func() { env.svc.SetSignInAttempts(nil) })
	user := env.localAccount(t, "setuptrust-alex", models.RoleUser)
	issuing := env.loginSession(t, user, models.SessionOpenedPassword, nil)
	issued := env.issueSetupCode(t, issuing)
	pair, err := env.signInWithCode(t, issued.Code)
	if err != nil {
		t.Fatal(err)
	}
	if n := attempts.count(); n != 0 {
		t.Fatalf("the sign-in trusted %d sources", n)
	}
	refreshed, err := env.svc.Refresh(ctx, pair.RefreshToken)
	if err != nil {
		t.Fatalf("refresh: %v", err)
	}
	if n := attempts.count(); n != 0 {
		t.Fatalf("the setup code session's refresh trusted %d sources", n)
	}

	// Contrast: the issuing password session's refresh trusts its address.
	passwordRefresh, err := env.jwt.GenerateRefreshToken(user.ID, user.Role, issuing.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.svc.Refresh(ctx, passwordRefresh); err != nil {
		t.Fatalf("password session refresh: %v", err)
	}
	if n := attempts.count(); n != 1 {
		t.Fatalf("the password session's refresh trusted %d sources, want 1", n)
	}

	if _, _, err := env.signIn.UndoSetupAppCode(ctx, issuing, issued.Handle); err != nil {
		t.Fatal(err)
	}
	if _, err := env.svc.Refresh(ctx, refreshed.RefreshToken); !errors.Is(err, ErrSessionRevoked) {
		t.Fatalf("refresh after the undo: %v", err)
	}
}

// Of two sign-ins with one code at once, exactly one gets a session.
func TestSetupCodeSignInConcurrentDB(t *testing.T) {
	env := newSetupCodeEnv(t, "setupconcurrent")
	user := env.localAccount(t, "setupconcurrent-alex", models.RoleUser)
	issued := env.issueSetupCode(t, env.loginSession(t, user, models.SessionOpenedPassword, nil))
	errs := make([]error, 2)
	var wg sync.WaitGroup
	for i := range errs {
		wg.Go(func() { _, errs[i] = env.signInWithCode(t, issued.Code) })
	}
	wg.Wait()
	ok, refused := 0, 0
	for _, err := range errs {
		switch {
		case err == nil:
			ok++
		case errors.Is(err, ErrAppCodeInvalid):
			refused++
		default:
			t.Fatalf("unexpected error: %v", err)
		}
	}
	if ok != 1 || refused != 1 {
		t.Fatalf("%d signed in, %d refused; want one of each", ok, refused)
	}
	var sessions int
	if err := env.pool.QueryRow(t.Context(), `SELECT count(*) FROM auth_sessions WHERE user_id = $1 AND opened_via = $2`,
		user.ID, models.SessionOpenedSetupCode).Scan(&sessions); err != nil || sessions != 1 {
		t.Fatalf("setup code sessions = %d, %v", sessions, err)
	}
}

// A provider session's code stops working when the issuing session moves
// to another identity, and while a provider re-check refuses the identity.
func TestSetupCodeSignInFollowsTheProviderDB(t *testing.T) {
	env := newSetupCodeEnv(t, "setupproviderrefuse")
	t.Run("the issuing session moved off the identity", func(t *testing.T) {
		issuing := env.loginSession(t, env.user, models.SessionOpenedProvider, &env.identityID)
		issued := env.issueSetupCode(t, issuing)
		env.exec(t, `UPDATE auth_sessions SET identity_id = NULL, provider_since = NULL WHERE id = $1`, issuing.SessionID)
		if _, err := env.signInWithCode(t, issued.Code); !errors.Is(err, ErrAppCodeInvalid) {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("a re-check refused the identity", func(t *testing.T) {
		issued := env.issueSetupCode(t, env.loginSession(t, env.user, models.SessionOpenedProvider, &env.identityID))
		env.exec(t, `UPDATE plugin_auth_identities SET last_check_status = $2 WHERE id = $1`, env.identityID, CheckStatusNotPermitted)
		t.Cleanup(func() {
			_, _ = env.pool.Exec(context.WithoutCancel(t.Context()), `UPDATE plugin_auth_identities SET last_check_status = $2 WHERE id = $1`,
				env.identityID, CheckStatusActive)
		})
		if _, err := env.signIn.PreviewAppCode(t.Context(), issued.Code, AppCodePreviewFor{Session: true}); !errors.Is(err, ErrAppCodeInvalid) {
			t.Fatalf("preview: %v", err)
		}
		if _, err := env.signInWithCode(t, issued.Code); !errors.Is(err, ErrAppCodeInvalid) {
			t.Fatalf("err = %v", err)
		}
	})
}

// "Continue as" is offered exactly when the redeem the app names would
// sign it in. With app keys enrolling (Sync on), the app-key preview answers
// an Open in Silo or sign-in link code, but the session preview never does:
// signInWithAppCode takes only setup codes. Without enrollment only a setup
// code previews for either. A temporary password stops the session redeem,
// not the app-key one.
func TestPreviewForTheRedeemDB(t *testing.T) {
	ctx := t.Context()
	session := AppCodePreviewFor{Session: true}
	t.Run("sync on", func(t *testing.T) {
		synced := newKeyEnv(t, "setuppreviewsync")
		synced.setSettingRestored(t, config.AuthAppKeySignInSettingKey, "true")
		open := synced.issueAppCode(t, synced.loginSession(t, synced.localAccount(t, "setuppreview-open", models.RoleUser), models.SessionOpenedPassword, nil))
		link := synced.linkCode(t, synced.localAccount(t, "setuppreview-link", models.RoleUser))
		if link.AppCode == nil {
			t.Fatalf("no sign-in link code: %+v", link)
		}
		// An administrator's setup request gets an Open in Silo code.
		admin, err := synced.signIn.IssueSessionAppCode(ctx, synced.loginSession(t, synced.localAccount(t, "setuppreview-admin", models.RoleAdmin), models.SessionOpenedPassword, nil), ActingProfile{}, AppCodePurposeSetup)
		if err != nil {
			t.Fatal(err)
		}
		for name, code := range map[string]string{"Open in Silo": open, "sign-in link": link.AppCode.Code, "an administrator's": admin.Code} {
			if _, err := synced.signIn.PreviewAppCode(ctx, code, AppCodePreviewFor{}); err != nil {
				t.Fatalf("%s, app key: %v", name, err)
			}
			if _, err := synced.signIn.PreviewAppCode(ctx, code, session); !errors.Is(err, ErrAppCodeInvalid) {
				t.Fatalf("%s, session: %v", name, err)
			}
		}
		user := synced.localAccount(t, "setuppreview-temp", models.RoleUser)
		issued := synced.issueSetupCode(t, synced.loginSession(t, user, models.SessionOpenedPassword, nil))
		synced.exec(t, `UPDATE users SET password_change_required = true WHERE id = $1`, user.ID)
		if _, err := synced.signIn.PreviewAppCode(ctx, issued.Code, session); !errors.Is(err, ErrAppCodeInvalid) {
			t.Fatalf("session preview with a temporary password: %v", err)
		}
		// A setup code only ever opens the limited session: the app-key
		// redeem's preview never names it, even with Sync on.
		if _, err := synced.signIn.PreviewAppCode(ctx, issued.Code, AppCodePreviewFor{}); !errors.Is(err, ErrAppCodeInvalid) {
			t.Fatalf("app-key preview of a setup code: %v", err)
		}
	})
	t.Run("sync off", func(t *testing.T) {
		env := newSetupCodeEnv(t, "setuppreviewnosync")
		user := env.localAccount(t, "setuppreview-off", models.RoleUser)
		issued := env.issueSetupCode(t, env.loginSession(t, user, models.SessionOpenedPassword, nil))
		if _, err := env.signIn.PreviewAppCode(ctx, issued.Code, session); err != nil {
			t.Fatalf("session: %v", err)
		}
		if _, err := env.signIn.PreviewAppCode(ctx, issued.Code, AppCodePreviewFor{}); !errors.Is(err, ErrAppCodeInvalid) {
			t.Fatalf("app key: %v", err)
		}
	})
}

// A provider that can't be reached is not a refusal: the preview and the
// sign-in answer it as it is, and the code stays good.
func TestCodeRefusalLetsOutagesThrough(t *testing.T) {
	if got := codeRefusal(ErrProviderUnavailable); !errors.Is(got, ErrProviderUnavailable) || errors.Is(got, ErrAppCodeInvalid) {
		t.Fatalf("provider unavailable = %v", got)
	}
	if got := codeRefusal(ErrProviderCheckIncomplete); errors.Is(got, ErrAppCodeInvalid) {
		t.Fatalf("provider check incomplete = %v", got)
	}
	for _, refusal := range []error{ErrNotPermitted, ErrLocalLoginDisabled, ErrUserDisabled, ErrProviderSignInRequired} {
		if got := codeRefusal(refusal); !errors.Is(got, ErrAppCodeInvalid) {
			t.Fatalf("%v = %v", refusal, got)
		}
	}
}

// Only the session that issued a code undoes it, also when an app traded it
// for a session; the session it opened stays live.
func TestUndoSetupCodeSignInFromAnotherSessionDB(t *testing.T) {
	env := newSetupCodeEnv(t, "setupundoother")
	user := env.localAccount(t, "setupundoother-alex", models.RoleUser)
	issued := env.issueSetupCode(t, env.loginSession(t, user, models.SessionOpenedPassword, nil))
	pair, err := env.signInWithCode(t, issued.Code)
	if err != nil {
		t.Fatal(err)
	}
	other := env.loginSession(t, user, models.SessionOpenedPassword, nil)
	if _, _, err := env.signIn.UndoSetupAppCode(t.Context(), other, issued.Handle); !errors.Is(err, ErrAppCodeInvalid) {
		t.Fatalf("another session's undo: %v", err)
	}
	if live, err := env.svc.LoginSessionActive(t.Context(), pair.SessionID); err != nil || !live {
		t.Fatalf("another session's undo ended the code's session: %v, %v", live, err)
	}
}

// A join code creates an account, so the sign-in refuses it.
func TestSetupCodeSignInRefusesJoinCodeDB(t *testing.T) {
	env := newSetupCodeEnv(t, "setupjoin")
	ctx := t.Context()
	admin := env.localAccount(t, "setupjoin-admin", models.RoleAdmin)
	var invitationID int64
	if err := env.pool.QueryRow(ctx, `INSERT INTO invitations (token_hash, invited_by, expires_at)
		VALUES ($1, $2, now() + interval '1 day') RETURNING id`, uuid.NewString(), admin.ID).Scan(&invitationID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = env.pool.Exec(context.WithoutCancel(t.Context()), `DELETE FROM invitations WHERE id = $1`, invitationID)
	})
	// Issuing a join code reads the app key switch; the sign-in doesn't.
	env.setSettingRestored(t, config.AuthAppKeySignInSettingKey, "true")
	var issued IssuedAppCode
	if err := pgx.BeginFunc(ctx, env.pool, func(tx pgx.Tx) error {
		var err error
		issued, err = IssueJoinAppCodeTx(ctx, tx, JoinAppCode{InvitationID: invitationID, Username: env.name("setupjoin-new"),
			InvitationExpiresAt: time.Now().Add(time.Hour)})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := env.signInWithCode(t, issued.Code); !errors.Is(err, ErrAppCodeInvalid) {
		t.Fatalf("err = %v", err)
	}
}

// The sign-in is audited on the account with the session it opened, the
// counterpart of the undo's ended session, and never the code or its hash.
func TestSetupCodeSignInAuditDB(t *testing.T) {
	env := newSetupCodeEnv(t, "setupaudit")
	user := env.localAccount(t, "setupaudit-alex", models.RoleUser)
	issued := env.issueSetupCode(t, env.loginSession(t, user, models.SessionOpenedPassword, nil))
	ctx := env.addedCtx(t, "/api/v2/auth/app-codes/sign-in", nil)
	pair, err := env.signIn.SignInWithSetupCode(ctx, SetupCodeSignIn{Code: issued.Code, IP: "203.0.113.9"})
	if err != nil {
		t.Fatal(err)
	}
	row := audittest.One(t, env.pool, auditmutation.ActionAppCodeRedeemed, auditmutation.TargetUser, strconv.Itoa(user.ID))
	if got := audittest.Value(row.Change(t, auditFieldLoginSession).After); got != `"`+pair.SessionID+`"` {
		t.Fatalf("login session = %s, want %s", got, pair.SessionID)
	}
	if got := audittest.Value(row.Change(t, auditFieldAppCodeRedeem).After); got != `"session"` {
		t.Fatalf("redeem = %s", got)
	}
	if strings.Contains(row.Raw, issued.Code) {
		t.Fatalf("the audit row carries the code: %s", row.Raw)
	}
}

// The phone a setup code signed in may set up the first TV and hand
// playback to one, and "Not you? Remove it" undoes all of it: the phone's
// session, the TV it approved, a device that TV approved in turn, the
// handoff, and an approval no device has collected yet. Quick Connect and
// approving in advance stay refused. What another session approved is left
// alone, and the audit names what ended.
func TestSetupCodeSessionApprovalsAreUndoneDB(t *testing.T) {
	env := newSetupCodeEnv(t, "setupapprove")
	ctx := t.Context()
	issuing := env.loginSession(t, env.user, models.SessionOpenedProvider, &env.identityID)
	issued := env.issueSetupCode(t, issuing)
	pair, err := env.signInWithCode(t, issued.Code)
	if err != nil {
		t.Fatalf("sign in: %v", err)
	}
	phone := &Claims{UserID: env.user.ID, Role: env.user.Role, SessionID: pair.SessionID, TokenType: TokenTypeAccess}
	devices := NewDeviceLoginService(env.pool, NewUserRepository(env.pool), env.jwt, env.svc.sessions, nil, nil)
	t.Cleanup(func() {
		_, _ = env.pool.Exec(context.WithoutCancel(ctx), `DELETE FROM device_login_requests WHERE device_name LIKE 'setupapprove-%'`)
	})
	start := func(name string) *DeviceLoginStartResult {
		t.Helper()
		started, err := devices.Start(ctx, DeviceLoginStartInput{DeviceName: "setupapprove-" + name + "-" + env.suffix, DevicePlatform: "tvos"})
		if err != nil {
			t.Fatal(err)
		}
		return started
	}
	approveAndCollect := func(name string, approver *Claims) *Claims {
		t.Helper()
		started := start(name)
		if err := devices.Approve(WithClaims(ctx, approver), DeviceLoginLookupInput{UserCode: started.UserCode}, env.user.ID); err != nil {
			t.Fatalf("approve %s: %v", name, err)
		}
		poll, err := devices.Poll(ctx, started.DeviceCode, "")
		if err != nil || poll.TokenPair == nil {
			t.Fatalf("collect %s: %+v, %v", name, poll, err)
		}
		return &Claims{UserID: env.user.ID, Role: env.user.Role, SessionID: poll.TokenPair.SessionID, TokenType: TokenTypeAccess}
	}
	approvedBy := func(sessionID string) string {
		t.Helper()
		var by *string
		if err := env.pool.QueryRow(ctx, `SELECT approved_by_session_id FROM auth_sessions WHERE id = $1`, sessionID).Scan(&by); err != nil {
			t.Fatal(err)
		}
		if by == nil {
			return ""
		}
		return *by
	}

	tv := approveAndCollect("tv", phone)
	if got := approvedBy(tv.SessionID); got != phone.SessionID {
		t.Fatalf("the TV's session was approved by %q, want the phone's %s", got, phone.SessionID)
	}
	nextTV := approveAndCollect("next", tv)
	pending := start("pending")
	if err := devices.Approve(WithClaims(ctx, phone), DeviceLoginLookupInput{UserCode: pending.UserCode}, env.user.ID); err != nil {
		t.Fatalf("approve without collecting: %v", err)
	}
	handoffs, handoffStart, profileID := revocationDevice(t, env.recheckEnv, DeviceLoginPurposeRemote)
	if err := approveRevocationDevice(WithClaims(ctx, phone), handoffs, handoffStart, env.user.ID, profileID); err != nil {
		t.Fatalf("approve the handoff: %v", err)
	}
	handoffPoll, err := handoffs.Poll(ctx, handoffStart.DeviceCode, "")
	if err != nil || handoffPoll.TokenPair == nil {
		t.Fatalf("collect the handoff: %+v, %v", handoffPoll, err)
	}
	handoff := handoffPoll.TokenPair.SessionID
	quick, err := handoffs.StartQuickConnect(ctx, QuickConnectStartInput{DeviceName: "setupapprove-quick-" + env.suffix, AppName: "Jellyfin Web"})
	if err != nil {
		t.Fatal(err)
	}
	if err := handoffs.ApproveForProfile(WithClaims(ctx, phone), DeviceLoginLookupInput{UserCode: quick.Code, AccountID: env.user.ID}, env.user.ID, profileID); !errors.Is(err, ErrSetupCodeSessionNotAllowed) {
		t.Errorf("Quick Connect from the phone: %v, want ErrSetupCodeSessionNotAllowed", err)
	}
	if _, err := devices.Preapprove(WithClaims(ctx, phone), DevicePreapprovalInput{DeviceName: "setupapprove-ahead", Binding: strings.Repeat("A", 43)}, env.user.ID); !errors.Is(err, ErrSetupCodeSessionNotAllowed) {
		t.Errorf("approving in advance from the phone: %v, want ErrSetupCodeSessionNotAllowed", err)
	}
	// Another session's TV is not the phone's to undo.
	other := approveAndCollect("other", issuing)
	checkSetupCodeLimitsCarryOver(t, env, []*Claims{tv, nextTV}, other)

	checkSetupUndone(t, env, issuing, issued, []string{phone.SessionID, tv.SessionID, nextTV.SessionID, handoff},
		[]string{issuing.SessionID, other.SessionID}, func() (*DeviceLoginPollResult, error) { return devices.Poll(ctx, pending.DeviceCode, "") })
}

// checkSetupUndone undoes issued from issuing and checks the undo ended
// exactly want, the phone's session (want[0]) first, left keep live, denied
// the uncollected approval pollPending collects, and audited what ended.
func checkSetupUndone(t *testing.T, env *keyEnv, issuing *Claims, issued IssuedAppCode, want, keep []string, pollPending func() (*DeviceLoginPollResult, error)) {
	t.Helper()
	ctx := t.Context()
	undoCtx := env.addedCtx(t, "/api/v2/auth/app-codes/{id}/undo", &env.user.ID)
	_, ended, err := env.signIn.UndoSetupAppCode(undoCtx, issuing, issued.Handle)
	if err != nil {
		t.Fatalf("undo: %v", err)
	}
	if len(ended) != len(want) || ended[0] != want[0] {
		t.Fatalf("ended = %v, want the phone's session first, then %v", ended, want[1:])
	}
	for _, id := range want {
		if !slices.Contains(ended, id) {
			t.Errorf("ended = %v, missing %s", ended, id)
		}
		if live, err := env.svc.LoginSessionActive(ctx, id); err != nil || live {
			t.Errorf("session %s is live after the undo: %v, %v", id, live, err)
		}
	}
	for _, id := range keep {
		if live, err := env.svc.LoginSessionActive(ctx, id); err != nil || !live {
			t.Errorf("the undo ended %s, which the phone didn't let in: %v, %v", id, live, err)
		}
	}
	if poll, err := pollPending(); err != nil || poll.TokenPair != nil || poll.Status != DeviceLoginStatusDenied {
		t.Errorf("the uncollected approval after the undo: %+v, %v; want denied", poll, err)
	}
	row := audittest.One(t, env.pool, auditmutation.ActionAppCodeSetupUndone, auditmutation.TargetUser, strconv.Itoa(env.user.ID))
	if got := audittest.Value(row.Change(t, auditFieldEndedLoginSession).Before); got != `"`+want[0]+`"` {
		t.Errorf("audited ended session = %s, want %s", got, want[0])
	}
	approvedAudit := audittest.Value(row.Change(t, auditFieldEndedApprovedSessions).Before)
	for _, id := range want[1:] {
		if !strings.Contains(approvedAudit, id) {
			t.Errorf("audited approved sessions = %s, missing %s", approvedAudit, id)
		}
	}
}

// checkSetupCodeLimitsCarryOver: a session a setup code's session let in,
// directly or through another, keeps its limits (it may approve a device
// sign-in, which is traced, and nothing that outlives "Not you? Remove it",
// such as linking a provider or creating an API key). A TV another session
// approved keeps a device sign-in's usual rights.
func checkSetupCodeLimitsCarryOver(t *testing.T, env *keyEnv, letIn []*Claims, other *Claims) {
	t.Helper()
	ctx := t.Context()
	for _, claims := range letIn {
		if err := SessionMayIssueCredential(ctx, env.pool, claims); !errors.Is(err, ErrSessionNotAllowed) {
			t.Errorf("session %s, which the phone let in, issuing a credential: %v, want refused", claims.SessionID, err)
		}
		if err := SessionAllows(ctx, env.pool, claims, ActionApproveDeviceSignIn); err != nil {
			t.Errorf("session %s, which the phone let in, approving a device: %v", claims.SessionID, err)
		}
	}
	if err := SessionMayIssueCredential(ctx, env.pool, other); err != nil {
		t.Errorf("a TV another session approved, issuing a credential: %v", err)
	}
}

// setupPhoneWithTV signs a phone in with a setup code and has it approve a
// TV and start a playback handoff, then dates the TV's and the handoff's
// sessions age ago, as if the phone had approved them then.
func setupPhoneWithTV(t *testing.T, env *keyEnv, name string, age time.Duration) (issuing, phone, tv *Claims, handoff string) {
	t.Helper()
	ctx := t.Context()
	issuing = env.loginSession(t, env.user, models.SessionOpenedProvider, &env.identityID)
	pair, err := env.signInWithCode(t, env.issueSetupCode(t, issuing).Code)
	if err != nil {
		t.Fatalf("sign in: %v", err)
	}
	phone = &Claims{UserID: env.user.ID, Role: env.user.Role, SessionID: pair.SessionID, TokenType: TokenTypeAccess}
	devices := NewDeviceLoginService(env.pool, NewUserRepository(env.pool), env.jwt, env.svc.sessions, nil, nil)
	started, err := devices.Start(ctx, DeviceLoginStartInput{DeviceName: "setuptie-" + name + "-" + env.suffix, DevicePlatform: "tvos"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = env.pool.Exec(context.WithoutCancel(ctx), `DELETE FROM device_login_requests WHERE device_name LIKE 'setuptie-%'`)
	})
	if err := devices.Approve(WithClaims(ctx, phone), DeviceLoginLookupInput{UserCode: started.UserCode}, env.user.ID); err != nil {
		t.Fatalf("approve the TV: %v", err)
	}
	poll, err := devices.Poll(ctx, started.DeviceCode, "")
	if err != nil || poll.TokenPair == nil {
		t.Fatalf("collect the TV: %+v, %v", poll, err)
	}
	tv = &Claims{UserID: env.user.ID, Role: env.user.Role, SessionID: poll.TokenPair.SessionID, TokenType: TokenTypeAccess}
	handoffs, handoffStart, profileID := revocationDevice(t, env.recheckEnv, DeviceLoginPurposeRemote)
	if err := approveRevocationDevice(WithClaims(ctx, phone), handoffs, handoffStart, env.user.ID, profileID); err != nil {
		t.Fatalf("approve the handoff: %v", err)
	}
	handoffPoll, err := handoffs.Poll(ctx, handoffStart.DeviceCode, "")
	if err != nil || handoffPoll.TokenPair == nil {
		t.Fatalf("collect the handoff: %+v, %v", handoffPoll, err)
	}
	handoff = handoffPoll.TokenPair.SessionID
	if _, err := env.pool.Exec(ctx, `UPDATE auth_sessions SET created_at = NOW() - make_interval(secs => $3), expires_at = NOW() + interval '30 days'
		WHERE id IN ($1, $2)`, tv.SessionID, handoff, age.Seconds()); err != nil {
		t.Fatal(err)
	}
	return issuing, phone, tv, handoff
}

// requireLive fails unless each session is as live as want says.
func requireLive(t *testing.T, env *keyEnv, want bool, what string, ids ...string) {
	t.Helper()
	for _, id := range ids {
		if live, err := env.svc.LoginSessionActive(t.Context(), id); err != nil || live != want {
			t.Errorf("%s: session %s live = %v, %v; want %v", what, id, live, err, want)
		}
	}
}

// A TV stays tied to the phone that approved it for 24 hours: ending the
// phone's session (from Signed-in sessions here, or by signing it out) within
// that time signs the TV out too. After 24 hours the TV stands on its own:
// ending the phone leaves it signed in, and it is ended by name like any
// device, which leaves the phone alone. A playback handoff the phone started
// ends with it at any age.
func TestSetupCodeTVStaysTiedForADayDB(t *testing.T) {
	env := newSetupCodeEnv(t, "setuptie")
	ctx := t.Context()

	t.Run("phone ended at 23h", func(t *testing.T) {
		issuing, phone, tv, handoff := setupPhoneWithTV(t, env, "23h", 23*time.Hour)
		if err := env.svc.RevokeSessionChecked(ctx, issuing.SessionID, phone.SessionID, env.user.ID, nil); err != nil {
			t.Fatalf("end the phone: %v", err)
		}
		ended, err := env.svc.EndSessionsTiedTo(ctx, env.user.ID, phone.SessionID)
		if err != nil || len(ended) != 2 || !slices.Contains(ended, tv.SessionID) || !slices.Contains(ended, handoff) {
			t.Errorf("tied sessions ended = %v, %v; want the TV and the handoff", ended, err)
		}
		requireLive(t, env, false, "after the phone ended at 23h", phone.SessionID, tv.SessionID, handoff)
	})

	t.Run("phone ended at 25h", func(t *testing.T) {
		_, phone, tv, handoff := setupPhoneWithTV(t, env, "25h", 25*time.Hour)
		if err := env.svc.Logout(ctx, phone.SessionID); err != nil {
			t.Fatalf("sign the phone out: %v", err)
		}
		ended, err := env.svc.EndSessionsTiedTo(ctx, env.user.ID, phone.SessionID)
		if err != nil || len(ended) != 1 || ended[0] != handoff {
			t.Errorf("tied sessions ended = %v, %v; want only the handoff", ended, err)
		}
		requireLive(t, env, true, "the TV after the phone ended at 25h", tv.SessionID)
		requireLive(t, env, false, "the phone and its handoff", phone.SessionID, handoff)
	})

	t.Run("TV removed on its own after 24h", func(t *testing.T) {
		issuing, phone, tv, _ := setupPhoneWithTV(t, env, "own", 25*time.Hour)
		if err := env.svc.RevokeSessionChecked(ctx, issuing.SessionID, tv.SessionID, env.user.ID, nil); err != nil {
			t.Fatalf("end the TV: %v", err)
		}
		if ended, err := env.svc.EndSessionsTiedTo(ctx, env.user.ID, tv.SessionID); err != nil || len(ended) != 0 {
			t.Errorf("tied to the TV = %v, %v; want nothing", ended, err)
		}
		requireLive(t, env, false, "the TV removed by name", tv.SessionID)
		requireLive(t, env, true, "the phone after its TV was removed", phone.SessionID)
	})

	t.Run("another session's TV isn't tied", func(t *testing.T) {
		password := env.loginSession(t, env.user, models.SessionOpenedProvider, &env.identityID)
		if ended, err := env.svc.EndSessionsTiedTo(ctx, env.user.ID, password.SessionID); err != nil || len(ended) != 0 {
			t.Errorf("tied to a provider session = %v, %v; want nothing", ended, err)
		}
	})
}
