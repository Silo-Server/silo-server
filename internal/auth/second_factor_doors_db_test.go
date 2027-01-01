package auth

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/appkeys"
	"github.com/Silo-Server/silo-server/internal/auditmutation"
	"github.com/Silo-Server/silo-server/internal/clientip"
	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/secret"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

// doorsEnv is a server with app keys and device sign-in, whose accounts can
// turn two-step sign-in on.
type doorsEnv struct {
	*keyEnv
	steps   *secondFactorEnv
	users   *UserRepository
	devices *DeviceLoginService
	dropped []string // "user/kept session" per call of the sign-out hook
}

func newDoorsEnv(t *testing.T) *doorsEnv {
	t.Helper()
	base := newKeyEnv(t, "doors")
	cipher, err := secret.New([]byte("second-factor-test-secret-0123456789ab"))
	if err != nil {
		t.Fatal(err)
	}
	env := &doorsEnv{keyEnv: base, users: NewUserRepository(base.pool)}
	env.steps = &secondFactorEnv{externalSignInEnv: base.externalSignInEnv, svc: base.svc, now: time.Now()}
	env.steps.factors = NewSecondFactors(base.svc, cipher)
	env.steps.factors.now = func() time.Time { return env.steps.now }
	env.svc.SetSecondFactors(env.steps.factors)
	env.svc.OnSessionsRevoked(func(_ context.Context, userID int, kept string) {
		env.dropped = append(env.dropped, kept)
	})
	env.devices = NewDeviceLoginService(env.pool, env.users, env.jwt, NewSessionRepository(env.pool), pgstore.NewPostgresProvider(env.pool), nil)
	return env
}

// begin starts an authenticator setup in the session.
func (e *doorsEnv) begin(t *testing.T, claims *Claims) (authenticator, TOTPConfirmation) {
	t.Helper()
	setup, err := e.steps.factors.BeginTOTP(t.Context(), SecondFactorChange{Claims: claims, Password: localTestPassword})
	if err != nil {
		t.Fatal(err)
	}
	app := authenticator{env: e.steps, secret: setup.Secret}
	return app, TOTPConfirmation{EnrollmentID: setup.ID, Code: app.code(t, 0)}
}

// enrollIn turns two-step sign-in on from the session.
func (e *doorsEnv) enrollIn(t *testing.T, claims *Claims) authenticator {
	t.Helper()
	app, confirmation := e.begin(t, claims)
	if _, err := e.steps.factors.ConfirmTOTP(t.Context(), claims, ActingProfile{}, confirmation); err != nil {
		t.Fatal(err)
	}
	return app
}

func (e *doorsEnv) ageStep(t *testing.T, claims *Claims, age time.Duration) {
	t.Helper()
	e.exec(t, `UPDATE auth_sessions SET second_factor_at = now() - make_interval(secs => $2) WHERE id = $1`, claims.SessionID, age.Seconds())
}

func (e *doorsEnv) count(t *testing.T, sql string, args ...any) (n int) {
	t.Helper()
	if err := e.pool.QueryRow(t.Context(), sql, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// ownerAccount makes a break-glass administrator the server's Owner, so
// every guarded action is one it may do.
func (e *doorsEnv) ownerAccount(t *testing.T, label string) *models.User {
	t.Helper()
	user := e.localAccount(t, label, models.RoleAdmin)
	e.exec(t, `UPDATE users SET is_owner = false WHERE is_owner`)
	e.exec(t, `UPDATE users SET is_owner = true, break_glass = true WHERE id = $1`, user.ID)
	return user
}

// Every action that hands out or changes access asks an account with
// two-step sign-in for a second step proved in this session within ten
// minutes, and leaves any other account as it was.
func TestFreshSecondFactorGuardsActionsDB(t *testing.T) {
	env := newDoorsEnv(t)
	env.setSettingRestored(t, config.AuthUserAPIKeysSettingKey, "true")
	keys, identities := NewAPIKeyRepository(env.pool), NewIdentityService(env.pool)
	password := "another long password"
	glass := false
	allow := func(*models.User, pgx.Tx) (bool, error) { return false, nil }

	for _, action := range []struct {
		name string
		// prepare sets the case up before anyone enrolls and returns the
		// action.
		prepare func(t *testing.T, actor, other *models.User, claims *Claims) func(ctx context.Context) error
	}{
		{"create an API key", func(_ *testing.T, actor, _ *models.User, _ *Claims) func(context.Context) error {
			return func(ctx context.Context) error {
				_, err := keys.Create(ctx, actor.ID, "k", nil)
				return err
			}
		}},
		{"create a personal API key", func(_ *testing.T, actor, _ *models.User, _ *Claims) func(context.Context) error {
			return func(ctx context.Context) error {
				_, err := keys.CreatePersonal(ctx, actor.ID, APIKeyActingProfile{}, "", "k", []string{"watch:read"})
				return err
			}
		}},
		{"create another account's API key", func(_ *testing.T, actor, other *models.User, _ *Claims) func(context.Context) error {
			return func(ctx context.Context) error {
				_, err := keys.CreateAsActor(ctx, actor.ID, other.ID, "k", nil)
				return err
			}
		}},
		{"start linking a sign-in", func(_ *testing.T, actor, _ *models.User, _ *Claims) func(context.Context) error {
			return func(ctx context.Context) error {
				_, err := env.svc.CheckIdentityLinking(ctx, actor.ID)
				return err
			}
		}},
		{"link a directory sign-in", func(_ *testing.T, actor, _ *models.User, _ *Claims) func(context.Context) error {
			return func(ctx context.Context) error {
				_, _, err := env.resolver.Resolve(ctx, ResolveInput{InstallationID: env.installationID, Identity: env.identity("link-" + actor.Username), LinkingUserID: actor.ID})
				return err
			}
		}},
		{"unlink a sign-in", func(t *testing.T, actor, _ *models.User, claims *Claims) func(context.Context) error {
			identity := env.identity("own-" + actor.Username)
			if _, _, err := env.resolver.Resolve(WithClaims(t.Context(), claims), ResolveInput{
				InstallationID: env.installationID, Identity: identity, LinkingUserID: actor.ID,
			}); err != nil {
				t.Fatal(err)
			}
			id := env.identityRow(t, identity.Subject).ID
			return func(ctx context.Context) error { return identities.UnlinkOwn(ctx, actor.ID, id) }
		}},
		{"link another account's sign-in", func(_ *testing.T, actor, other *models.User, _ *Claims) func(context.Context) error {
			return func(ctx context.Context) error {
				_, err := identities.AdminLink(ctx, AdminLinkInput{UserID: other.ID, InstallationID: env.installationID, Identity: env.identity("admin-" + other.Username), ActorID: actor.ID})
				return err
			}
		}},
		{"unlink another account's sign-in", func(t *testing.T, actor, other *models.User, _ *Claims) func(context.Context) error {
			identity := env.identity("theirs-" + other.Username)
			if _, err := env.resolve(t, identity, false, other.ID); err != nil {
				t.Fatal(err)
			}
			id := env.identityRow(t, identity.Subject).ID
			return func(ctx context.Context) error { return identities.AdminUnlink(ctx, other.ID, id, actor.ID, false) }
		}},
		{"approve a device sign-in", func(t *testing.T, actor, _ *models.User, _ *Claims) func(context.Context) error {
			start, err := env.devices.Start(t.Context(), DeviceLoginStartInput{DeviceName: env.name("tv"), ClientPurpose: DeviceLoginPurposeLogin})
			if err != nil {
				t.Fatal(err)
			}
			return func(ctx context.Context) error {
				return env.devices.Approve(ctx, DeviceLoginLookupInput{UserCode: start.UserCode}, actor.ID, false)
			}
		}},
		{"approve a device sign-in in advance", func(t *testing.T, actor, _ *models.User, _ *Claims) func(context.Context) error {
			_, binding := preapprovalSecret(t)
			return func(ctx context.Context) error {
				_, err := env.devices.Preapprove(ctx, DevicePreapprovalInput{DeviceName: env.name("tv"), DevicePlatform: "tvos", Binding: binding}, actor.ID)
				return err
			}
		}},
		{"enroll app keys", func(t *testing.T, _, _ *models.User, _ *Claims) func(context.Context) error {
			person, device := newTestKey(t), newTestKey(t)
			return func(ctx context.Context) error {
				_, err := env.signIn.Enroll(ctx, KeyEnrollRequest{
					KeyRequest: env.request(t, message{purpose: appkeys.PurposeEnroll, signer: person, device: &device}),
					PersonKey:  person.pub, Claims: requestClaims(ctx),
				})
				return err
			}
		}},
		{"replace the person key", func(t *testing.T, actor, _ *models.User, _ *Claims) func(context.Context) error {
			env.personKey(t, actor)
			next := newTestKey(t).pub
			return func(ctx context.Context) error {
				return env.signIn.ReplacePersonKey(ctx, requestClaims(ctx), next, ActingProfile{})
			}
		}},
		{"bind a passkey", func(t *testing.T, actor, _ *models.User, _ *Claims) func(context.Context) error {
			key := newTestKey(t).pub
			binding := appkeys.PasskeyBinding{PersonKeyID: env.personKey(t, actor).KeyID(), Tag: newTestKey(t).pub.String(), Key: &key}
			return func(ctx context.Context) error {
				return env.signIn.PutPasskeyApproval(ctx, requestClaims(ctx), binding, ActingProfile{})
			}
		}},
		{"make an app code", func(_ *testing.T, _, _ *models.User, claims *Claims) func(context.Context) error {
			return func(ctx context.Context) error {
				_, err := env.signIn.IssueSessionAppCode(ctx, claims, ActingProfile{})
				return err
			}
		}},
		{"transfer ownership", func(t *testing.T, actor, _ *models.User, _ *Claims) func(context.Context) error {
			next := env.localAccount(t, "next-"+actor.Username, models.RoleAdmin)
			return func(ctx context.Context) error {
				_, err := env.users.TransferOwnership(ctx, actor.ID, next.ID)
				return err
			}
		}},
		{"view as user", func(_ *testing.T, actor, other *models.User, _ *Claims) func(context.Context) error {
			return func(ctx context.Context) error {
				_, _, _, err := env.svc.StartImpersonation(ctx, actor.ID, other.ID, "admin", "")
				return err
			}
		}},
		{"set another account's password", func(_ *testing.T, _, other *models.User, _ *Claims) func(context.Context) error {
			return func(ctx context.Context) error {
				_, err := env.users.MutateAdminAccount(ctx, other.ID, -1, &models.UpdateUserInput{Password: &password}, allow)
				return err
			}
		}},
		{"change another account's email address", func(_ *testing.T, _, other *models.User, _ *Claims) func(context.Context) error {
			email := "moved-" + other.Email
			return func(ctx context.Context) error {
				_, err := env.users.MutateAdminAccount(ctx, other.ID, -1, &models.UpdateUserInput{Email: &email}, allow)
				return err
			}
		}},
		{"change a break-glass flag", func(t *testing.T, _, other *models.User, _ *Claims) func(context.Context) error {
			env.exec(t, `UPDATE users SET role = 'admin', break_glass = true, access_group_id = NULL, permissions = '{}' WHERE id = $1`, other.ID)
			return func(ctx context.Context) error {
				_, err := env.users.MutateAdminAccount(ctx, other.ID, -1, &models.UpdateUserInput{BreakGlass: &glass}, allow)
				return err
			}
		}},
		{"make a sign-in link", func(_ *testing.T, actor, other *models.User, _ *Claims) func(context.Context) error {
			return func(ctx context.Context) error {
				_, err := env.signIn.IssueSignInLink(ctx, SignInLinkIssue{UserID: other.ID, IssuedBy: actor.ID, Delivery: "link"})
				return err
			}
		}},
		{"reset another account's two-step sign-in", func(t *testing.T, actor, other *models.User, _ *Claims) func(context.Context) error {
			env.enrollIn(t, env.loginSession(t, other, models.SessionOpenedPassword, nil))
			return func(ctx context.Context) error {
				return env.steps.factors.Reset(ctx, SecondFactorReset{ActorID: actor.ID, UserID: other.ID})
			}
		}},
	} {
		t.Run(action.name, func(t *testing.T) {
			for _, state := range []string{"not enrolled", "stale", "fresh", "API key", "no claims"} {
				label := uuid.NewString()[:8]
				actor := env.ownerAccount(t, "actor-"+label)
				other := env.localAccount(t, "other-"+label, models.RoleUser)
				claims := env.loginSession(t, actor, models.SessionOpenedPassword, nil)
				var app authenticator
				if state != "not enrolled" {
					app = env.enrollIn(t, claims)
				}
				run := action.prepare(t, actor, other, claims)
				ctx := WithClaims(t.Context(), claims)
				switch state {
				case "not enrolled":
					if err := run(ctx); err != nil {
						t.Fatalf("an account without two-step sign-in: %v", err)
					}
				case "fresh":
					env.ageStep(t, claims, SecondFactorFreshness-5*time.Second)
					if err := run(ctx); err != nil {
						t.Fatalf("within ten minutes: %v", err)
					}
				case "stale":
					env.ageStep(t, claims, SecondFactorFreshness)
					stale, ok := errors.AsType[*FreshSecondFactorRequiredError](run(ctx))
					if !ok || len(stale.Methods) != 2 {
						t.Fatalf("at ten minutes: %+v, want the fresh-step refusal", stale)
					}
					verified, err := env.steps.factors.Verify(t.Context(), claims, SecondFactorAnswer{SecondFactorTOTP, app.next(t)})
					if err != nil || verified.FreshUntil.Sub(verified.At) != SecondFactorFreshness {
						t.Fatalf("verify = %+v, %v", verified, err)
					}
					if err := run(ctx); err != nil {
						t.Fatalf("after the step: %v", err)
					}
				case "API key":
					if action.name == "make an app code" {
						*claims = Claims{UserID: actor.ID, Role: actor.Role, TokenType: TokenTypeAPIKey}
					}
					if err := run(WithClaims(t.Context(), &Claims{UserID: actor.ID, Role: actor.Role, TokenType: TokenTypeAPIKey})); err == nil {
						t.Fatal("an API key of an enrolled account passed")
					}
				case "no claims":
					// Audiobookshelf names the actor and has no Silo session.
					if action.name == "create another account's API key" {
						wantErr(t, run(t.Context()), ErrSecondFactorSessionRequired)
					}
				}
			}
		})
	}
}

// personKey gives the account a person key, as an earlier enrollment left it.
func (e *doorsEnv) personKey(t *testing.T, user *models.User) appkeys.PublicKey {
	t.Helper()
	key := newTestKey(t).pub
	if _, err := NewAppKeyRepository(e.pool).InsertPersonKey(t.Context(), NewPersonKey{
		UserID: user.ID, PublicKey: key, EnrolledVia: models.AppKeyEnrolledSession,
	}); err != nil {
		t.Fatal(err)
	}
	return key
}

// Without a fresh step, an enrolled administrator still retires a passkey,
// changes their own email address, and edits another account whose email
// address stays the same. A request that also moves that address changes
// nothing at all.
func TestStaleSecondFactorAllowsOtherChangesDB(t *testing.T) {
	env := newDoorsEnv(t)
	actor := env.ownerAccount(t, "stale-actor")
	other := env.localAccount(t, "stale-other", models.RoleUser)
	claims := env.loginSession(t, actor, models.SessionOpenedPassword, nil)
	env.enrollIn(t, claims)
	env.ageStep(t, claims, SecondFactorFreshness)
	ctx := WithClaims(t.Context(), claims)

	if err := env.signIn.PutPasskeyApproval(ctx, claims, appkeys.PasskeyBinding{
		PersonKeyID: env.personKey(t, actor).KeyID(), Tag: newTestKey(t).pub.String(),
	}, ActingProfile{}); err != nil {
		t.Errorf("retiring a passkey: %v", err)
	}
	update := func(user *models.User, input models.UpdateUserInput) error {
		_, err := env.users.MutateAdminAccount(ctx, user.ID, -1, &input, func(*models.User, pgx.Tx) (bool, error) { return false, nil })
		return err
	}
	own, moved, name := "own-"+actor.Email, "moved-"+other.Email, "renamed-"+other.Username
	if err := update(actor, models.UpdateUserInput{Email: &own}); err != nil {
		t.Errorf("changing the own address: %v", err)
	}
	if _, stale := errors.AsType[*FreshSecondFactorRequiredError](update(other, models.UpdateUserInput{Email: &moved, Username: &name})); !stale {
		t.Error("moving another account's address was not refused")
	}
	if n := env.count(t, `SELECT count(*) FROM users WHERE id = $1 AND email = $2 AND username = $3`, other.ID, other.Email, other.Username); n != 1 {
		t.Error("a refused update changed the account")
	}
	if err := update(other, models.UpdateUserInput{Email: &other.Email, Username: &name}); err != nil {
		t.Errorf("an update that keeps the address: %v", err)
	}
}

// A second step is proved in the account's own login session only, a wrong
// code counts against the account, and a code works once.
func TestVerifySecondFactorDB(t *testing.T) {
	env := newDoorsEnv(t)
	ctx := t.Context()
	user := env.localAccount(t, "verify", models.RoleUser)
	claims := env.loginSession(t, user, models.SessionOpenedPassword, nil)
	verify := func(claims *Claims, code string) error {
		_, err := env.steps.factors.Verify(ctx, claims, SecondFactorAnswer{SecondFactorTOTP, code})
		return err
	}
	wantErr(t, verify(claims, "123456"), ErrSecondFactorNotEnrolled)
	app := env.enrollIn(t, claims)

	wantErr(t, verify(claims, app.wrong(t)), ErrSecondFactorCodeInvalid)
	wantErr(t, verify(claims, "not a code"), ErrSecondFactorCodeInvalid)
	if n := env.count(t, `SELECT failures FROM auth_second_factor_attempts WHERE user_id = $1 AND lane = 'code'`, user.ID); n != 1 {
		t.Fatalf("%d wrong codes counted, want 1", n)
	}
	code := app.next(t)
	if err := verify(claims, code); err != nil {
		t.Fatal(err)
	}
	wantErr(t, verify(claims, code), ErrSecondFactorCodeInvalid)

	admin := env.localAccount(t, "verify-admin", models.RoleAdmin)
	acting := *claims
	acting.ImpersonatorUserID = &admin.ID
	wantErr(t, verify(&acting, app.next(t)), ErrSessionNotAllowed)
	wantErr(t, verify(&Claims{UserID: user.ID, TokenType: TokenTypeAPIKey}, app.next(t)), ErrSessionNotAllowed)
	env.exec(t, `UPDATE auth_sessions SET revoked_at = now() WHERE id = $1`, claims.SessionID)
	wantErr(t, verify(claims, app.next(t)), ErrSessionRevoked)
}

// Turning two-step sign-in on ends every other way into the account at once,
// keeps the session that did it, and tells every server.
func TestEnrollmentEndsOtherSignInsDB(t *testing.T) {
	env := newDoorsEnv(t)
	ctx := t.Context()
	user := env.localAccount(t, "ends", models.RoleUser)
	admin := env.localAccount(t, "ends-admin", models.RoleAdmin)

	person, device, _ := env.enroll(t, user)
	other := env.loginSession(t, user, models.SessionOpenedPassword, nil)
	acting, _, _, err := env.svc.StartImpersonation(ctx, admin.ID, user.ID, "admin", "")
	if err != nil {
		t.Fatal(err)
	}
	// Approved on another device and not collected; approved in advance.
	start, err := env.devices.Start(ctx, DeviceLoginStartInput{DeviceName: env.name("tv"), ClientPurpose: DeviceLoginPurposeLogin})
	if err != nil {
		t.Fatal(err)
	}
	if err := env.devices.Approve(WithClaims(ctx, other), DeviceLoginLookupInput{UserCode: start.UserCode}, user.ID, false); err != nil {
		t.Fatal(err)
	}
	deviceSecret, binding := preapprovalSecret(t)
	current := env.loginSession(t, user, models.SessionOpenedPassword, nil)
	ahead, err := env.devices.Preapprove(WithClaims(ctx, current), DevicePreapprovalInput{DeviceName: env.name("tv2"), DevicePlatform: "tvos", Binding: binding}, user.ID)
	if err != nil {
		t.Fatal(err)
	}
	link := env.issueLink(t, user)
	if _, err := env.signIn.IssueSessionAppCode(ctx, current, ActingProfile{}); err != nil {
		t.Fatal(err)
	}
	env.exec(t, `INSERT INTO password_reset_tokens (user_id, token_hash, password_fingerprint, expires_at) VALUES ($1, $2, 'x', now() + interval '1 hour')`, user.ID, uuid.NewString())
	env.exec(t, `INSERT INTO abs_sessions (user_id, token_hash, device_id) VALUES ($1, $2, 'phone')`, user.ID, uuid.NewString())
	env.exec(t, `INSERT INTO jellycompat_sessions (token, username, account_username, profile_id, profile_name, pseudo_user_id, streamapp_user_id,
			streamapp_access_token, streamapp_refresh_token, streamapp_token_expiry, expires_at)
		VALUES ($2, 'u', 'u', '', '', gen_random_uuid(), $1, '', '', now(), now() + interval '1 day')`, user.ID, uuid.NewString())
	keys := NewAPIKeyRepository(env.pool)
	kept, err := keys.Create(ctx, user.ID, "kept", nil)
	if err != nil {
		t.Fatal(err)
	}
	doomed, err := keys.Create(ctx, user.ID, "doomed", nil)
	if err != nil {
		t.Fatal(err)
	}
	foreign, err := keys.Create(ctx, admin.ID, "foreign", nil)
	if err != nil {
		t.Fatal(err)
	}

	app, confirmation := env.begin(t, current)
	env.dropped = nil

	// One key that is not the account's: nothing at all happens.
	confirmation.RevokeAPIKeys = []int64{doomed.ID, foreign.ID}
	_, err = env.steps.factors.ConfirmTOTP(ctx, current, ActingProfile{}, confirmation)
	wantErr(t, err, ErrAPIKeyNotFound)
	if !env.sessionLive(t, other.SessionID, user.ID) || env.count(t, `SELECT count(*) FROM api_keys WHERE user_id = $1`, user.ID) != 2 ||
		env.count(t, `SELECT count(*) FROM auth_second_factor_accounts WHERE user_id = $1 AND enrolled`, user.ID) != 0 || len(env.dropped) != 0 {
		t.Fatal("a refused confirmation changed the account")
	}

	confirmation.RevokeAPIKeys = []int64{doomed.ID, doomed.ID}
	confirmed, err := env.steps.factors.ConfirmTOTP(ctx, current, ActingProfile{}, confirmation)
	if err != nil || !confirmed.SignInsEnded || len(confirmed.RecoveryCodes) != recoveryCodeCount {
		t.Fatalf("confirm = %+v, %v", confirmed, err)
	}
	if !env.sessionLive(t, current.SessionID, user.ID) {
		t.Fatal("the session that turned it on ended")
	}
	if env.sessionLive(t, other.SessionID, user.ID) || env.sessionLive(t, acting.SessionID, user.ID) {
		t.Fatal("another session lives on")
	}
	for name, query := range map[string]string{
		"login sessions":       `SELECT count(*) - 1 FROM auth_sessions WHERE user_id = $1 AND revoked_at IS NULL`,
		"Audiobookshelf":       `SELECT count(*) FROM abs_sessions WHERE user_id = $1 AND revoked_at IS NULL`,
		"Jellyfin":             `SELECT count(*) FROM jellycompat_sessions WHERE streamapp_user_id = $1`,
		"password reset links": `SELECT count(*) FROM password_reset_tokens WHERE user_id = $1`,
		"app codes":            `SELECT count(*) FROM auth_app_codes WHERE user_id = $1`,
		"person keys":          `SELECT count(*) FROM auth_person_keys WHERE user_id = $1 AND revoked_at IS NULL`,
		"device keys":          `SELECT count(*) FROM auth_device_keys WHERE user_id = $1 AND revoked_at IS NULL`,
	} {
		if n := env.count(t, query, user.ID); n != 0 {
			t.Errorf("%s: %d left", name, n)
		}
	}
	if poll, err := env.devices.Poll(ctx, start.DeviceCode, ""); err == nil && poll.TokenPair != nil {
		t.Error("the approved device collected a session")
	}
	if poll, err := env.devices.Poll(ctx, ahead.DeviceCode, deviceSecret); err == nil && poll.TokenPair != nil {
		t.Error("the device approved in advance collected a session")
	}
	if _, err := env.signIn.RedeemSignInLink(ctx, link.Token, true); !errors.Is(err, ErrSignInLinkInvalid) {
		t.Errorf("the old sign-in link: %v", err)
	}
	if _, err := env.signIn.SignIn(ctx, env.request(t, message{purpose: appkeys.PurposeSignIn, signer: device})); err == nil {
		t.Error("the old app key opened a session")
	}
	_ = person
	if _, err := keys.GetByKey(ctx, kept.Key); err != nil {
		t.Errorf("the kept API key: %v", err)
	}
	if n := env.count(t, `SELECT count(*) FROM api_keys WHERE id = $1`, doomed.ID); n != 0 {
		t.Error("the chosen API key still exists")
	}
	if len(env.dropped) != 1 || env.dropped[0] != current.SessionID {
		t.Errorf("sign-out hook = %v, want once, keeping the current session", env.dropped)
	}

	// Replacing the app ends nothing.
	later := env.steps.session(t, user)
	setup, err := env.steps.factors.BeginTOTP(ctx, SecondFactorChange{Claims: current, Password: localTestPassword, Answer: &SecondFactorAnswer{SecondFactorTOTP, app.next(t)}})
	if err != nil {
		t.Fatal(err)
	}
	replacement := authenticator{env: env.steps, secret: setup.Secret}
	confirmed, err = env.steps.factors.ConfirmTOTP(ctx, current, ActingProfile{}, TOTPConfirmation{EnrollmentID: setup.ID, Code: replacement.code(t, 0)})
	if err != nil || confirmed.SignInsEnded || !env.sessionLive(t, later.SessionID, user.ID) {
		t.Fatalf("replacing the app = %+v, %v", confirmed, err)
	}
}

// One confirmation sent twice at once turns it on once, with one set of
// recovery codes, and keeps the session.
func TestConcurrentEnrollmentDB(t *testing.T) {
	env := newDoorsEnv(t)
	user := env.localAccount(t, "race", models.RoleUser)
	claims := env.loginSession(t, user, models.SessionOpenedPassword, nil)
	_, confirmation := env.begin(t, claims)
	var (
		wg      sync.WaitGroup
		results [2]error
		got     [2]ConfirmedTOTP
	)
	for i := range results {
		wg.Go(func() {
			got[i], results[i] = env.steps.factors.ConfirmTOTP(t.Context(), claims, ActingProfile{}, confirmation)
		})
	}
	wg.Wait()
	if (results[0] == nil) == (results[1] == nil) || got[0].SignInsEnded == got[1].SignInsEnded {
		t.Fatalf("results %v, want one success", results)
	}
	if !env.sessionLive(t, claims.SessionID, user.ID) {
		t.Fatal("the confirming session ended")
	}
	if n := env.count(t, `SELECT count(*) FROM auth_recovery_codes WHERE user_id = $1`, user.ID); n != recoveryCodeCount {
		t.Fatalf("%d recovery codes, want one set", n)
	}
}

// A failure at the last write leaves no half: the account is not enrolled
// and its other sign-ins go on.
func TestEnrollmentIsOneTransactionDB(t *testing.T) {
	env := newDoorsEnv(t)
	user := env.localAccount(t, "atomic", models.RoleUser)
	other := env.loginSession(t, user, models.SessionOpenedPassword, nil)
	current := env.loginSession(t, user, models.SessionOpenedPassword, nil)
	_, confirmation := env.begin(t, current)
	env.exec(t, `ALTER TABLE auth_recovery_codes ADD CONSTRAINT test_no_codes CHECK (user_id <> `+strconv.Itoa(user.ID)+`) NOT VALID`)
	t.Cleanup(func() {
		_, _ = env.pool.Exec(context.Background(), `ALTER TABLE auth_recovery_codes DROP CONSTRAINT test_no_codes`)
	})
	if _, err := env.steps.factors.ConfirmTOTP(t.Context(), current, ActingProfile{}, confirmation); err == nil {
		t.Fatal("the confirmation succeeded without recovery codes")
	}
	if !env.sessionLive(t, other.SessionID, user.ID) || len(env.dropped) != 0 ||
		env.count(t, `SELECT count(*) FROM auth_second_factors WHERE user_id = $1 AND confirmed_at IS NOT NULL`, user.ID) != 0 {
		t.Fatal("a failed confirmation changed the account")
	}
}

// Who may reset whose two-step sign-in, and what a reset leaves behind.
func TestResetSecondFactorDB(t *testing.T) {
	env := newDoorsEnv(t)
	ctx := t.Context()
	owner := env.ownerAccount(t, "reset-owner")
	admin := env.localAccount(t, "reset-admin", models.RoleAdmin)
	user := env.localAccount(t, "reset-user", models.RoleUser)
	plain := env.localAccount(t, "reset-plain", models.RoleUser)
	ownerClaims := env.loginSession(t, owner, models.SessionOpenedPassword, nil)
	env.enrollIn(t, ownerClaims)
	env.enrollIn(t, env.loginSession(t, admin, models.SessionOpenedPassword, nil))
	userClaims := env.loginSession(t, user, models.SessionOpenedPassword, nil)
	app := env.enrollIn(t, userClaims)
	second := env.localAccount(t, "reset-second-admin", models.RoleAdmin)
	reset := func(actor, target int, scoped bool) error {
		return env.steps.factors.Reset(ctx, SecondFactorReset{ActorID: actor, UserID: target, ScopedKey: scoped})
	}
	wantErr(t, reset(second.ID, owner.ID, false), ErrOwnerProtected)
	wantErr(t, reset(second.ID, admin.ID, false), ErrAdminProtected)
	wantErr(t, reset(owner.ID, owner.ID, false), ErrSecondFactorResetSelf)
	wantErr(t, reset(second.ID, second.ID, false), ErrSecondFactorResetSelf)
	wantErr(t, reset(user.ID, plain.ID, false), ErrAdminProtected)
	wantErr(t, reset(second.ID, plain.ID, false), ErrSecondFactorNotEnrolled)
	wantErr(t, reset(second.ID, 1<<30, false), ErrNotFound)
	ownerCtx := WithClaims(ctx, ownerClaims)
	wantErr(t, env.steps.factors.Reset(ownerCtx, SecondFactorReset{ActorID: owner.ID, UserID: admin.ID, ScopedKey: true}), ErrScopedKeyAdminCredentials)
	if n := env.count(t, `SELECT count(*) FROM auth_second_factor_accounts WHERE enrolled AND user_id = ANY($1)`, []int{owner.ID, admin.ID, user.ID}); n != 3 {
		t.Fatalf("a refused reset turned something off: %d enrolled", n)
	}

	// Locked out by wrong codes, the person is let back in.
	for range 3 {
		_, _ = env.steps.factors.Verify(ctx, userClaims, SecondFactorAnswer{SecondFactorTOTP, app.wrong(t)})
	}
	env.dropped = nil
	auditCtx := auditmutation.SetLogContext(clientip.SetContext(ctx, "192.0.2.10"), &auditmutation.LogContext{
		Request: httptest.NewRequest(http.MethodPost, "/api/v2/admin/users/1/second-factor/reset", nil), UserID: &second.ID, Started: time.Now()})
	if err := env.steps.factors.Reset(auditCtx, SecondFactorReset{ActorID: second.ID, UserID: user.ID}); err != nil {
		t.Fatal(err)
	}
	if env.sessionLive(t, userClaims.SessionID, user.ID) || len(env.dropped) != 1 || env.dropped[0] != "" {
		t.Fatalf("the account stays signed in, hook %v", env.dropped)
	}
	for _, table := range []string{"auth_second_factors", "auth_recovery_codes", "auth_sign_in_challenges", "auth_second_factor_attempts"} {
		if n := env.count(t, `SELECT count(*) FROM `+table+` WHERE user_id = $1`, user.ID); n != 0 {
			t.Errorf("%s: %d rows left", table, n)
		}
	}
	if _, err := env.steps.login(t, user.Username, localTestPassword); err != nil {
		t.Fatalf("the password alone after the reset: %v", err)
	}

	// The command line resets anybody, the Owner too.
	if got, err := env.users.ResetSecondFactors(ctx, " "+owner.Email+" "); err != nil || got.ID != owner.ID {
		t.Fatalf("command line reset = %+v, %v", got, err)
	}
	if env.sessionLive(t, ownerClaims.SessionID, owner.ID) {
		t.Error("the Owner stays signed in")
	}
	if got, err := env.users.ResetSecondFactors(ctx, plain.Username); !errors.Is(err, ErrSecondFactorNotEnrolled) || got == nil {
		t.Fatalf("an account without it = %+v, %v", got, err)
	}
	if _, err := env.users.ResetSecondFactors(ctx, "nobody-"+env.suffix); !IsNotFound(err) {
		t.Fatalf("nobody = %v", err)
	}
	if n := env.count(t, `SELECT count(*) FROM activity_log WHERE action = 'user.second_factor_reset' AND target_id = ANY($1)`,
		[]string{strconv.Itoa(user.ID), strconv.Itoa(owner.ID)}); n != 2 {
		t.Errorf("%d resets audited, want 2", n)
	}
	if n := env.count(t, `SELECT COALESCE(max(status_code), 0) FROM activity_log WHERE action = 'user.second_factor_reset' AND target_id = $1`,
		strconv.Itoa(user.ID)); n != http.StatusOK {
		t.Errorf("the reset is audited with status %d, want the 200 it answers", n)
	}
}

// The ways around the password that never ask for the second step: a matching
// provider email, a sign-in link's app code, and the compatibility password.
func TestSecondFactorClosesSideDoorsDB(t *testing.T) {
	env := newDoorsEnv(t)
	ctx := t.Context()
	env.setSettingRestored(t, config.AuthEmailAutoMatchSettingKey, "true")
	yes := true
	for _, enrolled := range []bool{false, true} {
		name := map[bool]string{false: "plain", true: "enrolled"}[enrolled]
		t.Run(name, func(t *testing.T) {
			account := func(label string) *models.User {
				user := env.localAccount(t, name+"-"+label, models.RoleUser)
				if enrolled {
					env.enrollIn(t, env.loginSession(t, user, models.SessionOpenedPassword, nil))
				}
				return user
			}
			matched := account("match")
			identity := env.identity("idp-" + name)
			identity.Email, identity.EmailVerified = matched.Email, &yes
			got, err := env.resolve(t, identity, true, 0)
			if enrolled {
				wantErr(t, err, ErrEmailInUse)
			} else if err != nil || got.ID != matched.ID {
				t.Fatalf("email match = %+v, %v", got, err)
			}

			linked := account("link")
			issued, err := env.signIn.IssueSignInLink(ctx, SignInLinkIssue{UserID: linked.ID, IssuedBy: env.localAccount(t, name+"-admin", models.RoleAdmin).ID, Delivery: "link"})
			if err != nil {
				t.Fatal(err)
			}
			redeemed, err := env.signIn.RedeemSignInLink(ctx, issued.Token, true)
			if err != nil || redeemed.SetPasswordToken == "" || (redeemed.AppCode == nil) != enrolled || (redeemed.NoCode == NoCodeSecondFactor) != enrolled {
				t.Fatalf("redeem = %+v, %v", redeemed, err)
			}
			// The link sets a password; it opens nothing.
			if _, err := env.signIn.SetPasswordWithSignInLink(ctx, redeemed.SetPasswordToken, "a brand new password"); err != nil {
				t.Fatal(err)
			}
			_, err = env.steps.login(t, linked.Username, "a brand new password")
			if _, asked := errors.AsType[*SecondFactorRequiredError](err); asked != enrolled {
				t.Fatalf("sign-in after the link = %v", err)
			}

			compat, err := env.svc.PasswordSignInFor(ctx, account("compat").ID)
			if err != nil || (compat != PasswordSignIn{}) == enrolled {
				t.Fatalf("compatibility password = %+v, %v", compat, err)
			}
		})
	}
}
