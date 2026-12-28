package auth

import (
	"errors"
	"testing"

	"github.com/Silo-Server/silo-server/internal/appkeys"
	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/models"
)

// redeemCode redeems code with a new device key signed by person. A
// successful redeem's person_key_id is the account's person key, and it is
// person's key exactly when the answer is enrolled or replaced: a client tells whether
// the account holds the key it sent by the ID alone.
func (e *keyEnv) redeemCode(t *testing.T, person testKey, code string) (*KeySignInResult, testKey, error) {
	t.Helper()
	device := newTestKey(t)
	result, err := e.signIn.RedeemAppCode(t.Context(), KeyRedeemRequest{
		KeyRequest: e.request(t, message{purpose: appkeys.PurposeRedeem, signer: person, device: &device, fields: map[string]any{"code": code}}),
		PersonKey:  person.pub,
	})
	if err != nil {
		return result, device, err
	}
	live, liveErr := e.signIn.keys.LivePersonKey(t.Context(), result.User.ID)
	if liveErr != nil || !result.PersonKeyReported || result.PersonKeyID != live.KeyID {
		t.Fatalf("person_key_id = %q, want the account's person key %+v (%v)", result.PersonKeyID, live, liveErr)
	}
	switch sent := result.PersonKeyID == person.pub.KeyID(); result.PersonKeyStatus {
	case PersonKeyEnrolled:
		if !sent {
			t.Fatalf("enrolled, but person_key_id %q is not the sent key %q", result.PersonKeyID, person.pub.KeyID())
		}
	case PersonKeyKept:
		if sent {
			t.Fatalf("kept, but person_key_id is the sent key %q", result.PersonKeyID)
		}
	case PersonKeyReplaced:
		if !sent {
			t.Fatalf("replaced, but person_key_id %q is not the sent key %q", result.PersonKeyID, person.pub.KeyID())
		}
	default:
		t.Fatalf("person key status = %q", result.PersonKeyStatus)
	}
	return result, device, nil
}

// deviceKeyRow reads a device key by its public key.
func (e *keyEnv) deviceKeyRow(t *testing.T, key testKey) *models.AppDeviceKey {
	t.Helper()
	row, err := e.signIn.keys.DeviceKeyByKeyID(t.Context(), key.pub.KeyID())
	if err != nil {
		t.Fatal(err)
	}
	return row
}

// personKeyRevoked reports whether the person key with id is revoked.
func (e *keyEnv) personKeyRevoked(t *testing.T, id string) bool {
	t.Helper()
	var revoked bool
	if err := e.pool.QueryRow(t.Context(), `SELECT revoked_at IS NOT NULL FROM auth_person_keys WHERE id = $1`, id).Scan(&revoked); err != nil {
		t.Fatal(err)
	}
	return revoked
}

// grantSession opens a login session the way a grant-enrolled app's key
// does: bound to a device key of kind app, enrolled by a grant.
func (e *keyEnv) grantSession(t *testing.T, user *models.User) *Claims {
	t.Helper()
	app := newTestKey(t)
	key, err := e.signIn.keys.InsertDeviceKey(t.Context(), NewDeviceKey{UserID: user.ID, PublicKey: app.pub,
		Kind: models.DeviceKeyKindApp, Name: "Other app", EnrolledVia: models.AppKeyEnrolledGrant})
	if err != nil {
		t.Fatal(err)
	}
	claims := e.loginSession(t, user, models.SessionOpenedAppKey, nil)
	if _, err := e.pool.Exec(t.Context(), `UPDATE auth_sessions SET device_key_id = $1 WHERE id = $2`, key.ID, claims.SessionID); err != nil {
		t.Fatal(err)
	}
	return claims
}

// issueAppCode issues a session app code from claims, acting as no profile.
func (e *keyEnv) issueAppCode(t *testing.T, claims *Claims) string {
	t.Helper()
	issued, err := e.signIn.IssueSessionAppCode(t.Context(), claims, ActingProfile{})
	if err != nil {
		t.Fatalf("issue: %v", err)
	}
	return issued.Code
}

// A session code enrolls the app's keys on the account that issued it. An
// account with no live person key takes the given one. One with a different
// key keeps it: the device enrolls under the account's key, and the
// account's other devices, enrolled or waiting for approval, are untouched.
// The keys take the issuing session's provider binding, which is how a
// person gets the app on a server with local passwords off. A code works
// once, not after it expires, and not once its session has ended.
func TestRedeemSessionAppCodeDB(t *testing.T) {
	env := newKeyEnv(t, "appcode")
	for _, tc := range []struct {
		name string
		run  func(*testing.T, *keyEnv)
	}{
		{"an account with no person key", redeemCodeOnAccountWithoutPersonKey},
		{"a different person key is kept", redeemCodeKeepsDifferentPersonKey},
		{"keys take a provider session's identity, with local passwords off", redeemCodeTakesProviderBinding},
		{"expired", redeemExpiredCode},
		{"its session ended", redeemCodeOfEndedSession},
	} {
		t.Run(tc.name, func(t *testing.T) { tc.run(t, env) })
	}
}

func redeemCodeOnAccountWithoutPersonKey(t *testing.T, env *keyEnv) {
	user := env.localAccount(t, "appcode-new", models.RoleUser)
	code := env.issueAppCode(t, env.loginSession(t, user, models.SessionOpenedPassword, nil))
	person := newTestKey(t)
	result, device, err := env.redeemCode(t, person, code)
	if err != nil {
		t.Fatal(err)
	}
	if result.PersonKeyStatus != PersonKeyEnrolled || result.Pair == nil || result.User.ID != user.ID {
		t.Fatalf("result = %+v", result)
	}
	if key := env.deviceKeyRow(t, device); key.Status != models.DeviceKeyStatusActive || key.EnrolledVia != models.AppKeyEnrolledAppCode || key.ProviderBound {
		t.Fatalf("device key = %+v", key)
	}
	if _, _, err := env.redeemCode(t, newTestKey(t), code); !errors.Is(err, ErrAppCodeInvalid) {
		t.Fatalf("second redeem: %v", err)
	}
}

// Regression: the redeem used to make the body's key the account's
// person key, revoking the one the account's other devices hold and
// denying the devices waiting for approval on it.
func redeemCodeKeepsDifferentPersonKey(t *testing.T, env *keyEnv) {
	ctx := t.Context()
	user := env.localAccount(t, "appcode-keep", models.RoleAdmin)
	accountPerson, oldDevice, _ := env.enroll(t, user)
	waiting, _ := env.introduceWaiting(t, accountPerson)
	code := env.issueAppCode(t, env.loginSession(t, user, models.SessionOpenedPassword, nil))
	person := newTestKey(t)
	result, device, err := env.redeemCode(t, person, code)
	if err != nil {
		t.Fatal(err)
	}
	if result.PersonKeyStatus != PersonKeyKept || result.PersonKeyID != accountPerson.pub.KeyID() || result.Pair == nil {
		t.Fatalf("result = %+v, want kept with the account's key %s", result, accountPerson.pub.KeyID())
	}
	live, err := env.signIn.keys.LivePersonKey(ctx, user.ID)
	if err != nil || live.KeyID != accountPerson.pub.KeyID() {
		t.Fatalf("live person key = %+v, %v", live, err)
	}
	var stored bool
	if err := env.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM auth_person_keys WHERE key_id = $1)`, person.pub.KeyID()).Scan(&stored); err != nil || stored {
		t.Fatalf("the body's person key was stored: %v, %v", stored, err)
	}
	// An administrator's keys from a code start active.
	if key := env.deviceKeyRow(t, device); key.Status != models.DeviceKeyStatusActive || key.PersonKeyID == nil || *key.PersonKeyID != live.ID {
		t.Fatalf("new device key = %+v, want active under the account's person key %s", key, live.ID)
	}
	if key := env.deviceKeyRow(t, oldDevice); key.RevokedAt != nil || key.Status != models.DeviceKeyStatusActive {
		t.Fatalf("an enrolled device lost its key: %+v", key)
	}
	// The device waiting for approval on the administrator's account
	// is still waiting, and can still be approved.
	approver := env.loginSession(t, user, models.SessionOpenedPassword, nil)
	if got := env.pendingIDs(t, approver); len(got) != 1 || got[0] != waiting {
		t.Fatalf("waiting devices = %v, want [%s]", got, waiting)
	}
	if err := env.signIn.ApprovePendingKey(ctx, approver, waiting, ActingProfile{}); err != nil {
		t.Fatalf("approve the waiting device: %v", err)
	}
}

func redeemCodeTakesProviderBinding(t *testing.T, env *keyEnv) {
	t.Cleanup(saveSettings(t, env.pool, config.AuthLocalPasswordLoginSettingKey))
	local := env.localAccount(t, "appcode-existing", models.RoleUser)
	password := env.loginSession(t, local, models.SessionOpenedPassword, nil)
	env.setSetting(t, config.AuthLocalPasswordLoginSettingKey, "false")
	if _, err := env.signIn.IssueSessionAppCode(t.Context(), password, ActingProfile{}); !errors.Is(err, ErrLocalLoginDisabled) {
		t.Errorf("issuing a code from an existing password session: %v", err)
	}
	code := env.issueAppCode(t, env.loginSession(t, env.user, models.SessionOpenedProvider, &env.identityID))
	_, device, err := env.redeemCode(t, newTestKey(t), code)
	if err != nil {
		t.Fatal(err)
	}
	key := env.deviceKeyRow(t, device)
	if !key.ProviderBound || key.IdentityID == nil || *key.IdentityID != env.identityID {
		t.Fatalf("device key binding = %+v", key)
	}
}

func redeemExpiredCode(t *testing.T, env *keyEnv) {
	ctx := t.Context()
	user := env.localAccount(t, "appcode-expired", models.RoleUser)
	code := env.issueAppCode(t, env.loginSession(t, user, models.SessionOpenedPassword, nil))
	hash, _ := appCodeHash(code)
	if _, err := env.pool.Exec(ctx, `UPDATE auth_app_codes SET expires_at = NOW() - INTERVAL '1 second' WHERE code_hash = $1`, hash); err != nil {
		t.Fatal(err)
	}
	if _, _, err := env.redeemCode(t, newTestKey(t), code); !errors.Is(err, ErrAppCodeInvalid) {
		t.Fatalf("redeem: %v", err)
	}
}

func redeemCodeOfEndedSession(t *testing.T, env *keyEnv) {
	ctx := t.Context()
	user := env.localAccount(t, "appcode-ended", models.RoleUser)
	claims := env.loginSession(t, user, models.SessionOpenedPassword, nil)
	code := env.issueAppCode(t, claims)
	if _, err := env.pool.Exec(ctx, `UPDATE auth_sessions SET revoked_at = NOW() WHERE id = $1`, claims.SessionID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := env.redeemCode(t, newTestKey(t), code); !errors.Is(err, ErrAppCodeInvalid) {
		t.Fatalf("redeem: %v", err)
	}
	if live, err := env.signIn.keys.LivePersonKey(ctx, user.ID); err == nil {
		t.Fatalf("a refused redeem left a person key: %+v", live)
	}
}

// Only a session the person opened themselves issues an app code: a device
// sign-in, a demo session, another app's grant session, a session with no
// record of how it opened, an administrator acting as the account, an API
// key and a remote-playback session are refused.
func TestIssueSessionAppCodeRefusalsDB(t *testing.T) {
	env := newKeyEnv(t, "appcoderefuse")
	user := env.localAccount(t, "appcoderefuse-user", models.RoleUser)
	_, device, _ := env.enroll(t, user)
	keySession := env.loginSession(t, user, models.SessionOpenedAppKey, nil)
	if _, err := env.pool.Exec(t.Context(), `UPDATE auth_sessions SET device_key_id = $1 WHERE id = $2`, env.deviceKeyRow(t, device).ID, keySession.SessionID); err != nil {
		t.Fatal(err)
	}
	impersonated := *env.loginSession(t, user, models.SessionOpenedImpersonation, nil)
	impersonated.ImpersonatorUserID = new(user.ID + 1)
	apiKey := *env.loginSession(t, user, models.SessionOpenedPassword, nil)
	apiKey.TokenType = TokenTypeAPIKey
	remotePlayback := *env.loginSession(t, user, models.SessionOpenedPassword, nil)
	remotePlayback.SessionPurpose = models.SessionPurposeRemotePlayback
	for _, tc := range []struct {
		name   string
		claims *Claims
		want   error
	}{
		{"password", env.loginSession(t, user, models.SessionOpenedPassword, nil), nil},
		{"provider", env.loginSession(t, env.user, models.SessionOpenedProvider, &env.identityID), nil},
		{"the person's own app key", keySession, nil},
		{"device sign-in", env.loginSession(t, user, models.SessionOpenedDeviceLogin, nil), ErrSessionNotAllowed},
		{"demo sign-in", env.loginSession(t, user, models.SessionOpenedDemo, nil), ErrSessionNotAllowed},
		{"another app's grant", env.grantSession(t, user), ErrSessionNotAllowed},
		{"no record of how it opened", env.loginSession(t, user, "", nil), ErrSessionNotAllowed},
		{"administrator acting as the account", &impersonated, ErrSessionNotAllowed},
		{"API key", &apiKey, ErrSessionNotAllowed},
		{"remote-playback session", &remotePlayback, ErrSessionNotAllowed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := env.signIn.IssueSessionAppCode(t.Context(), tc.claims, ActingProfile{})
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}
}
