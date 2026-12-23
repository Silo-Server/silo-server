package auth

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"testing"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/google/uuid"

	"github.com/Silo-Server/silo-server/internal/appkeys"
	"github.com/Silo-Server/silo-server/internal/appkeys/appkeystest"
	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/models"
)

const keyTestServerID = "96c1bd08-b839-4d47-980e-57d4e7a44cfa"

type testKey struct {
	priv *appkeystest.Key
	pub  appkeys.PublicKey
}

func newTestKey(t *testing.T) testKey {
	t.Helper()
	k := appkeystest.NewKey(t)
	return testKey{priv: &k, pub: k.Public()}
}

func (k testKey) sign(t *testing.T, purpose appkeys.Purpose, payload string) string {
	t.Helper()
	return k.priv.Sign(t, purpose, payload)
}

// keyEnv is the re-check env (an account signed in through a provider, and
// an auth service whose refresh re-checks it) with app key sign-in on a
// fixed clock.
type keyEnv struct {
	*recheckEnv
	signIn *AppKeySignIn
	now    time.Time
}

func newKeyEnv(t *testing.T, label string) *keyEnv {
	t.Helper()
	env := &keyEnv{recheckEnv: newRecheckEnv(t, label, ""), now: time.Now().Truncate(time.Second)}
	env.signIn = NewAppKeySignIn(env.pool, env.svc, AllowAppKeyEnrollment)
	env.signIn.now = func() time.Time { return env.now }
	return env
}

// message is one signed request under construction: the payload fields, and
// who signs. Purpose is the signing purpose; the payload's purpose field
// follows it unless a test overrides it in fields.
type message struct {
	purpose appkeys.Purpose
	signer  testKey
	device  *testKey // signs device_sig and is the payload's device_key
	fields  map[string]any
}

// challenge issues a real challenge and returns it.
func (e *keyEnv) challenge(t *testing.T) string {
	t.Helper()
	challenge, _, err := e.signIn.IssueChallenge(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return challenge
}

// request signs m on a fresh challenge, unless m names one.
func (e *keyEnv) request(t *testing.T, m message) KeyRequest {
	t.Helper()
	reply := appkeystest.ReplyKey(t)
	payload := map[string]any{
		"purpose": string(m.purpose), "server_id": keyTestServerID,
		"iat": e.now.Unix() - 10, "exp": e.now.Unix() + 110,
		"origin": "https://media.example.test", "reply_key": reply,
	}
	if m.device != nil {
		payload["device_key"] = m.device.pub.String()
		payload["device_name"] = "Phone"
		payload["device_platform"] = "ios"
	}
	for k, v := range m.fields {
		payload[k] = v
	}
	if _, ok := payload["challenge"]; !ok {
		payload["challenge"] = e.challenge(t)
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	encoded := base64.RawURLEncoding.EncodeToString(raw)
	env := appkeys.Envelope{KeyID: m.signer.pub.KeyID(), Payload: encoded, Sig: m.signer.sign(t, m.purpose, encoded)}
	if m.device != nil {
		deviceSig := m.device.sign(t, m.purpose, encoded)
		env.DeviceSig = &deviceSig
	}
	return KeyRequest{Envelope: env, ServerID: keyTestServerID}
}

// session opens a login session of user, opened the way via says.
func (e *keyEnv) loginSession(t *testing.T, user *models.User, via string, identityID *int64) *Claims {
	t.Helper()
	session := models.AuthSession{ID: uuid.NewString(), UserID: user.ID, DeviceName: "browser",
		ExpiresAt: time.Now().Add(time.Hour), OpenedVia: via, IdentityID: identityID}
	if err := e.svc.sessions.Create(t.Context(), session); err != nil {
		t.Fatal(err)
	}
	return &Claims{UserID: user.ID, Role: user.Role, SessionID: session.ID, TokenType: TokenTypeAccess}
}

// enroll enrolls a person key and a device key for user from a password
// session and returns the keys.
func (e *keyEnv) enroll(t *testing.T, user *models.User) (testKey, testKey, *KeySignInResult) {
	t.Helper()
	person, device := newTestKey(t), newTestKey(t)
	claims := e.loginSession(t, user, models.SessionOpenedPassword, nil)
	result, err := e.signIn.Enroll(t.Context(), KeyEnrollRequest{
		KeyRequest: e.request(t, message{purpose: appkeys.PurposeEnroll, signer: person, device: &device}),
		PersonKey:  person.pub, Claims: claims,
	})
	if err != nil {
		t.Fatalf("enroll: %v", err)
	}
	return person, device, result
}

func (e *keyEnv) sessionLive(t *testing.T, id string, userID int) bool {
	t.Helper()
	_, active, err := e.svc.sessions.ActiveSession(t.Context(), id, userID)
	if err != nil {
		t.Fatal(err)
	}
	return active
}

// A challenge works once, on any node, and only before it expires; a
// request whose signature fails does not spend it, so a stranger can't burn
// a device's challenge.
func TestKeyChallengeRulesDB(t *testing.T) {
	env := newKeyEnv(t, "keychallenge")
	ctx := t.Context()
	user := env.localAccount(t, "keychallenge-user", models.RoleUser)
	_, device, _ := env.enroll(t, user)
	signIn := func(t *testing.T, m message) error {
		_, err := env.signIn.SignIn(ctx, env.request(t, m))
		return err
	}
	base := message{purpose: appkeys.PurposeSignIn, signer: device}
	t.Run("replayed challenge", func(t *testing.T) {
		req := env.request(t, base)
		if _, err := env.signIn.SignIn(ctx, req); err != nil {
			t.Fatal(err)
		}
		if _, err := env.signIn.SignIn(ctx, req); !errors.Is(err, ErrKeyChallengeInvalid) {
			t.Fatalf("replay: %v", err)
		}
	})
	t.Run("expired challenge", func(t *testing.T) {
		challenge := env.challenge(t)
		raw, _ := base64.RawURLEncoding.DecodeString(challenge)
		sum := sha256.Sum256(raw)
		if _, err := env.pool.Exec(ctx, `UPDATE auth_key_challenges SET expires_at = NOW() - INTERVAL '1 second' WHERE challenge_hash = $1`, sum[:]); err != nil {
			t.Fatal(err)
		}
		if err := signIn(t, message{purpose: appkeys.PurposeSignIn, signer: device, fields: map[string]any{"challenge": challenge}}); !errors.Is(err, ErrKeyChallengeInvalid) {
			t.Fatalf("expired: %v", err)
		}
	})
	t.Run("a failed signature leaves the challenge", func(t *testing.T) {
		challenge := env.challenge(t)
		forged := env.request(t, message{purpose: appkeys.PurposeSignIn, signer: device, fields: map[string]any{"challenge": challenge}})
		forged.Envelope.Sig = newTestKey(t).sign(t, appkeys.PurposeSignIn, forged.Envelope.Payload)
		if _, err := env.signIn.SignIn(ctx, forged); appkeys.CodeOf(err) != appkeys.CodeSignatureInvalid {
			t.Fatalf("forged: %v", err)
		}
		if err := signIn(t, message{purpose: appkeys.PurposeSignIn, signer: device, fields: map[string]any{"challenge": challenge}}); err != nil {
			t.Fatalf("the challenge was spent by a failed signature: %v", err)
		}
	})
}

// The rules the service adds to the signature checks the protocol vectors in
// internal/appkeys pin: a known-wrong origin is refused, each route takes only
// its own envelope, a public key is enrolled once, and a revoked key signs
// nothing in.
func TestKeySignInRefusalsDB(t *testing.T) {
	env := newKeyEnv(t, "keyrules")
	ctx := t.Context()
	user := env.localAccount(t, "keyrules-user", models.RoleUser)
	person, device, _ := env.enroll(t, user)
	signIn := func(t *testing.T, m message) error {
		_, err := env.signIn.SignIn(ctx, env.request(t, m))
		return err
	}
	base := message{purpose: appkeys.PurposeSignIn, signer: device}

	t.Run("an introduce envelope at sign-in", func(t *testing.T) {
		other := newTestKey(t)
		req := env.request(t, message{purpose: appkeys.PurposeIntroduce, signer: person, device: &other})
		if _, err := env.signIn.SignIn(ctx, req); appkeys.CodeOf(err) != appkeys.CodeEnvelopeMalformed {
			t.Fatalf("introduce at sign-in: %v", err)
		}
	})
	t.Run("a known-wrong origin", func(t *testing.T) {
		req := env.request(t, base)
		req.CheckOrigin = func(string) error { return ErrKeyOriginMismatch }
		if _, err := env.signIn.SignIn(ctx, req); !errors.Is(err, ErrKeyOriginMismatch) {
			t.Fatalf("origin: %v", err)
		}
	})
	t.Run("introduce without a valid device_sig", func(t *testing.T) {
		other := newTestKey(t)
		req := env.request(t, message{purpose: appkeys.PurposeIntroduce, signer: person, device: &other})
		forged := newTestKey(t).sign(t, appkeys.PurposeIntroduce, req.Envelope.Payload)
		req.Envelope.DeviceSig = &forged
		if _, err := env.signIn.Introduce(ctx, req); appkeys.CodeOf(err) != appkeys.CodeDeviceSignatureInvalid {
			t.Fatalf("introduce: %v", err)
		}
	})
	t.Run("an enrolled public key enrolls again", func(t *testing.T) {
		req := env.request(t, message{purpose: appkeys.PurposeIntroduce, signer: person, device: &device})
		if _, err := env.signIn.Introduce(ctx, req); !errors.Is(err, ErrAppKeyAlreadyEnrolled) {
			t.Fatalf("re-enroll: %v", err)
		}
	})
	t.Run("revoked keys", func(t *testing.T) {
		introduced := newTestKey(t)
		result, err := env.signIn.Introduce(ctx, env.request(t, message{purpose: appkeys.PurposeIntroduce, signer: person, device: &introduced}))
		if err != nil || result.Status != appkeys.ReplySignedIn || result.Pair == nil {
			t.Fatalf("introduce = %+v, %v", result, err)
		}
		if _, err := env.signIn.keys.RevokeDeviceKey(ctx, user.ID, result.DeviceID); err != nil {
			t.Fatal(err)
		}
		if env.sessionLive(t, result.Pair.SessionID, user.ID) {
			t.Fatal("the revoked key's session is still live")
		}
		if err := signIn(t, message{purpose: appkeys.PurposeSignIn, signer: introduced}); !errors.Is(err, ErrKeySignatureInvalid) {
			t.Fatalf("revoked device key: %v", err)
		}
		if err := env.signIn.keys.RevokePersonKey(ctx, user.ID); err != nil {
			t.Fatal(err)
		}
		other := newTestKey(t)
		if _, err := env.signIn.Introduce(ctx, env.request(t, message{purpose: appkeys.PurposeIntroduce, signer: person, device: &other})); !errors.Is(err, ErrKeySignatureInvalid) {
			t.Fatalf("revoked person key: %v", err)
		}
		if err := signIn(t, base); err != nil {
			t.Fatalf("revoking the person key stopped a device already in: %v", err)
		}
	})
}

// An administrator's new device waits for approval: introduce stores its key
// waiting and answers approval_required with no tokens, the device may ask
// again no sooner than every five seconds, and after a day, or once denied,
// it is refused.
func TestKeySignInAdminWaitsForApprovalDB(t *testing.T) {
	env := newKeyEnv(t, "keyadmin")
	ctx := t.Context()
	admin := env.localAccount(t, "keyadmin-admin", models.RoleAdmin)
	person, _, _ := env.enroll(t, admin)
	waiting := newTestKey(t)
	result, err := env.signIn.Introduce(ctx, env.request(t, message{purpose: appkeys.PurposeIntroduce, signer: person, device: &waiting}))
	if err != nil || result.Status != appkeys.ReplyApprovalRequired || result.Pair != nil || result.DeviceID == "" {
		t.Fatalf("introduce = %+v, %v", result, err)
	}
	sessions := func() int {
		var n int
		if err := env.pool.QueryRow(ctx, `SELECT COUNT(*) FROM auth_sessions WHERE device_key_id = $1`, result.DeviceID).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	signIn := func() (*KeySignInResult, error) {
		return env.signIn.SignIn(ctx, env.request(t, message{purpose: appkeys.PurposeSignIn, signer: waiting}))
	}
	var retry *KeyRetryError
	if _, err := signIn(); !errors.As(err, &retry) || retry.RetryAfter <= 0 || retry.RetryAfter > appkeys.PendingRetryInterval {
		t.Fatalf("asking again at once = %v", err)
	}
	if _, err := env.pool.Exec(ctx, `UPDATE auth_device_keys SET last_attempt_at = NOW() - INTERVAL '6 seconds' WHERE id = $1`, result.DeviceID); err != nil {
		t.Fatal(err)
	}
	again, err := signIn()
	if err != nil || again.Status != appkeys.ReplyApprovalRequired || again.Pair != nil || sessions() != 0 {
		t.Fatalf("waiting sign-in = %+v, %v, %d sessions", again, err, sessions())
	}
	if _, err := env.pool.Exec(ctx, `UPDATE auth_device_keys SET created_at = NOW() - INTERVAL '25 hours', last_attempt_at = NULL WHERE id = $1`, result.DeviceID); err != nil {
		t.Fatal(err)
	}
	if _, err := signIn(); !errors.Is(err, ErrAppKeyDenied) {
		t.Fatalf("after a day = %v", err)
	}
	if _, err := env.pool.Exec(ctx, `UPDATE auth_device_keys SET created_at = NOW(), status = 'denied' WHERE id = $1`, result.DeviceID); err != nil {
		t.Fatal(err)
	}
	if _, err := signIn(); !errors.Is(err, ErrAppKeyDenied) {
		t.Fatalf("denied = %v", err)
	}
}

// The session rule: changes that hand out lasting access, and reading the
// key list, are refused from a session a device sign-in opened, from one
// another app's key opened, from one demo sign-in opened, and from one older
// than the record; approving a device sign-in refuses only the app's. An API
// key, an administrator acting as the account and a remote-playback session
// are refused everything.
func TestSessionAllowsDB(t *testing.T) {
	env := newKeyEnv(t, "keyrule")
	ctx := t.Context()
	user := env.localAccount(t, "keyrule-user", models.RoleUser)
	_, _, enrolled := env.enroll(t, user)
	grant, err := env.signIn.keys.InsertDeviceKey(ctx, NewDeviceKey{UserID: user.ID, PublicKey: newTestKey(t).pub,
		Kind: models.DeviceKeyKindApp, Name: "Other app", EnrolledVia: models.AppKeyEnrolledGrant})
	if err != nil {
		t.Fatal(err)
	}
	grantSession := env.loginSession(t, user, models.SessionOpenedAppKey, nil)
	if _, err := env.pool.Exec(ctx, `UPDATE auth_sessions SET device_key_id = $2 WHERE id = $1`, grantSession.SessionID, grant.ID); err != nil {
		t.Fatal(err)
	}
	keySession := &Claims{UserID: user.ID, SessionID: enrolled.Pair.SessionID, TokenType: TokenTypeAccess}
	impersonated := *env.loginSession(t, user, models.SessionOpenedPassword, nil)
	impersonator := user.ID + 1
	impersonated.ImpersonatorUserID = &impersonator
	remote := *env.loginSession(t, user, models.SessionOpenedPassword, nil)
	remote.SessionPurpose = models.SessionPurposeRemotePlayback
	demo := env.loginSession(t, user, models.SessionOpenedDemo, nil)
	for _, tc := range []struct {
		name                  string
		claims                *Claims
		manage, approve, read bool
	}{
		{name: "password", claims: env.loginSession(t, user, models.SessionOpenedPassword, nil), manage: true, approve: true, read: true},
		{name: "provider", claims: env.loginSession(t, user, models.SessionOpenedProvider, nil), manage: true, approve: true, read: true},
		{name: "own app key", claims: keySession, manage: true, approve: true, read: true},
		{name: "device sign-in", claims: env.loginSession(t, user, models.SessionOpenedDeviceLogin, nil), approve: true},
		{name: "older than the record", claims: env.loginSession(t, user, "", nil), approve: true},
		{name: "another app's key", claims: grantSession},
		{name: "demo sign-in", claims: demo, approve: true},
		{name: "administrator acting as the account", claims: &impersonated},
		{name: "API key", claims: &Claims{UserID: user.ID, TokenType: TokenTypeAPIKey}},
		{name: "remote playback", claims: &remote},
	} {
		t.Run(tc.name, func(t *testing.T) {
			allowed := func(action SessionAction, want bool) {
				t.Helper()
				err := SessionAllows(ctx, env.pool, tc.claims, action)
				if want && err != nil || !want && !errors.Is(err, ErrSessionNotAllowed) {
					t.Fatalf("action %d: err = %v, want allowed %v", action, err, want)
				}
			}
			allowed(ActionManageKeys, tc.manage)
			allowed(ActionApproveDeviceSignIn, tc.approve)
			allowed(ActionReadKeys, tc.read)
			// A personal API key or a linked sign-in is refused only to
			// another app's session and a demo session. The operations' own
			// rules decide the rest, as before app keys: they already keep
			// out an API key, an administrator acting as the account and
			// remote playback.
			refused := tc.claims == grantSession || tc.claims == demo
			if err := SessionMayIssueCredential(ctx, env.pool, tc.claims); !refused && err != nil || refused && !errors.Is(err, ErrSessionNotAllowed) {
				t.Fatalf("issuing a credential: err = %v, want refused %v", err, refused)
			}
		})
	}
}

// enroll and the person key replacement give lasting access, so a TV's
// session (device sign-in) can't make them; a different person key already
// on the account is a conflict.
func TestKeyEnrollRulesDB(t *testing.T) {
	env := newKeyEnv(t, "keyenroll")
	ctx := t.Context()
	user := env.localAccount(t, "keyenroll-user", models.RoleUser)
	person, _, result := env.enroll(t, user)
	if result.PersonKeyID != person.pub.KeyID() || result.Pair == nil || !env.sessionLive(t, result.Pair.SessionID, user.ID) {
		t.Fatalf("enroll = %+v", result)
	}
	tv := env.loginSession(t, user, models.SessionOpenedDeviceLogin, nil)
	device := newTestKey(t)
	if _, err := env.signIn.Enroll(ctx, KeyEnrollRequest{
		KeyRequest: env.request(t, message{purpose: appkeys.PurposeEnroll, signer: person, device: &device}), PersonKey: person.pub, Claims: tv,
	}); !errors.Is(err, ErrSessionNotAllowed) {
		t.Fatalf("enroll from device sign-in = %v", err)
	}
	if err := env.signIn.ReplacePersonKey(ctx, tv, newTestKey(t).pub, ActingProfile{}); !errors.Is(err, ErrSessionNotAllowed) {
		t.Fatalf("replace from device sign-in = %v", err)
	}
	browser := env.loginSession(t, user, models.SessionOpenedPassword, nil)
	forged := env.request(t, message{purpose: appkeys.PurposeEnroll, signer: person, device: &device})
	forgedSig := newTestKey(t).sign(t, appkeys.PurposeEnroll, forged.Envelope.Payload)
	forged.Envelope.DeviceSig = &forgedSig
	if _, err := env.signIn.Enroll(ctx, KeyEnrollRequest{KeyRequest: forged, PersonKey: person.pub, Claims: browser}); appkeys.CodeOf(err) != appkeys.CodeDeviceSignatureInvalid {
		t.Fatalf("enroll without a valid device_sig = %v", err)
	}
	other := newTestKey(t)
	if _, err := env.signIn.Enroll(ctx, KeyEnrollRequest{
		KeyRequest: env.request(t, message{purpose: appkeys.PurposeEnroll, signer: other, device: &device}), PersonKey: other.pub, Claims: browser,
	}); !errors.Is(err, ErrPersonKeyConflict) {
		t.Fatalf("enroll a second person key = %v", err)
	}
	enrollAsIntroduce := env.request(t, message{purpose: appkeys.PurposeIntroduce, signer: person, device: &device})
	if _, err := env.signIn.Enroll(ctx, KeyEnrollRequest{KeyRequest: enrollAsIntroduce, PersonKey: person.pub, Claims: browser}); appkeys.CodeOf(err) != appkeys.CodeSignatureInvalid {
		t.Fatalf("an introduce envelope at enroll = %v", err)
	}
	replacement := newTestKey(t)
	if err := env.signIn.ReplacePersonKey(ctx, browser, replacement.pub, ActingProfile{}); err != nil {
		t.Fatal(err)
	}
	keys, err := env.signIn.ListOwnKeys(ctx, browser)
	if err != nil || keys.Person == nil || keys.Person.KeyID != replacement.pub.KeyID() || len(keys.Devices) != 1 {
		t.Fatalf("keys after replacement = %+v, %v", keys, err)
	}
	// A session whose provider identity is gone (identity_id NULL,
	// provider_since set) can't make a person key bound to nothing.
	gone := env.loginSession(t, user, models.SessionOpenedProvider, nil)
	if _, err := env.pool.Exec(ctx, `UPDATE auth_sessions SET provider_since = NOW() WHERE id = $1`, gone.SessionID); err != nil {
		t.Fatal(err)
	}
	if err := env.signIn.ReplacePersonKey(ctx, gone, newTestKey(t).pub, ActingProfile{}); !errors.Is(err, ErrProviderSignInRequired) {
		t.Fatalf("replace from a session whose identity is gone = %v", err)
	}
}

// Who may revoke a device key: a device its own (which ends the session
// asking), another app only its own, a TV session none.
func TestRevokeOwnDeviceKeyRulesDB(t *testing.T) {
	env := newKeyEnv(t, "keyrevoke")
	ctx := t.Context()
	user := env.localAccount(t, "keyrevoke-user", models.RoleUser)
	_, _, enrolled := env.enroll(t, user)
	grant, err := env.signIn.keys.InsertDeviceKey(ctx, NewDeviceKey{UserID: user.ID, PublicKey: newTestKey(t).pub,
		Kind: models.DeviceKeyKindApp, Name: "Other app", EnrolledVia: models.AppKeyEnrolledGrant})
	if err != nil {
		t.Fatal(err)
	}
	grantSession := env.loginSession(t, user, models.SessionOpenedAppKey, nil)
	if _, err := env.pool.Exec(ctx, `UPDATE auth_sessions SET device_key_id = $2 WHERE id = $1`, grantSession.SessionID, grant.ID); err != nil {
		t.Fatal(err)
	}
	tv := env.loginSession(t, user, models.SessionOpenedDeviceLogin, nil)
	if err := env.signIn.RevokeOwnDeviceKey(ctx, tv, enrolled.DeviceID); !errors.Is(err, ErrSessionNotAllowed) {
		t.Fatalf("a TV revoking = %v", err)
	}
	if err := env.signIn.RevokeOwnDeviceKey(ctx, grantSession, enrolled.DeviceID); !errors.Is(err, ErrSessionNotAllowed) {
		t.Fatalf("another app revoking the person's device = %v", err)
	}
	self := &Claims{UserID: user.ID, SessionID: enrolled.Pair.SessionID, TokenType: TokenTypeAccess}
	if err := env.signIn.RevokeOwnDeviceKey(ctx, self, enrolled.DeviceID); err != nil {
		t.Fatal(err)
	}
	if env.sessionLive(t, enrolled.Pair.SessionID, user.ID) {
		t.Fatal("a device revoking its own key kept its session")
	}
	if err := env.signIn.RevokeOwnDeviceKey(ctx, grantSession, grant.ID); err != nil {
		t.Fatalf("an app revoking its own key = %v", err)
	}
}

// A key that is not provider-bound is a local credential: while local
// password sign-in is off it signs in only for a break-glass account.
func TestKeySignInLocalPasswordsOffDB(t *testing.T) {
	env := newKeyEnv(t, "keylocal")
	ctx := t.Context()
	user := env.localAccount(t, "keylocal-user", models.RoleUser)
	_, device, _ := env.enroll(t, user)
	breakGlass := env.localAccount(t, "keylocal-admin", models.RoleAdmin)
	if _, err := env.pool.Exec(ctx, `UPDATE users SET break_glass = true WHERE id = $1`, breakGlass.ID); err != nil {
		t.Fatal(err)
	}
	_, adminDevice, _ := env.enroll(t, breakGlass)
	if _, err := env.pool.Exec(ctx, `INSERT INTO server_settings (key, value) VALUES ($1, 'false')
		ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value`, config.AuthLocalPasswordLoginSettingKey); err != nil {
		t.Fatal(err)
	}
	if _, err := env.signIn.SignIn(ctx, env.request(t, message{purpose: appkeys.PurposeSignIn, signer: device})); !errors.Is(err, ErrLocalLoginDisabled) {
		t.Fatalf("local key with local passwords off = %v", err)
	}
	if _, err := env.signIn.SignIn(ctx, env.request(t, message{purpose: appkeys.PurposeSignIn, signer: adminDevice})); err != nil {
		t.Fatalf("break-glass key with local passwords off = %v", err)
	}
}

// A provider-bound key inherits the provider checks of the session that
// enrolled it. Its session continues the identity with provider_since at the
// identity's last vouched time, not the sign-in time, so a key sign-in never
// restarts the age of a chain the provider can't re-check: past that age the
// key is refused until the person signs in through the provider again.
func TestKeySessionContinuesProviderChainDB(t *testing.T) {
	env := newKeyEnv(t, "keychain")
	t.Cleanup(saveSettings(t, env.pool, config.AuthRefreshTokenExpirySettingKey))
	ctx := t.Context()
	if _, err := env.pool.Exec(ctx, `DELETE FROM server_settings WHERE key = $1`, config.AuthRefreshTokenExpirySettingKey); err != nil {
		t.Fatal(err)
	}
	vouched := time.Now().Add(-10 * 24 * time.Hour).Truncate(time.Second)
	setVouched := func(at time.Time) {
		t.Helper()
		if _, err := env.pool.Exec(ctx, `UPDATE plugin_auth_identities SET last_authenticated_at = $2 WHERE id = $1`, env.identityID, at); err != nil {
			t.Fatal(err)
		}
	}
	setVouched(vouched)

	person, device := newTestKey(t), newTestKey(t)
	claims := env.loginSession(t, env.user, models.SessionOpenedProvider, &env.identityID)
	enrolled, err := env.signIn.Enroll(ctx, KeyEnrollRequest{
		KeyRequest: env.request(t, message{purpose: appkeys.PurposeEnroll, signer: person, device: &device}),
		PersonKey:  person.pub, Claims: claims,
	})
	if err != nil {
		t.Fatal(err)
	}
	keys, err := env.signIn.keys.ListAccountKeys(ctx, env.user.ID)
	if err != nil || keys.Person == nil || !keys.Person.ProviderBound || len(keys.Devices) != 1 ||
		keys.Devices[0].IdentityID == nil || *keys.Devices[0].IdentityID != env.identityID {
		t.Fatalf("enrolled keys = %+v, %v", keys, err)
	}
	session := env.sessionRow(t, enrolled.Pair.SessionID)
	if session.IdentityID == nil || *session.IdentityID != env.identityID || session.ProviderSince == nil || !session.ProviderSince.Equal(vouched) {
		t.Fatalf("key session chain = identity %v since %v, want %d since %v", session.IdentityID, session.ProviderSince, env.identityID, vouched)
	}

	// The provider can't re-check, and last vouched past the refresh
	// lifetime: the key is refused as a refresh of that chain would be.
	env.checker.respond = answer(pluginv1.CheckAccountStatus_CHECK_ACCOUNT_STATUS_UNSUPPORTED, "")
	env.makeDue(t)
	setVouched(time.Now().Add(-recheckRefreshExpiry - time.Hour))
	if _, err := env.signIn.SignIn(ctx, env.request(t, message{purpose: appkeys.PurposeSignIn, signer: device})); !errors.Is(err, ErrProviderSignInRequired) {
		t.Fatalf("key sign-in past the provider's age = %v", err)
	}
	// Signing in through the provider again moves the anchor; the key
	// works again without enrolling anew. The provider still can't
	// re-check, so the session ends the refresh lifetime after the anchor,
	// not after the sign-in: with the anchor ten days back the two differ by
	// ten days.
	again := time.Now().Add(-10 * 24 * time.Hour).Truncate(time.Second)
	setVouched(again)
	result, err := env.signIn.SignIn(ctx, env.request(t, message{purpose: appkeys.PurposeSignIn, signer: device}))
	if err != nil {
		t.Fatalf("key sign-in after the provider vouched again = %v", err)
	}
	if expires, want := env.sessionRow(t, result.Pair.SessionID).ExpiresAt, again.Add(recheckRefreshExpiry); expires.Sub(want).Abs() > time.Second {
		t.Fatalf("key session expires %v, want the provider's limit %v", expires, want)
	}
}

// Becoming an admin revokes the account's app keys with its API keys, and
// ends the sessions they opened: a key the account enrolled from a session,
// and one another app enrolled through a grant. Regression: nothing pinned
// that the revocation ignores how a key was enrolled, so a filter on the
// key's kind would let another app's key outlive the promotion.
func TestPromotionRevokesAppKeysDB(t *testing.T) {
	env := newKeyEnv(t, "keypromote")
	ctx := t.Context()
	for _, tc := range []struct {
		name string
		// key enrolls an app key on user and answers it with the session
		// it opened.
		key func(t *testing.T, user *models.User) (testKey, *KeySignInResult)
	}{
		{name: "session", key: func(t *testing.T, user *models.User) (testKey, *KeySignInResult) {
			_, device, enrolled := env.enroll(t, user)
			return device, enrolled
		}},
		{name: "grant", key: func(t *testing.T, user *models.User) (testKey, *KeySignInResult) {
			person, _, _ := env.enroll(t, user)
			app := newTestKey(t)
			redeemed, err := env.redeem(t, app, env.grantEnvelope(t, person, user.ID, app, nil))
			if err != nil {
				t.Fatalf("redeem: %v", err)
			}
			var via string
			if err := env.pool.QueryRow(ctx, `SELECT enrolled_via FROM auth_device_keys WHERE id = $1`, redeemed.DeviceID).Scan(&via); err != nil || via != models.AppKeyEnrolledGrant {
				t.Fatalf("the redeemed key was enrolled via %q (%v)", via, err)
			}
			return app, redeemed
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			user := env.localAccount(t, "keypromote-"+tc.name, models.RoleUser)
			device, enrolled := tc.key(t, user)
			admin := models.RoleAdmin
			if err := NewUserRepository(env.pool).Update(ctx, user.ID, models.UpdateUserInput{Role: &admin}); err != nil {
				t.Fatal(err)
			}
			if !env.keyRevoked(t, enrolled.DeviceID) {
				t.Fatal("the promoted account's key is not revoked")
			}
			if env.sessionLive(t, enrolled.Pair.SessionID, user.ID) {
				t.Fatal("the promoted account's key session is still live")
			}
			if _, err := env.signIn.SignIn(ctx, env.request(t, message{purpose: appkeys.PurposeSignIn, signer: device})); !errors.Is(err, ErrKeySignatureInvalid) {
				t.Fatalf("a key from before the promotion = %v", err)
			}
		})
	}
}

// enrollFromProvider enrolls keys for the env's provider account from a
// session opened through its identity.
func (e *keyEnv) enrollFromProvider(t *testing.T) (testKey, *KeySignInResult) {
	t.Helper()
	person, device := newTestKey(t), newTestKey(t)
	claims := e.loginSession(t, e.user, models.SessionOpenedProvider, &e.identityID)
	result, err := e.signIn.Enroll(t.Context(), KeyEnrollRequest{
		KeyRequest: e.request(t, message{purpose: appkeys.PurposeEnroll, signer: person, device: &device}),
		PersonKey:  person.pub, Claims: claims,
	})
	if err != nil {
		t.Fatalf("enroll: %v", err)
	}
	return device, result
}

// keyRevoked reports whether the device key with id is revoked.
func (e *keyEnv) keyRevoked(t *testing.T, id string) bool {
	t.Helper()
	var revoked bool
	if err := e.pool.QueryRow(t.Context(), `SELECT revoked_at IS NOT NULL FROM auth_device_keys WHERE id = $1`, id).Scan(&revoked); err != nil {
		t.Fatal(err)
	}
	return revoked
}

// A provider refusing the person revokes the account's app keys with its
// API keys, and ends the sessions they opened.
func TestProviderRefusalRevokesAppKeysDB(t *testing.T) {
	env := newKeyEnv(t, "keyrefuse")
	ctx := t.Context()
	device, enrolled := env.enrollFromProvider(t)
	providerSession := env.loginSession(t, env.user, models.SessionOpenedProvider, &env.identityID)
	pair, err := env.svc.generateTokenPair(*providerSession)
	if err != nil {
		t.Fatal(err)
	}
	env.checker.respond = answer(pluginv1.CheckAccountStatus_CHECK_ACCOUNT_STATUS_DISABLED, "")
	env.makeDue(t)
	if _, err := env.svc.Refresh(ctx, pair.RefreshToken); !errors.Is(err, ErrSessionRevoked) {
		t.Fatalf("refresh after the refusal = %v", err)
	}
	if !env.keyRevoked(t, enrolled.DeviceID) || env.sessionLive(t, enrolled.Pair.SessionID, env.user.ID) {
		t.Fatal("the refused person's key or its session survived")
	}
	if _, err := env.signIn.SignIn(ctx, env.request(t, message{purpose: appkeys.PurposeSignIn, signer: device})); !errors.Is(err, ErrKeySignatureInvalid) {
		t.Fatalf("key sign-in after the refusal = %v", err)
	}
}

// otherIdentity links a second identity, on its own plugin installation, to
// the env's account and returns its ID and installation.
func (e *keyEnv) otherIdentity(t *testing.T, label string) (int64, int) {
	t.Helper()
	ctx := t.Context()
	var installation int
	if err := e.pool.QueryRow(ctx, `INSERT INTO plugin_installations (plugin_id, version, install_path, enabled, update_policy, kind)
		VALUES ($1, '0', '/nonexistent/key-identity-test', true, 'manual', 'plugin') RETURNING id`, label+"-"+e.suffix).Scan(&installation); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = e.pool.Exec(context.WithoutCancel(ctx), `DELETE FROM plugin_installations WHERE id = $1`, installation)
	})
	var identity int64
	if err := e.pool.QueryRow(ctx, `INSERT INTO plugin_auth_identities (plugin_installation_id, external_subject, user_id)
		VALUES ($1, $2, $3) RETURNING id`, installation, label+"|"+e.suffix, e.user.ID).Scan(&identity); err != nil {
		t.Fatal(err)
	}
	return identity, installation
}

// listedKeys reports whether the account's key list shows its person key and
// the device key with id.
func (e *keyEnv) listedKeys(t *testing.T, id string) (person, device bool) {
	t.Helper()
	keys, err := e.signIn.ListOwnKeys(t.Context(), e.loginSession(t, e.user, models.SessionOpenedPassword, nil))
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range keys.Devices {
		device = device || key.ID == id
	}
	return keys.Person != nil, device
}

// After its provider is uninstalled, a key bound to it is dead: the key
// list leaves it out at once, and its next use revokes it and answers
// signature_invalid, which tells the device to enroll again. The same holds
// for a key whose identity number names another account's identity. The
// session the key opened survives with its identity cleared: it is then a
// provider session whose identity is gone, which refresh ends at the
// provider age limit, as any such session.
func TestKeysOfAGoneIdentityAreDeadDB(t *testing.T) {
	env := newKeyEnv(t, "keydead")
	ctx := t.Context()
	person, device := newTestKey(t), newTestKey(t)
	claims := env.loginSession(t, env.user, models.SessionOpenedProvider, &env.identityID)
	enrolled, err := env.signIn.Enroll(ctx, KeyEnrollRequest{
		KeyRequest: env.request(t, message{purpose: appkeys.PurposeEnroll, signer: person, device: &device}),
		PersonKey:  person.pub, Claims: claims,
	})
	if err != nil {
		t.Fatal(err)
	}
	if hasPerson, hasDevice := env.listedKeys(t, enrolled.DeviceID); !hasPerson || !hasDevice {
		t.Fatalf("before the uninstall: person %v, device %v listed", hasPerson, hasDevice)
	}
	if _, err := env.pool.Exec(ctx, `DELETE FROM plugin_installations WHERE id = $1`, env.installationID); err != nil {
		t.Fatal(err)
	}
	if hasPerson, hasDevice := env.listedKeys(t, enrolled.DeviceID); hasPerson || hasDevice {
		t.Fatalf("after the uninstall: person %v, device %v listed", hasPerson, hasDevice)
	}
	if _, err := env.signIn.SignIn(ctx, env.request(t, message{purpose: appkeys.PurposeSignIn, signer: device})); !errors.Is(err, ErrKeySignatureInvalid) {
		t.Fatalf("sign-in with the dead key = %v", err)
	}
	if !env.keyRevoked(t, enrolled.DeviceID) {
		t.Fatal("the dead device key was not revoked at its use")
	}
	newDevice := newTestKey(t)
	if _, err := env.signIn.Introduce(ctx, env.request(t, message{purpose: appkeys.PurposeIntroduce, signer: person, device: &newDevice})); !errors.Is(err, ErrKeySignatureInvalid) {
		t.Fatalf("introduce with the dead person key = %v", err)
	}
	var personRevoked bool
	if err := env.pool.QueryRow(ctx, `SELECT revoked_at IS NOT NULL FROM auth_person_keys WHERE user_id = $1`, env.user.ID).Scan(&personRevoked); err != nil || !personRevoked {
		t.Fatalf("person key revoked = %v, %v", personRevoked, err)
	}
	// The key's session was opened before the uninstall. Revoking the key at
	// its use ended it; before that, it had only lost its identity.
	session := env.sessionRow(t, enrolled.Pair.SessionID)
	if session.IdentityID != nil || session.ProviderSince == nil {
		t.Fatalf("key session after the uninstall = identity %v since %v", session.IdentityID, session.ProviderSince)
	}

	// A key whose identity number is another account's identity is not
	// bound to that identity: it is a key whose identity is gone.
	stranger := env.localAccount(t, "keydead-stranger", models.RoleUser)
	foreign, installation := env.otherIdentity(t, "keydead-foreign")
	if _, err := env.pool.Exec(ctx, `UPDATE plugin_auth_identities SET user_id = $2 WHERE id = $1 AND plugin_installation_id = $3`,
		foreign, stranger.ID, installation); err != nil {
		t.Fatal(err)
	}
	misbound := newTestKey(t)
	key, err := env.signIn.keys.InsertDeviceKey(ctx, NewDeviceKey{UserID: env.user.ID, PublicKey: misbound.pub,
		Kind: models.DeviceKeyKindDevice, Name: "Misbound", EnrolledVia: models.AppKeyEnrolledSession, IdentityID: &foreign})
	if err != nil {
		t.Fatal(err)
	}
	if _, device := env.listedKeys(t, key.ID); device {
		t.Fatal("a key bound to another account's identity is listed")
	}
	if _, err := env.signIn.SignIn(ctx, env.request(t, message{purpose: appkeys.PurposeSignIn, signer: misbound})); !errors.Is(err, ErrKeySignatureInvalid) {
		t.Fatalf("sign-in with a key bound to another account's identity = %v", err)
	}
	if !env.keyRevoked(t, key.ID) {
		t.Fatal("the misbound key was not revoked")
	}
}

// Unlinking an identity revokes the keys bound to it and ends their sessions
// at once; a key of the same account bound to another identity, and one not
// bound to any, are untouched.
func TestUnlinkRevokesItsKeysDB(t *testing.T) {
	env := newKeyEnv(t, "keyunlink")
	ctx := t.Context()
	_, bound := env.enrollFromProvider(t)
	otherID, _ := env.otherIdentity(t, "keyunlink-other")
	elsewhere, err := env.signIn.keys.InsertDeviceKey(ctx, NewDeviceKey{UserID: env.user.ID, PublicKey: newTestKey(t).pub,
		Kind: models.DeviceKeyKindDevice, Name: "Elsewhere", EnrolledVia: models.AppKeyEnrolledSession, IdentityID: &otherID})
	if err != nil {
		t.Fatal(err)
	}
	unbound, err := env.signIn.keys.InsertDeviceKey(ctx, NewDeviceKey{UserID: env.user.ID, PublicKey: newTestKey(t).pub,
		Kind: models.DeviceKeyKindDevice, Name: "Unbound", EnrolledVia: models.AppKeyEnrolledSession})
	if err != nil {
		t.Fatal(err)
	}
	// The account keeps its password, so unlinking isn't refused as its
	// last way in.
	if _, err := env.pool.Exec(ctx, `UPDATE users SET local_password_login_enabled = true WHERE id = $1`, env.user.ID); err != nil {
		t.Fatal(err)
	}
	if err := NewIdentityService(env.pool).UnlinkOwn(ctx, env.user.ID, env.identityID); err != nil {
		t.Fatalf("unlink: %v", err)
	}
	if !env.keyRevoked(t, bound.DeviceID) || env.sessionLive(t, bound.Pair.SessionID, env.user.ID) {
		t.Fatal("the unlinked identity's key or its session survived")
	}
	if env.keyRevoked(t, elsewhere.ID) || env.keyRevoked(t, unbound.ID) {
		t.Fatal("unlinking revoked a key not bound to that identity")
	}
}

// Linking a provider to an account brings the keys it enrolled from a
// password session under the provider: the next key session carries the
// identity and its last vouched time, and is refused once the provider can't
// re-check and vouched too long ago. Without it such a key would open
// sessions no provider ever checks.
func TestLinkingBindsAppKeysDB(t *testing.T) {
	env := newKeyEnv(t, "keylink")
	t.Cleanup(saveSettings(t, env.pool, config.AuthRefreshTokenExpirySettingKey))
	ctx := t.Context()
	if _, err := env.pool.Exec(ctx, `DELETE FROM server_settings WHERE key = $1`, config.AuthRefreshTokenExpirySettingKey); err != nil {
		t.Fatal(err)
	}
	user := env.localAccount(t, "keylink-user", models.RoleUser)
	_, device, _ := env.enroll(t, user)
	_, identityID, err := env.resolver.Resolve(ctx, ResolveInput{InstallationID: env.installationID, Identity: env.identity("keylink-identity"), LinkingUserID: user.ID})
	if err != nil {
		t.Fatalf("link: %v", err)
	}
	var vouched time.Time
	if err := env.pool.QueryRow(ctx, `SELECT COALESCE(last_authenticated_at, linked_at) FROM plugin_auth_identities WHERE id = $1`, identityID).Scan(&vouched); err != nil {
		t.Fatal(err)
	}
	result, err := env.signIn.SignIn(ctx, env.request(t, message{purpose: appkeys.PurposeSignIn, signer: device}))
	if err != nil {
		t.Fatalf("key sign-in after linking = %v", err)
	}
	session := env.sessionRow(t, result.Pair.SessionID)
	if session.IdentityID == nil || *session.IdentityID != identityID || session.ProviderSince == nil || !session.ProviderSince.Equal(vouched) {
		t.Fatalf("key session after linking = identity %v since %v, want %d since %v", session.IdentityID, session.ProviderSince, identityID, vouched)
	}
	env.checker.respond = answer(pluginv1.CheckAccountStatus_CHECK_ACCOUNT_STATUS_UNSUPPORTED, "")
	if _, err := env.pool.Exec(ctx, `UPDATE plugin_auth_identities SET last_checked_at = NOW() - INTERVAL '13 hours',
		last_authenticated_at = NOW() - $2::interval WHERE id = $1`, identityID, (recheckRefreshExpiry + time.Hour).String()); err != nil {
		t.Fatal(err)
	}
	if _, err := env.signIn.SignIn(ctx, env.request(t, message{purpose: appkeys.PurposeSignIn, signer: device})); !errors.Is(err, ErrProviderSignInRequired) {
		t.Fatalf("key sign-in past the provider's age after linking = %v", err)
	}
}
