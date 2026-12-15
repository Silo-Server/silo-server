package auth

import (
	"errors"
	"testing"

	"github.com/Silo-Server/silo-server/internal/appkeys"
	"github.com/Silo-Server/silo-server/internal/models"
)

// Simulate an upgrade with a live key, an unused code and a recovery link.
// The new server must still accept the existing identity and any revocation.
func TestExistingAppKeysDB(t *testing.T) {
	ctx := t.Context()
	env := newKeyEnv(t, "existingkeys")
	user := env.localAccount(t, "returning", models.RoleUser)
	person, device, initial := env.enroll(t, user)
	// Reproduce a member who originally joined through the app alone.
	env.exec(t, "UPDATE users SET password_hash = NULL, local_password_login_enabled = false WHERE id = $1", user.ID)
	other := env.localAccount(t, "manual", models.RoleUser)
	session := env.loginSession(t, other, models.SessionOpenedPassword, nil)
	code := env.issueAppCode(t, session)
	link := env.issueLink(t, other)

	env.signIn = NewAppKeySignIn(env.pool, env.svc, ExistingAppKeysOnly)
	if _, _, err := env.redeemCode(t, newTestKey(t), code); !errors.Is(err, ErrAppKeySignInDisabled) {
		t.Errorf("old code redemption = %v", err)
	}
	if err := env.signIn.ReplacePersonKey(ctx, session, newTestKey(t).pub, ActingProfile{}); !errors.Is(err, ErrAppKeySignInDisabled) {
		t.Errorf("first key through replacement = %v", err)
	}
	recovered, err := env.signIn.RedeemSignInLink(ctx, link.Token, true)
	if err != nil || recovered.AppCode != nil || recovered.SetPasswordToken == "" || recovered.NoCode != NoCodeAppKeysOff {
		t.Errorf("expected password recovery only, error = %v", err)
	}
	const password = "a new recovery password"
	if _, err := env.signIn.SetPasswordWithSignInLink(ctx, recovered.SetPasswordToken, password); err != nil {
		t.Fatal(err)
	}
	if _, _, err := env.svc.Login(ctx, other.Username, password, "returning device", ""); err != nil {
		t.Fatalf("sign-in after recovery: %v", err)
	}
	if !env.sessionLive(t, initial.Pair.SessionID, user.ID) {
		t.Fatal("existing session ended")
	}
	signed, err := env.signIn.SignIn(ctx, env.request(t, message{purpose: appkeys.PurposeSignIn, signer: device}))
	if err != nil || signed.Pair == nil {
		t.Fatalf("existing device sign-in: %v", err)
	}
	replacement := newTestKey(t)
	restored, err := env.signIn.Introduce(ctx, env.request(t, message{purpose: appkeys.PurposeIntroduce, signer: person, device: &replacement}))
	if err != nil || restored.Pair == nil {
		t.Fatalf("restore using the existing person key: %v", err)
	}
	owner := &Claims{UserID: user.ID, Role: user.Role, SessionID: restored.Pair.SessionID, TokenType: TokenTypeAccess}
	if err := env.signIn.RevokeOwnDeviceKey(ctx, owner, env.deviceKeyRow(t, device).ID); err != nil {
		t.Fatal(err)
	}
	if env.sessionLive(t, signed.Pair.SessionID, user.ID) || !env.sessionLive(t, restored.Pair.SessionID, user.ID) {
		t.Error("revocation did not isolate the selected device")
	}
}

// A device already enrolled when an administrator removed the person key
// can replace it. An ordinary session cannot start enrollment this way.
func TestPersonKeyRecoveryAfterEnrollmentStopsDB(t *testing.T) {
	env := newKeyEnv(t, "recoverkey")
	ctx := t.Context()
	user := env.localAccount(t, "existing", models.RoleUser)
	previous, device, _ := env.enroll(t, user)
	if err := env.signIn.keys.RevokePersonKey(ctx, user.ID); err != nil {
		t.Fatal(err)
	}
	env.signIn = NewAppKeySignIn(env.pool, env.svc, ExistingAppKeysOnly)
	login := env.signInWith(t, device)
	owner := &Claims{UserID: user.ID, Role: user.Role, SessionID: login.Pair.SessionID, TokenType: TokenTypeAccess}
	password := env.loginSession(t, user, models.SessionOpenedPassword, nil)
	fresh := newTestKey(t)
	replace := func(claims *Claims, key testKey) error {
		return env.signIn.ReplacePersonKey(ctx, claims, key.pub, ActingProfile{})
	}
	if err := replace(password, fresh); !errors.Is(err, ErrAppKeySignInDisabled) {
		t.Fatalf("password started setup: %v", err)
	}
	if err := replace(owner, previous); !errors.Is(err, ErrAppKeyAlreadyEnrolled) {
		t.Errorf("revoked key: %v", err)
	}
	if err := replace(owner, fresh); err != nil {
		t.Fatalf("existing device recovery: %v", err)
	}
	reportsPersonKey(t, "after recovery", env.signInWith(t, device), fresh.pub.KeyID())
}
