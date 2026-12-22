package auth

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Silo-Server/silo-server/internal/appkeys"
	"github.com/Silo-Server/silo-server/internal/auditmutation"
	"github.com/Silo-Server/silo-server/internal/auditmutation/audittest"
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
	issued, err := e.signIn.IssueSessionAppCode(t.Context(), claims, ActingProfile{}, "")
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
		{"redeem, then replace from the redeem's session", redeemCodeThenReplacePersonKey},
		{"a dead person key", redeemCodeReplacesDeadPersonKey},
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

// A person who has lost every other device starts fresh: the redeem
// keeps the account's key, then the session it opened replaces the key
// as the household's main profile. The route refuses a child profile
// (main_profile_required) and an unproved PIN
// (profile_verification_required) before the service runs
// (TestKeyCreatingRoutesNeedVerifiedMainProfile); here the service, given
// the redeem's session, refuses a profile that is not the main one or
// whose PIN changed, and replaces the key for the main profile.
func redeemCodeThenReplacePersonKey(t *testing.T, env *keyEnv) {
	ctx := t.Context()
	user := env.localAccount(t, "appcode-fresh", models.RoleUser)
	env.enroll(t, user)
	main := ActingProfile{ID: uuid.NewString()}
	child := ActingProfile{ID: uuid.NewString()}
	if err := env.pool.QueryRow(ctx, `INSERT INTO user_profiles (id, user_id, name, is_primary, pin_hash)
		VALUES ($1, $2, 'Main', true, 'hash-of-1234') RETURNING pin_revision`, main.ID, user.ID).Scan(&main.PINRevision); err != nil {
		t.Fatal(err)
	}
	if err := env.pool.QueryRow(ctx, `INSERT INTO user_profiles (id, user_id, name, is_primary)
		VALUES ($1, $2, 'Child', false) RETURNING pin_revision`, child.ID, user.ID).Scan(&child.PINRevision); err != nil {
		t.Fatal(err)
	}
	code := env.issueAppCode(t, env.loginSession(t, user, models.SessionOpenedPassword, nil))
	person := newTestKey(t)
	result, _, err := env.redeemCode(t, person, code)
	if err != nil || result.PersonKeyStatus != PersonKeyKept {
		t.Fatalf("redeem = %+v, %v", result, err)
	}
	claims := &Claims{UserID: user.ID, Role: user.Role, SessionID: result.Pair.SessionID, TokenType: TokenTypeAccess}
	stale := main
	stale.PINRevision--
	for name, acting := range map[string]ActingProfile{"a child profile": child, "the main profile at an old PIN": stale} {
		if err := env.signIn.ReplacePersonKey(ctx, claims, person.pub, acting); !errors.Is(err, ErrActingProfileChanged) {
			t.Fatalf("replace as %s = %v, want ErrActingProfileChanged", name, err)
		}
	}
	if err := env.signIn.ReplacePersonKey(ctx, claims, person.pub, main); err != nil {
		t.Fatalf("replace as the main profile: %v", err)
	}
	live, err := env.signIn.keys.LivePersonKey(ctx, user.ID)
	if err != nil || live.KeyID != person.pub.KeyID() {
		t.Fatalf("live person key = %+v, %v; want the device's %s", live, err, person.pub.KeyID())
	}
}

// A provider-bound person key whose identity is gone is dead: the
// redeem revokes it and enrolls the body's key in its place.
func redeemCodeReplacesDeadPersonKey(t *testing.T, env *keyEnv) {
	ctx := t.Context()
	user := env.localAccount(t, "appcode-dead", models.RoleUser)
	gone := int64(-1)
	dead, err := env.signIn.keys.InsertPersonKey(ctx, NewPersonKey{UserID: user.ID, PublicKey: newTestKey(t).pub,
		IdentityID: &gone, ProviderBound: true, EnrolledVia: models.AppKeyEnrolledSession})
	if err != nil {
		t.Fatal(err)
	}
	code := env.issueAppCode(t, env.loginSession(t, user, models.SessionOpenedPassword, nil))
	person := newTestKey(t)
	result, _, err := env.redeemCode(t, person, code)
	if err != nil || result.PersonKeyStatus != PersonKeyEnrolled {
		t.Fatalf("redeem = %+v, %v", result, err)
	}
	if !env.personKeyRevoked(t, dead.ID) {
		t.Fatal("the dead person key is still live")
	}
}

func redeemCodeTakesProviderBinding(t *testing.T, env *keyEnv) {
	t.Cleanup(saveSettings(t, env.pool, config.AuthLocalPasswordLoginSettingKey))
	local := env.localAccount(t, "appcode-existing", models.RoleUser)
	password := env.loginSession(t, local, models.SessionOpenedPassword, nil)
	env.setSetting(t, config.AuthLocalPasswordLoginSettingKey, "false")
	if _, err := env.signIn.IssueSessionAppCode(t.Context(), password, ActingProfile{}, ""); !errors.Is(err, ErrLocalLoginDisabled) {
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
			_, err := env.signIn.IssueSessionAppCode(t.Context(), tc.claims, ActingProfile{}, "")
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}
}

// What a browser page is told it may do, by session kind and by the other
// ways the account can sign in: "sign in again" only where a fresh sign-in
// would get a session that may manage keys.
func TestSessionKeyAccessDB(t *testing.T) {
	t.Run("renewal eligibility", testSessionKeyAccessRenewal)
	env := newKeyEnv(t, "keyaccess")
	ctx := t.Context()
	withPassword := env.localAccount(t, "keyaccess-password", models.RoleUser)
	passwordless := env.localAccount(t, "keyaccess-none", models.RoleUser)
	if _, err := env.pool.Exec(ctx, `UPDATE users SET password_hash = NULL, local_password_login_enabled = false WHERE id = $1`, passwordless.ID); err != nil {
		t.Fatal(err)
	}
	impersonated := *env.loginSession(t, withPassword, models.SessionOpenedImpersonation, nil)
	impersonated.ImpersonatorUserID = new(withPassword.ID + 1)
	full := SessionKeyAccess{List: true, Manage: true}
	for _, tc := range []struct {
		name   string
		claims *Claims
		want   SessionKeyAccess
	}{
		{"password session", env.loginSession(t, withPassword, models.SessionOpenedPassword, nil), full},
		{"device sign-in, account with a password", env.loginSession(t, withPassword, models.SessionOpenedDeviceLogin, nil), SessionKeyAccess{SignInAgain: true}},
		{"no record, account with a password", env.loginSession(t, withPassword, "", nil), SessionKeyAccess{SignInAgain: true}},
		{"device sign-in, account with keys only", env.loginSession(t, passwordless, models.SessionOpenedDeviceLogin, nil), SessionKeyAccess{}},
		{"another app's grant", env.grantSession(t, withPassword), SessionKeyAccess{}},
		{"demo sign-in, account with a password", env.loginSession(t, withPassword, models.SessionOpenedDemo, nil), SessionKeyAccess{}},
		{"administrator acting as the account", &impersonated, SessionKeyAccess{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ReadSessionKeyAccess(ctx, env.pool, tc.claims)
			if err != nil || got != tc.want {
				t.Fatalf("access = %+v, %v; want %+v", got, err, tc.want)
			}
		})
	}
	t.Run("device sign-in, password while local passwords are off", func(t *testing.T) {
		t.Cleanup(saveSettings(t, env.pool, config.AuthLocalPasswordLoginSettingKey))
		claims := env.loginSession(t, withPassword, models.SessionOpenedDeviceLogin, nil)
		env.setSetting(t, config.AuthLocalPasswordLoginSettingKey, "false")
		if got, err := ReadSessionKeyAccess(ctx, env.pool, claims); err != nil || got.SignInAgain {
			t.Fatalf("access = %+v, %v", got, err)
		}
	})
}

// A sign-in prompt ends the current session. A retained identity or a
// password the server refuses must not send someone to a dead end.
func testSessionKeyAccessRenewal(t *testing.T) {
	env := newKeyEnv(t, "renewal")
	ctx := t.Context()
	t.Cleanup(saveSettings(t, env.pool, config.AuthLocalPasswordLoginSettingKey, config.ServerPublicURLSettingKey))
	env.setSetting(t, config.AuthLocalPasswordLoginSettingKey, "true")
	env.setSetting(t, config.ServerPublicURLSettingKey, "")
	check := func(name string, user *models.User, want bool) {
		t.Helper()
		for _, via := range []string{"", models.SessionOpenedDeviceLogin} {
			claims := env.loginSession(t, user, via, nil)
			got, err := ReadSessionKeyAccess(ctx, env.pool, claims)
			if err != nil || got != (SessionKeyAccess{SignInAgain: want}) {
				t.Errorf("%s, opened via %q: access = %+v, %v; want sign_in_again=%t", name, via, got, err, want)
			}
		}
	}

	check("disabled binding", env.user, false)
	directory := env.riskProvider(t, "directory", `["password"]`)
	env.refusedIdentity(t, env.user.ID, directory, "refused", CheckStatusNotPermitted, "")
	check("refused directory identity", env.user, false)
	oidc := env.riskProvider(t, "oidc", `["oauth2"]`)
	env.riskIdentity(t, env.user.ID, oidc, "alternate")
	check("OAuth without a public URL", env.user, false)
	env.setSetting(t, config.ServerPublicURLSettingKey, "https://media.example.test")
	check("working alternate provider", env.user, true)

	network := env.riskProvider(t, "network", `["network"]`)
	local := env.localAccount(t, "local", models.RoleUser)
	env.refusedIdentity(t, local.ID, network, "blocked", CheckStatusNotPermitted, "")
	check("network refusal", local, false)
	admin := env.localAccount(t, "emergency", models.RoleAdmin)
	if _, err := env.pool.Exec(ctx, `UPDATE users SET break_glass = true WHERE id = $1`, admin.ID); err != nil {
		t.Fatal(err)
	}
	env.refusedIdentity(t, admin.ID, network, "emergency", CheckStatusNotPermitted, "")
	env.setSetting(t, config.AuthLocalPasswordLoginSettingKey, "false")
	check("emergency administrator", admin, true)
}

// A redeem with a key this server holds already names that key, so the app
// knows to make it again rather than send the person back to the page. The
// refusal rolls the code back (only the challenge is spent), so the same code
// works on a fresh challenge with the key made again.
func TestRedeemAppCodeKeyEnrolledDB(t *testing.T) {
	env := newKeyEnv(t, "appcodekey")
	ctx := t.Context()
	otherPerson, otherDevice, _ := env.enroll(t, env.localAccount(t, "appcodekey-other", models.RoleUser))
	redeem := func(t *testing.T, code string, person, device testKey) error {
		t.Helper()
		_, err := env.signIn.RedeemAppCode(ctx, KeyRedeemRequest{
			KeyRequest: env.request(t, message{purpose: appkeys.PurposeRedeem, signer: person, device: &device, fields: map[string]any{"code": code}}),
			PersonKey:  person.pub,
		})
		return err
	}
	for _, tc := range []struct {
		name           string
		person, device func(*testing.T) testKey
		member         string
	}{
		{name: "device key", person: newTestKey, device: func(*testing.T) testKey { return otherDevice }, member: KeyMemberDevice},
		{name: "person key", person: func(*testing.T) testKey { return otherPerson }, device: newTestKey, member: KeyMemberPerson},
	} {
		t.Run(tc.name, func(t *testing.T) {
			user := env.localAccount(t, "appcodekey-"+tc.member, models.RoleUser)
			issued, err := env.signIn.IssueSessionAppCode(ctx, env.loginSession(t, user, models.SessionOpenedPassword, nil), ActingProfile{}, "")
			if err != nil {
				t.Fatal(err)
			}
			err = redeem(t, issued.Code, tc.person(t), tc.device(t))
			var enrolled *KeyEnrolledError
			if !errors.As(err, &enrolled) || enrolled.Member != tc.member {
				t.Fatalf("redeem = %v, want %s named as enrolled", err, tc.member)
			}
			if _, _, err := env.redeemCode(t, newTestKey(t), issued.Code); err != nil {
				t.Fatalf("the same code with the keys made again: %v", err)
			}
		})
	}
}

// The hourly cleanup of expired app codes never waits for a row a request
// holds: issuing a code holds its invitation's own expired code while it
// deletes other expired codes for the name, so a cleanup that waited could
// deadlock with it. It skips the held row and deletes the rest.
func TestAppCodeCleanupSkipsHeldRowsDB(t *testing.T) {
	env := newKeyEnv(t, "appcodeclean")
	ctx := t.Context()
	user := env.localAccount(t, "appcodeclean-user", models.RoleUser)
	expired := func() []byte {
		_, hash, err := newAppCode()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := env.pool.Exec(ctx, `INSERT INTO auth_app_codes (code_hash, kind, user_id, expires_at)
			VALUES ($1, $2, $3, NOW() - INTERVAL '1 minute')`, hash, appCodeKindSession, user.ID); err != nil {
			t.Fatal(err)
		}
		return hash
	}
	held, other := expired(), expired()
	tx, err := env.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.WithoutCancel(ctx)) //nolint:errcheck // nothing to keep
	if _, err := tx.Exec(ctx, `SELECT 1 FROM auth_app_codes WHERE code_hash = $1 FOR UPDATE`, held); err != nil {
		t.Fatal(err)
	}
	// A wait would block until the deadline; the cleanup must return first.
	cleanupCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if _, err := NewKeyChallenges(env.pool).DeleteExpiredChallenges(cleanupCtx); err != nil {
		t.Fatalf("cleanup: %v", err)
	}
	var heldLeft, otherLeft bool
	if err := env.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM auth_app_codes WHERE code_hash = $1),
		EXISTS (SELECT 1 FROM auth_app_codes WHERE code_hash = $2)`, held, other).Scan(&heldLeft, &otherLeft); err != nil {
		t.Fatal(err)
	}
	if !heldLeft || otherLeft {
		t.Fatalf("held row left %v (want true), other expired row left %v (want false)", heldLeft, otherLeft)
	}
}

// A setup code tells only its issuing session when it was used, previews
// its account without being spent, and only ever opens the limited session,
// even on a server that enrolls app keys: the app-key redeem refuses it and
// leaves it good. An Open in Silo code still enrolls keys, and its status
// names the device. Neither opens an administrator's account by a link.
func TestSetupAppCodeDB(t *testing.T) {
	env := newKeyEnv(t, "setupcode")
	ctx := t.Context()

	user := env.localAccount(t, "setup-alex", models.RoleUser)
	issuing := env.loginSession(t, user, models.SessionOpenedPassword, nil)
	issued, err := env.signIn.IssueSessionAppCode(ctx, issuing, ActingProfile{}, AppCodePurposeSetup)
	if err != nil {
		t.Fatal(err)
	}
	if !issued.LinkAllowed || issued.Handle == "" {
		t.Fatalf("issued = %+v, want a link-allowed code with a handle", issued)
	}
	status, err := env.signIn.ReadSessionAppCode(ctx, issuing, issued.Handle)
	if err != nil || status.State != AppCodeStatePending {
		t.Fatalf("before redeem: %+v, %v", status, err)
	}
	other := env.loginSession(t, user, models.SessionOpenedPassword, nil)
	if _, err := env.signIn.ReadSessionAppCode(ctx, other, issued.Handle); !errors.Is(err, ErrAppCodeInvalid) {
		t.Fatalf("another session read the status: %v", err)
	}
	// The app-key redeem never takes a setup code, and leaves it good.
	if _, err := env.signIn.PreviewAppCode(ctx, issued.Code, AppCodePreviewFor{}); !errors.Is(err, ErrAppCodeInvalid) {
		t.Fatalf("app-key preview of a setup code: %v", err)
	}
	if _, _, err := env.redeemCode(t, newTestKey(t), issued.Code); !errors.Is(err, ErrAppCodeInvalid) {
		t.Fatalf("app-key redeem of a setup code: %v", err)
	}
	preview, err := env.signIn.PreviewAppCode(ctx, issued.Code, AppCodePreviewFor{Session: true})
	if err != nil || preview.AccountName != user.Username {
		t.Fatalf("session preview after the refused redeem = %+v, %v", preview, err)
	}
	pair, err := env.signInWithCode(t, issued.Code)
	if err != nil {
		t.Fatalf("session sign-in after the refused redeem: %v", err)
	}
	status, err = env.signIn.ReadSessionAppCode(ctx, issuing, issued.Handle)
	if err != nil || status.State != AppCodeStateUsed || status.Session == nil || status.Session.ID != pair.SessionID {
		t.Fatalf("after the session sign-in: %+v, %v", status, err)
	}

	checkOpenInSiloStatus(t, env, issuing)

	// Expired, unredeemed.
	stale, err := env.signIn.IssueSessionAppCode(ctx, issuing, ActingProfile{}, AppCodePurposeSetup)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.pool.Exec(ctx, `UPDATE auth_app_codes SET expires_at = now() - interval '1 second' WHERE handle = $1`, stale.Handle); err != nil {
		t.Fatal(err)
	}
	if status, err := env.signIn.ReadSessionAppCode(ctx, issuing, stale.Handle); err != nil || status.State != AppCodeStateExpired {
		t.Fatalf("expired: %+v, %v", status, err)
	}

	// An administrator gets no link, but the code itself still works from
	// the scan code; a setup code issued before the account became an
	// administrator's no longer redeems or previews.
	admin := env.localAccount(t, "setup-admin", models.RoleAdmin)
	adminCode, err := env.signIn.IssueSessionAppCode(ctx, env.loginSession(t, admin, models.SessionOpenedPassword, nil), ActingProfile{}, AppCodePurposeSetup)
	if err != nil || adminCode.LinkAllowed || adminCode.Handle == "" {
		t.Fatalf("admin setup code = %+v, %v", adminCode, err)
	}
	if _, err := env.signIn.PreviewAppCode(ctx, adminCode.Code, AppCodePreviewFor{}); err != nil {
		t.Fatalf("preview of an administrator's scan-only code: %v", err)
	}
	if _, _, err := env.redeemCode(t, newTestKey(t), adminCode.Code); err != nil {
		t.Fatalf("redeem of an administrator's scan-only code: %v", err)
	}
	promoted := env.localAccount(t, "setup-promoted", models.RoleUser)
	early, err := env.signIn.IssueSessionAppCode(ctx, env.loginSession(t, promoted, models.SessionOpenedPassword, nil), ActingProfile{}, AppCodePurposeSetup)
	if err != nil || !early.LinkAllowed {
		t.Fatalf("early = %+v, %v", early, err)
	}
	if _, err := env.pool.Exec(ctx, `UPDATE users SET role = $1 WHERE id = $2`, models.RoleAdmin, promoted.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := env.signIn.PreviewAppCode(ctx, early.Code, AppCodePreviewFor{Session: true}); !errors.Is(err, ErrAppCodeInvalid) {
		t.Fatalf("preview for a promoted account: %v", err)
	}
	if _, err := env.signInWithCode(t, early.Code); !errors.Is(err, ErrAppCodeInvalid) {
		t.Fatalf("sign-in for a promoted account: %v", err)
	}
}

// checkOpenInSiloStatus: an Open in Silo code still enrolls keys with the
// app-key redeem, its status names the device, and once used it no longer
// previews.
func checkOpenInSiloStatus(t *testing.T, env *keyEnv, issuing *Claims) {
	t.Helper()
	ctx := t.Context()
	open, err := env.signIn.IssueSessionAppCode(ctx, issuing, ActingProfile{}, "")
	if err != nil {
		t.Fatal(err)
	}
	_, device, err := env.redeemCode(t, newTestKey(t), open.Code)
	if err != nil {
		t.Fatalf("redeem an Open in Silo code: %v", err)
	}
	status, err := env.signIn.ReadSessionAppCode(ctx, issuing, open.Handle)
	if err != nil || status.State != AppCodeStateUsed || status.UsedAt == nil || status.Device == nil ||
		status.Device.ID != env.deviceKeyRow(t, device).ID {
		t.Fatalf("after redeem: %+v, %v", status, err)
	}
	if _, err := env.signIn.PreviewAppCode(ctx, open.Code, AppCodePreviewFor{}); !errors.Is(err, ErrAppCodeInvalid) {
		t.Fatalf("preview of a used code: %v", err)
	}
}

// A session code's preview names its account no longer than a redeem would
// work: once the issuing session ends, the preview refuses it too.
func TestPreviewAppCodeAfterSignOutDB(t *testing.T) {
	env := newKeyEnv(t, "setupsignout")
	ctx := t.Context()
	user := env.localAccount(t, "setup-signout", models.RoleUser)
	issuing := env.loginSession(t, user, models.SessionOpenedPassword, nil)
	issued, err := env.signIn.IssueSessionAppCode(ctx, issuing, ActingProfile{}, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.pool.Exec(ctx, `UPDATE auth_sessions SET revoked_at = now() WHERE id = $1`, issuing.SessionID); err != nil {
		t.Fatal(err)
	}
	if _, err := env.signIn.PreviewAppCode(ctx, issued.Code, AppCodePreviewFor{}); !errors.Is(err, ErrAppCodeInvalid) {
		t.Fatalf("preview after sign-out: %v", err)
	}
}

// A password session's code previews only while the server still allows
// password sign-in, as its redeem would: turned off after issue, the preview
// refuses it too.
func TestPreviewAppCodeAfterLocalPasswordsOffDB(t *testing.T) {
	env := newKeyEnv(t, "setuppolicy")
	ctx := t.Context()
	t.Cleanup(saveSettings(t, env.pool, config.AuthLocalPasswordLoginSettingKey))
	user := env.localAccount(t, "setup-policy", models.RoleUser)
	issued, err := env.signIn.IssueSessionAppCode(ctx, env.loginSession(t, user, models.SessionOpenedPassword, nil), ActingProfile{}, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.signIn.PreviewAppCode(ctx, issued.Code, AppCodePreviewFor{}); err != nil {
		t.Fatalf("preview while password sign-in is on: %v", err)
	}
	env.setSetting(t, config.AuthLocalPasswordLoginSettingKey, "false")
	if _, err := env.signIn.PreviewAppCode(ctx, issued.Code, AppCodePreviewFor{}); !errors.Is(err, ErrAppCodeInvalid) {
		t.Fatalf("preview with password sign-in off: %v", err)
	}
	if _, _, err := env.redeemCode(t, newTestKey(t), issued.Code); err == nil {
		t.Fatal("redeem with password sign-in off succeeded; the preview's refusal must match it")
	}
}

// Remove on an Open in Silo code an app redeemed with app keys: on an account
// that had no person key, the redeem enrolled the scanner's person key, so the undo revokes it with every device
// it vouched for. On an account that already had one, the undo revokes only
// the device and keeps the account's key. A key that replaced the scanner's
// before the undo is reported and left alone; one enrolled after an earlier
// undo is neither.
func TestUndoSetupAppCodeDB(t *testing.T) {
	env := newKeyEnv(t, "setupundo")
	for _, tc := range []struct {
		name string
		run  func(*testing.T, *keyEnv)
	}{
		{"an account with no person key", undoRevokesScannerPersonKey},
		{"an account that held a person key", undoKeepsAccountPersonKey},
		{"the scanner's key was replaced", undoReportsReplacedPersonKey},
		{"a retried undo after a fresh key", undoRetryIgnoresLaterKey},
		{"replaced twice", undoReportsSuccessiveReplacements},
		{"an account's own key replaced", undoReportsReplacedAccountKey},
		{"the undo is audited", undoIsAudited},
		{"a replacement while the undo waits", undoReportsReplacementWhileWaiting},
		{"what the device set up stays", undoLeavesWhatTheDeviceSetUp},
	} {
		t.Run(tc.name, func(t *testing.T) { tc.run(t, env) })
	}
}

// setupRedeemed issues an Open in Silo code from a new password session on
// account and redeems it with a new person key, returning the session, the
// code and what the redeem enrolled. Only an Open in Silo code enrolls keys:
// a setup code only ever opens the limited session.
func setupRedeemed(t *testing.T, env *keyEnv, account *models.User) (*Claims, IssuedAppCode, *KeySignInResult, testKey, testKey) {
	t.Helper()
	issuing := env.loginSession(t, account, models.SessionOpenedPassword, nil)
	issued, err := env.signIn.IssueSessionAppCode(t.Context(), issuing, ActingProfile{}, "")
	if err != nil {
		t.Fatal(err)
	}
	scanner := newTestKey(t)
	result, device, err := env.redeemCode(t, scanner, issued.Code)
	if err != nil {
		t.Fatal(err)
	}
	return issuing, issued, result, scanner, device
}

func personKeyIDRevoked(t *testing.T, env *keyEnv, keyID string) bool {
	t.Helper()
	var revoked bool
	if err := env.pool.QueryRow(t.Context(), `SELECT revoked_at IS NOT NULL FROM auth_person_keys WHERE key_id = $1`, keyID).Scan(&revoked); err != nil {
		t.Fatal(err)
	}
	return revoked
}

func undoRevokesScannerPersonKey(t *testing.T, env *keyEnv) {
	ctx := t.Context()
	account := env.localAccount(t, "setup-undo-fresh", models.RoleUser)
	issuing := env.loginSession(t, account, models.SessionOpenedPassword, nil)
	issued, err := env.signIn.IssueSessionAppCode(ctx, issuing, ActingProfile{}, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := env.signIn.UndoSetupAppCode(ctx, issuing, issued.Handle); !errors.Is(err, ErrAppCodeInvalid) {
		t.Fatalf("undo before redeem: %v", err)
	}
	scanner := newTestKey(t)
	result, device, err := env.redeemCode(t, scanner, issued.Code)
	if err != nil || result.PersonKeyStatus != PersonKeyEnrolled {
		t.Fatalf("redeem: %+v, %v", result, err)
	}
	other := env.loginSession(t, account, models.SessionOpenedPassword, nil)
	if _, _, err := env.signIn.UndoSetupAppCode(ctx, other, issued.Handle); !errors.Is(err, ErrAppCodeInvalid) {
		t.Fatalf("another session's undo: %v", err)
	}
	if replaced, _, err := env.signIn.UndoSetupAppCode(ctx, issuing, issued.Handle); err != nil || replaced {
		t.Fatalf("undo: replaced %v, %v", replaced, err)
	}
	if key := env.deviceKeyRow(t, device); key.RevokedAt == nil {
		t.Fatalf("the scanned device keeps its key: %+v", key)
	}
	if !personKeyIDRevoked(t, env, scanner.pub.KeyID()) {
		t.Fatal("the person key the redeem enrolled is still live")
	}
	if _, _, err := env.signIn.UndoSetupAppCode(ctx, issuing, issued.Handle); err != nil {
		t.Fatalf("repeated undo: %v", err)
	}
}

func undoKeepsAccountPersonKey(t *testing.T, env *keyEnv) {
	held := env.localAccount(t, "setup-undo-held", models.RoleUser)
	accountPerson, _, _ := env.enroll(t, held)
	issuing, issued, result, _, device := setupRedeemed(t, env, held)
	if result.PersonKeyStatus != PersonKeyKept {
		t.Fatalf("redeem on an account with a person key: %+v", result)
	}
	if _, _, err := env.signIn.UndoSetupAppCode(t.Context(), issuing, issued.Handle); err != nil {
		t.Fatalf("undo: %v", err)
	}
	if key := env.deviceKeyRow(t, device); key.RevokedAt == nil {
		t.Fatalf("the scanned device keeps its key: %+v", key)
	}
	if personKeyIDRevoked(t, env, accountPerson.pub.KeyID()) {
		t.Fatal("the undo revoked the person key the account already held")
	}
}

// The undo can't tell who made a key that replaced the scanner's, so it
// reports the replacement and leaves that key alone.
func undoReportsReplacedPersonKey(t *testing.T, env *keyEnv) {
	ctx := t.Context()
	swapped := env.localAccount(t, "setup-undo-swapped", models.RoleUser)
	issuing, issued, _, _, _ := setupRedeemed(t, env, swapped)
	newer := newTestKey(t)
	if err := env.signIn.ReplacePersonKey(ctx, env.loginSession(t, swapped, models.SessionOpenedPassword, nil), newer.pub, ActingProfile{}); err != nil {
		t.Fatalf("replace the person key: %v", err)
	}
	if replaced, _, err := env.signIn.UndoSetupAppCode(ctx, issuing, issued.Handle); err != nil || !replaced {
		t.Fatalf("undo after replacement: replaced %v, %v", replaced, err)
	}
	if personKeyIDRevoked(t, env, newer.pub.KeyID()) {
		t.Fatal("the undo revoked a person key made after the setup")
	}
}

// A retried undo whose first answer was lost: a key the owner enrolled after
// the first undo is not a replacement of the scanner's.
func undoRetryIgnoresLaterKey(t *testing.T, env *keyEnv) {
	ctx := t.Context()
	retried := env.localAccount(t, "setup-undo-retried", models.RoleUser)
	issuing, issued, _, _, _ := setupRedeemed(t, env, retried)
	if replaced, _, err := env.signIn.UndoSetupAppCode(ctx, issuing, issued.Handle); err != nil || replaced {
		t.Fatalf("first undo: replaced %v, %v", replaced, err)
	}
	ownerKey := newTestKey(t)
	if err := env.signIn.ReplacePersonKey(ctx, env.loginSession(t, retried, models.SessionOpenedPassword, nil), ownerKey.pub, ActingProfile{}); err != nil {
		t.Fatalf("enroll a fresh person key: %v", err)
	}
	if replaced, _, err := env.signIn.UndoSetupAppCode(ctx, issuing, issued.Handle); err != nil || replaced {
		t.Fatalf("retried undo after a fresh key: replaced %v, %v", replaced, err)
	}
}

// Replaced twice (A by B, then B by C): C is newer than A's revocation, and
// is still a replacement.
func undoReportsSuccessiveReplacements(t *testing.T, env *keyEnv) {
	ctx := t.Context()
	account := env.localAccount(t, "setup-undo-twice", models.RoleUser)
	issuing, issued, _, _, _ := setupRedeemed(t, env, account)
	for range 2 {
		if err := env.signIn.ReplacePersonKey(ctx, env.loginSession(t, account, models.SessionOpenedPassword, nil), newTestKey(t).pub, ActingProfile{}); err != nil {
			t.Fatalf("replace the person key: %v", err)
		}
	}
	if replaced, _, err := env.signIn.UndoSetupAppCode(ctx, issuing, issued.Handle); err != nil || !replaced {
		t.Fatalf("undo after two replacements: replaced %v, %v", replaced, err)
	}
}

// On an account that already held a person key, the redeem made none, but
// the scanner's session could still replace the account's key before the
// undo: that is reported too.
func undoReportsReplacedAccountKey(t *testing.T, env *keyEnv) {
	ctx := t.Context()
	held := env.localAccount(t, "setup-undo-held-swapped", models.RoleUser)
	env.enroll(t, held)
	issuing, issued, result, _, _ := setupRedeemed(t, env, held)
	if result.PersonKeyStatus != PersonKeyKept {
		t.Fatalf("redeem: %+v", result)
	}
	if err := env.signIn.ReplacePersonKey(ctx, env.loginSession(t, held, models.SessionOpenedPassword, nil), newTestKey(t).pub, ActingProfile{}); err != nil {
		t.Fatalf("replace the account's person key: %v", err)
	}
	if replaced, _, err := env.signIn.UndoSetupAppCode(ctx, issuing, issued.Handle); err != nil || !replaced {
		t.Fatalf("undo after the account key was replaced: replaced %v, %v", replaced, err)
	}
}

// The undo revokes keys, so an opted-in request records one row naming
// what it revoked, never key material.
func undoIsAudited(t *testing.T, env *keyEnv) {
	account := env.localAccount(t, "setup-undo-audited", models.RoleUser)
	issuing, issued, _, scanner, device := setupRedeemed(t, env, account)
	reqCtx := env.addedCtx(t, "/api/v2/auth/app-codes/{id}/undo", &account.ID)
	if _, _, err := env.signIn.UndoSetupAppCode(reqCtx, issuing, issued.Handle); err != nil {
		t.Fatalf("undo: %v", err)
	}
	row := audittest.One(t, env.pool, auditmutation.ActionAppCodeSetupUndone, auditmutation.TargetUser, strconv.Itoa(account.ID))
	if got := audittest.Value(row.Change(t, auditFieldRevokedDeviceKeys).Before); !strings.Contains(got, env.deviceKeyRow(t, device).ID) {
		t.Fatalf("revoked devices = %s", got)
	}
	var personID string
	if err := env.pool.QueryRow(t.Context(), `SELECT id::text FROM auth_person_keys WHERE key_id = $1`, scanner.pub.KeyID()).Scan(&personID); err != nil {
		t.Fatal(err)
	}
	if got := audittest.Value(row.Change(t, auditFieldRevokedPersonKey).Before); got != `"`+personID+`"` {
		t.Fatalf("revoked person key = %s, want %s", got, personID)
	}
	// A retry revokes nothing more, so it records nothing more.
	retryCtx := env.addedCtx(t, "/api/v2/auth/app-codes/{id}/undo", &account.ID)
	if _, _, err := env.signIn.UndoSetupAppCode(retryCtx, issuing, issued.Handle); err != nil {
		t.Fatalf("retried undo: %v", err)
	}
	audittest.One(t, env.pool, auditmutation.ActionAppCodeSetupUndone, auditmutation.TargetUser, strconv.Itoa(account.ID))
}

// A key that replaced the person key while the undo waited for the account
// lock is reported, and so is it when the undo is retried. Regression: the
// undo stamped undone_at with its transaction's start, before the
// replacing key's, so the retry took that key for one enrolled after it.
func undoReportsReplacementWhileWaiting(t *testing.T, env *keyEnv) {
	ctx := t.Context()
	account := env.localAccount(t, "setup-undo-waiting", models.RoleUser)
	issuing, issued, _, scanner, _ := setupRedeemed(t, env, account)
	hold, err := env.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { rollbackWithin(hold) })
	// NO KEY UPDATE blocks the undo's account lock but not the key share
	// the replacing key's insert takes on the account through its FK.
	if _, err := hold.Exec(ctx, `SELECT 1 FROM users WHERE id = $1 FOR NO KEY UPDATE`, account.ID); err != nil {
		t.Fatal(err)
	}
	type answer struct {
		replaced bool
		err      error
	}
	done := make(chan answer, 1)
	go func() {
		replaced, _, err := env.signIn.UndoSetupAppCode(ctx, issuing, issued.Handle)
		done <- answer{replaced, err}
	}()
	waitBlockedBy(t, env, hold.Conn().PgConn().PID())
	// Whoever holds the account now replaces the scanner's key, in a
	// transaction that starts after the undo's.
	replace, err := env.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := replace.Exec(ctx, `UPDATE auth_person_keys SET revoked_at = now() WHERE key_id = $1`, scanner.pub.KeyID()); err != nil {
		t.Fatal(err)
	}
	if _, err := insertPersonKeyTx(ctx, replace, NewPersonKey{UserID: account.ID, PublicKey: newTestKey(t).pub, EnrolledVia: models.AppKeyEnrolledSession}); err != nil {
		t.Fatal(err)
	}
	if err := replace.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := hold.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if got := <-done; got.err != nil || !got.replaced {
		t.Fatalf("undo = %+v, want the replacement reported", got)
	}
	if replaced, _, err := env.signIn.UndoSetupAppCode(ctx, issuing, issued.Handle); err != nil || !replaced {
		t.Fatalf("retried undo = %v, %v; want the replacement still reported", replaced, err)
	}
}

// The undo removes the device the code enrolled and, when the redeem made
// the account's person key, that key and the devices it vouched for. It
// doesn't remove anything the device set up while it was signed in, such
// as an API key; the panel says so, and the person reviews Your Devices and
// Signed-in sessions. This pins that limit: the undo tracks no provenance.
func undoLeavesWhatTheDeviceSetUp(t *testing.T, env *keyEnv) {
	ctx := t.Context()
	held := env.localAccount(t, "setup-undo-leaves", models.RoleUser)
	env.enroll(t, held)
	issuing, issued, result, _, _ := setupRedeemed(t, env, held)
	if result.PersonKeyStatus != PersonKeyKept {
		t.Fatalf("redeem on an account with a person key: %+v", result)
	}
	// The device's session creates an API key.
	key, err := NewAPIKeyRepository(env.pool).Create(ctx, held.ID, "made by the scanned device", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := env.signIn.UndoSetupAppCode(ctx, issuing, issued.Handle); err != nil {
		t.Fatalf("undo: %v", err)
	}
	var live bool
	if err := env.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM api_keys WHERE id = $1)`, key.ID).Scan(&live); err != nil {
		t.Fatal(err)
	}
	if !live {
		t.Fatal("the undo removed an API key; the panel's warning and docs say it doesn't")
	}
}

// A sign-in provider that can't be asked is not a refusal: the preview
// answers it as it is, so the app keeps a code that will work once the
// provider is back, instead of dropping it as app_code_invalid.
func TestPreviewAppCodeProviderOutageDB(t *testing.T) {
	env := newKeyEnv(t, "setupoutage")
	ctx := t.Context()
	issued, err := env.signIn.IssueSessionAppCode(ctx, env.loginSession(t, env.user, models.SessionOpenedProvider, &env.identityID), ActingProfile{}, "")
	if err != nil {
		t.Fatal(err)
	}
	var installation int
	if err := env.pool.QueryRow(ctx, `SELECT plugin_installation_id FROM plugin_auth_identities WHERE id = $1`, env.identityID).Scan(&installation); err != nil {
		t.Fatal(err)
	}
	env.exec(t, `UPDATE plugin_installations SET enabled = false WHERE id = $1`, installation)
	t.Cleanup(func() {
		_, _ = env.pool.Exec(context.WithoutCancel(ctx), `UPDATE plugin_installations SET enabled = true WHERE id = $1`, installation)
	})
	if _, err := env.signIn.PreviewAppCode(ctx, issued.Code, AppCodePreviewFor{}); !errors.Is(err, ErrProviderUnavailable) || errors.Is(err, ErrAppCodeInvalid) {
		t.Fatalf("preview during a provider outage: %v", err)
	}
}

// A used setup code stays for an hour after its sign-in, past its ten
// minutes, so a code used near their end keeps its status and undo; an
// unused expired code, and a used one older than the hour, go. The sign-in
// moves the code's expiry to the end of that hour, so the cleanup deletes by
// expiry alone, as an older server's does.
func TestAppCodeStatusRetentionDB(t *testing.T) {
	env := newSetupCodeEnv(t, "appcoderetain")
	ctx := t.Context()
	issuing := env.loginSession(t, env.user, models.SessionOpenedProvider, &env.identityID)
	used := func(ago time.Duration) IssuedAppCode {
		t.Helper()
		issued := env.issueSetupCode(t, issuing)
		if _, err := env.signInWithCode(t, issued.Code); err != nil {
			t.Fatal(err)
		}
		// As if the sign-in happened ago.
		env.exec(t, `UPDATE auth_app_codes SET redeemed_at = redeemed_at - make_interval(secs => $2),
			expires_at = expires_at - make_interval(secs => $2) WHERE handle = $1`, issued.Handle, ago.Seconds())
		return issued
	}
	recent, old := used(15*time.Minute), used(2*time.Hour)
	unused := env.issueSetupCode(t, issuing)
	env.exec(t, `UPDATE auth_app_codes SET expires_at = NOW() - INTERVAL '1 minute' WHERE handle = $1`, unused.Handle)
	if _, err := NewKeyChallenges(env.pool).DeleteExpiredChallenges(ctx); err != nil {
		t.Fatal(err)
	}
	left := func(code IssuedAppCode) bool {
		var ok bool
		if err := env.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM auth_app_codes WHERE handle = $1)`, code.Handle).Scan(&ok); err != nil {
			t.Fatal(err)
		}
		return ok
	}
	if !left(recent) || left(old) || left(unused) {
		t.Fatalf("kept: used 15 minutes ago %v (want true), used two hours ago %v, unused %v (want false)",
			left(recent), left(old), left(unused))
	}
	if status, err := env.signIn.ReadSessionAppCode(ctx, issuing, recent.Handle); err != nil || status.State != AppCodeStateUsed {
		t.Errorf("status of the code used 15 minutes ago = %+v, %v; want used", status, err)
	}
}
