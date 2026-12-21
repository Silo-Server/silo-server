package auth

import (
	"encoding/base64"
	"errors"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/Silo-Server/silo-server/internal/appkeys"
	"github.com/Silo-Server/silo-server/internal/appkeys/appkeystest"
	"github.com/Silo-Server/silo-server/internal/auditmutation"
	"github.com/Silo-Server/silo-server/internal/auditmutation/audittest"
	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/demomode"
	"github.com/Silo-Server/silo-server/internal/models"
)

// A passkey signs for one account, installation, challenge and one-time
// reply key. The usual person and device signatures still cover the proof.
func (e *keyEnv) approvalRequest(t *testing.T, account int, person, device, passkey testKey, tag string, purpose appkeys.Purpose) KeyRequest {
	t.Helper()
	challenge, reply := e.challenge(t), appkeystest.ReplyKey(t)
	encode := func(s string) string { return base64.RawURLEncoding.EncodeToString([]byte(s)) }
	input := strings.Join([]string{string(purpose), encode(keyTestServerID), encode(strconv.Itoa(account)),
		person.pub.KeyID(), device.pub.String(), challenge, reply}, ".")
	m := message{purpose: purpose, signer: device, fields: map[string]any{
		"challenge": challenge, "reply_key": reply,
		"passkey_approval": map[string]any{"tag": tag, "sig": passkey.sign(t, "admin.approve", input)},
	}}
	if purpose == appkeys.PurposeIntroduce {
		m.signer, m.device = person, &device
	}
	return e.request(t, m)
}

// The same sign-in can approve one new admin device or finish an earlier
// pending request. Never promote a denied device, a different request, or
// one with no live trust binding, even if its person key is correct.
func TestPasskeyApprovalDB(t *testing.T) {
	env := newKeyEnv(t, "passkey")
	ctx := t.Context()
	admin := env.localAccount(t, "passkey-admin", models.RoleAdmin)
	person, _, first := env.enroll(t, admin)
	own := &Claims{UserID: admin.ID, Role: admin.Role, SessionID: first.Pair.SessionID, TokenType: TokenTypeAccess}
	passkey := newTestKey(t)
	tag := newTestKey(t).pub.String()
	binding := appkeys.PasskeyBinding{PersonKeyID: person.pub.KeyID(), Tag: tag, Key: &passkey.pub}
	put := func(claims *Claims, b appkeys.PasskeyBinding) error {
		return env.signIn.PutPasskeyApproval(ctx, claims, b, ActingProfile{})
	}
	if err := put(own, binding); err != nil {
		t.Fatal(err)
	}
	other := newTestKey(t)
	introduce := func(device, signer testKey) KeyRequest {
		return env.approvalRequest(t, admin.ID, person, device, signer, tag, appkeys.PurposeIntroduce)
	}
	pending := newTestKey(t)
	untrusted, err := env.signIn.Introduce(ctx, introduce(pending, other))
	if err != nil || untrusted.Status != appkeys.ReplyApprovalRequired || untrusted.Pair != nil {
		t.Fatalf("unbound signer authorized: %v", err)
	}
	mismatch := env.approvalRequest(t, admin.ID+1, person, newTestKey(t), passkey, tag, appkeys.PurposeIntroduce)
	if _, err := env.signIn.Introduce(ctx, mismatch); appkeys.CodeOf(err) != appkeys.CodeFieldInvalid {
		t.Fatalf("mismatched proof: %v", err)
	}
	auditCtx := env.addedCtx(t, "/api/v2/auth/keys/introduce", nil)
	trusted := newTestKey(t)
	req := introduce(trusted, passkey)
	active, err := env.signIn.Introduce(auditCtx, req)
	if err != nil || active.Status != appkeys.ReplySignedIn || active.Pair == nil || !env.sessionLive(t, active.Pair.SessionID, admin.ID) {
		t.Fatalf("passkey did not open an administrator session: %v", err)
	}
	row := audittest.One(t, env.pool, auditmutation.ActionDeviceKeyIntroduced, auditmutation.TargetUser, strconv.Itoa(admin.ID))
	if audittest.Value(row.Change(t, "approval_method").After) != `"passkey"` {
		t.Fatal("missing approval method")
	}
	if _, err := env.signIn.Introduce(ctx, req); !errors.Is(err, ErrKeyChallengeInvalid) {
		t.Fatalf("replay: %v", err)
	}
	// A lost response may send a proof to an already active device.
	wrongProof := env.approvalRequest(t, admin.ID+1, person, trusted, passkey, tag, appkeys.PurposeSignIn)
	if _, err := env.signIn.SignIn(ctx, wrongProof); appkeys.CodeOf(err) != appkeys.CodeFieldInvalid {
		t.Fatalf("invalid approved-device proof: %v", err)
	}
	deniedID, denied := env.introduceWaiting(t, person)
	if err := env.signIn.DenyPendingKey(ctx, own, deniedID); err != nil {
		t.Fatal(err)
	}
	retry := func(device testKey) KeyRequest {
		return env.approvalRequest(t, admin.ID, person, device, passkey, tag, appkeys.PurposeSignIn)
	}
	if _, err := env.signIn.SignIn(ctx, retry(denied)); !errors.Is(err, ErrAppKeyDenied) {
		t.Fatalf("denied key with proof: %v", err)
	}
	expiredID, expired := env.introduceWaiting(t, person)
	env.exec(t, "UPDATE auth_device_keys SET created_at = now() - interval '25 hours' WHERE id = $1", expiredID)
	if _, err := env.signIn.SignIn(ctx, retry(expired)); !errors.Is(err, ErrAppKeyDenied) {
		t.Fatalf("expired key with proof: %v", err)
	}
	unrelated, _ := env.introduceWaiting(t, person)
	auditCtx = env.addedCtx(t, "/api/v2/auth/keys/sign-in", nil)
	result, err := env.signIn.SignIn(auditCtx, retry(pending))
	if err != nil || result.Pair == nil || result.DeviceID != untrusted.DeviceID {
		t.Fatalf("pending key did not activate: %v", err)
	}
	if keys := env.pendingIDs(t, own); len(keys) != 1 || keys[0] != unrelated {
		t.Fatalf("other pending requests changed: %v", keys)
	}
	audittest.One(t, env.pool, auditmutation.ActionDeviceKeyApproved, auditmutation.TargetUser, strconv.Itoa(admin.ID))
	removal := binding
	removal.Key = nil
	for range 2 {
		if err := put(own, removal); err != nil {
			t.Fatalf("removal or retry: %v", err)
		}
	}
	if err := put(own, binding); !errors.Is(err, ErrPasskeyBindingConflict) {
		t.Fatalf("retired tag was reused: %v", err)
	}
	revoked, err := env.signIn.Introduce(ctx, introduce(newTestKey(t), passkey))
	if err != nil || revoked.Pair != nil || revoked.Status != appkeys.ReplyApprovalRequired || !env.sessionLive(t, active.Pair.SessionID, admin.ID) {
		t.Fatalf("retiring a binding must affect only future approvals: %v", err)
	}
}

// A sign-in reads the binding before its provider check and again under the
// account lock. A passkey retired, or an administrator demoted, in between
// opens no session.
func TestPasskeyApprovalRecheckDB(t *testing.T) {
	for name, change := range map[string]string{
		"passkey retired": `UPDATE auth_person_keys SET passkey_approvals = jsonb_build_object($2::text, '') WHERE user_id = $1`,
		"account demoted": `UPDATE users SET role = 'user' WHERE id = $1 AND $2::text <> ''`,
	} {
		t.Run(name, func(t *testing.T) {
			env := newKeyEnv(t, "recheck")
			ctx := t.Context()
			admin := env.localAccount(t, "recheck-admin", models.RoleAdmin)
			person, _, first := env.enroll(t, admin)
			passkey, tag := newTestKey(t), newTestKey(t).pub.String()
			if err := env.signIn.PutPasskeyApproval(ctx, claimsOf(first), appkeys.PasskeyBinding{PersonKeyID: person.pub.KeyID(), Tag: tag, Key: &passkey.pub}, ActingProfile{}); err != nil {
				t.Fatal(err)
			}
			id, device := env.introduceWaiting(t, person)
			// Past the retry interval, so the answer is the approval's alone.
			env.exec(t, "UPDATE auth_device_keys SET last_attempt_at = now() - interval '1 minute' WHERE id = $1", id)
			req := env.approvalRequest(t, admin.ID, person, device, passkey, tag, appkeys.PurposeSignIn)

			hold, err := env.pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			var wg sync.WaitGroup
			defer wg.Wait()
			defer func() { _ = hold.Rollback(ctx) }()
			if _, err := lockUser(ctx, hold, admin.ID); err != nil {
				t.Fatal(err)
			}
			var result *KeySignInResult
			done := make(chan error, 1)
			wg.Go(func() {
				var err error
				result, err = env.signIn.SignIn(ctx, req)
				done <- err
			})
			waitForLockWaitersWhile(t, env.pool, 1, done)
			if _, err := hold.Exec(ctx, change, admin.ID, tag); err != nil {
				t.Fatal(err)
			}
			if err := hold.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			if err := <-done; err != nil || result.Status != appkeys.ReplyApprovalRequired || result.Pair != nil {
				t.Fatalf("sign-in after the change = %+v, %v; want it still waiting", result, err)
			}
		})
	}
}

// An existing main-profile session can add independent passkeys. A stale
// retry cannot replace another key or bring back a retired one.
func TestPasskeyBindingDB(t *testing.T) {
	env := newKeyEnv(t, "binding")
	ctx := t.Context()
	admin := env.localAccount(t, "binding-admin", models.RoleAdmin)
	person, _, _ := env.enroll(t, admin)
	own := env.loginSession(t, admin, models.SessionOpenedPassword, nil)
	passkey := newTestKey(t)
	binding := appkeys.PasskeyBinding{PersonKeyID: person.pub.KeyID(), Tag: newTestKey(t).pub.String(), Key: &passkey.pub}
	put := func(claims *Claims, b appkeys.PasskeyBinding) error {
		return env.signIn.PutPasskeyApproval(ctx, claims, b, ActingProfile{})
	}
	tv := env.loginSession(t, admin, models.SessionOpenedDeviceLogin, nil)
	if err := put(tv, binding); !errors.Is(err, ErrSessionNotAllowed) {
		t.Fatalf("TV set a binding: %v", err)
	}
	member := env.localAccount(t, "passkey-member", models.RoleUser)
	if err := put(env.loginSession(t, member, models.SessionOpenedPassword, nil), binding); !errors.Is(err, ErrApproverNotAdmin) {
		t.Fatalf("member set a binding: %v", err)
	}
	wrong := binding
	wrong.PersonKeyID = newTestKey(t).pub.KeyID()
	if err := put(own, wrong); !errors.Is(err, ErrPersonKeyConflict) {
		t.Fatalf("stale person key accepted: %v", err)
	}
	stale := env.loginSession(t, admin, models.SessionOpenedPassword, nil)
	env.exec(t, "UPDATE auth_sessions SET revoked_at = now() WHERE id = $1", stale.SessionID)
	if err := put(stale, binding); !errors.Is(err, ErrSessionRevoked) {
		t.Fatalf("revoked session: %v", err)
	}

	staleProfile, current := env.mainProfileWithChangedPIN(t, admin)
	if err := env.signIn.PutPasskeyApproval(ctx, own, binding, staleProfile); !errors.Is(err, ErrActingProfileChanged) {
		t.Fatalf("stale PIN changed binding: %v", err)
	}
	bind := func(b appkeys.PasskeyBinding) error {
		return env.signIn.PutPasskeyApproval(ctx, own, b, current)
	}
	// An identical retry changes nothing, so it records nothing.
	auditCtx := env.addedCtx(t, "/api/v2/auth/keys/passkey-approval", &admin.ID)
	for range 2 {
		if err := env.signIn.PutPasskeyApproval(auditCtx, own, binding, current); err != nil {
			t.Fatalf("binding or retry: %v", err)
		}
	}
	row := audittest.One(t, env.pool, auditmutation.ActionApprovalBindingChanged, auditmutation.TargetUser, strconv.Itoa(admin.ID))
	if audittest.Value(row.Change(t, "approval_enabled").After) != "true" {
		t.Fatal("binding not recorded as enabled")
	}
	row.AssertNoSecrets(t, binding.Tag, binding.Key.String())
	other := newTestKey(t)
	wrong = binding
	wrong.Key = &other.pub
	if err := bind(wrong); !errors.Is(err, ErrPasskeyBindingConflict) {
		t.Fatalf("replacement: %v", err)
	}
	late := binding
	late.Tag = newTestKey(t).pub.String()
	removed := late
	removed.Key = nil
	if err := bind(removed); err != nil {
		t.Fatal(err)
	}
	if err := bind(late); !errors.Is(err, ErrPasskeyBindingConflict) {
		t.Fatalf("retired tag accepted a delayed registration: %v", err)
	}
	for i := 1; i <= maxPasskeyBindings; i++ {
		approval := newTestKey(t)
		next := appkeys.PasskeyBinding{PersonKeyID: person.pub.KeyID(), Tag: newTestKey(t).pub.String(), Key: &approval.pub}
		err := bind(next)
		if i == maxPasskeyBindings {
			if !errors.Is(err, ErrPasskeyBindingLimit) {
				t.Fatalf("limit: %v", err)
			}
		} else if err != nil {
			t.Fatalf("adding passkey %d: %v", i+1, err)
		}
	}
	env.signIn = NewAppKeySignIn(env.pool, env.svc, ExistingAppKeysOnly)
	if err := bind(binding); !errors.Is(err, ErrAppKeySignInDisabled) {
		t.Fatalf("enrollment disabled: %v", err)
	}
	t.Cleanup(saveSettings(t, env.pool, config.AuthAppKeySignInSettingKey, demomode.SettingKey))
	env.setSetting(t, config.AuthAppKeySignInSettingKey, "false")
	binding.Key = nil
	if err := bind(binding); err != nil {
		t.Fatalf("retire while sign-in disabled: %v", err)
	}
	env.setSetting(t, demomode.SettingKey, demomode.OnValue)
	if err := bind(binding); !errors.Is(err, ErrAppKeySignInDisabled) {
		t.Fatalf("change in demo mode: %v", err)
	}
}
