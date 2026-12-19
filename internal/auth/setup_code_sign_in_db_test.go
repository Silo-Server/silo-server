package auth

import (
	"errors"
	"net/http"
	"strconv"
	"testing"
	"time"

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
	if preview, err := env.signIn.PreviewAppCode(ctx, issued.Code, true); err != nil || preview.AccountName != user.Username {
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
	if _, err := env.signIn.PreviewAppCode(ctx, issued.Code, true); !errors.Is(err, ErrAppCodeInvalid) {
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
	replaced, err := env.signIn.UndoSetupAppCode(undoCtx, issuing, issued.Handle)
	if err != nil || replaced {
		t.Fatalf("undo = %v, %v", replaced, err)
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
	if _, err := env.signIn.UndoSetupAppCode(env.addedCtx(t, "/api/v2/auth/app-codes/{id}/undo", &user.ID), issuing, issued.Handle); err != nil {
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
		if _, err := env.signIn.PreviewAppCode(ctx, issued.Code, true); !errors.Is(err, ErrAppCodeInvalid) {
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
// manage keys, approve a device sign-in or be handed a credential, and it
// sees only itself among the account's sessions.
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
	for _, action := range []SessionAction{ActionManageKeys, ActionReadKeys, ActionApproveDeviceSignIn, ActionIssueCredential} {
		if err := SessionAllows(ctx, env.pool, claims, action); !errors.Is(err, ErrSessionNotAllowed) {
			t.Errorf("action %d: %v", action, err)
		}
	}
	if err := SessionMayIssueCredential(ctx, env.pool, claims); !errors.Is(err, ErrSessionNotAllowed) {
		t.Errorf("credential: %v", err)
	}
	if _, err := env.signIn.IssueSessionAppCode(ctx, claims, ActingProfile{}, AppCodePurposeSetup); !errors.Is(err, ErrSessionNotAllowed) {
		t.Errorf("issue from the code's session: %v", err)
	}
	if limited, err := env.svc.SessionLimitedToItself(ctx, pair.SessionID); err != nil || !limited {
		t.Errorf("limited = %v, %v", limited, err)
	}
	access, err := ReadSessionKeyAccess(ctx, env.pool, claims)
	if err != nil || access.List || access.Manage || !access.SignInAgain {
		t.Errorf("key access = %+v, %v", access, err)
	}
}
