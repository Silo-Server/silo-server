package auth

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/clientip"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/secret"
)

const wrongRecoveryCode = "AAAA-AAAA-AAAA-AAAA"

// challengeFrom signs in with the password from the address ctx carries.
func (e *secondFactorEnv) challengeFrom(ctx context.Context, t *testing.T, user *models.User, password string) string {
	t.Helper()
	_, _, err := e.svc.LoginWithSecondFactor(ctx, "", user.Username, password, "browser", "")
	required, ok := errors.AsType[*SecondFactorRequiredError](err)
	if !ok || required.Challenge == "" {
		t.Fatalf("sign-in = %v, want a challenge", err)
	}
	return required.Challenge
}

// Whoever learned the password can use up every wrong answer and open any
// number of sign-ins. The account's people still get in from an address they
// signed in from, in a session they have and with a recovery code. Neither
// that nor a changed password gives the attacker more attempts.
func TestSecondFactorGuessingLeavesTheOwnerInDB(t *testing.T) {
	env := newSecondFactorEnv(t)
	user := env.localAccount(t, "guessed", models.RoleUser)
	session, app, recovery := env.enroll(t, user, localTestPassword)
	home := clientip.SetContext(t.Context(), "192.0.2.10")
	attacker := clientip.SetContext(t.Context(), "198.51.100.7")
	if _, err := env.complete(home, env.challengeFrom(home, t, user, localTestPassword), SecondFactorTOTP, app.next(t)); err != nil {
		t.Fatal(err)
	}

	waiting := env.challengeFrom(home, t, user, localTestPassword)
	for _, guess := range []SecondFactorAnswer{{SecondFactorTOTP, app.wrong(t)}, {SecondFactorRecoveryCode, wrongRecoveryCode}} {
		for range 3 {
			challenge := env.challengeFrom(attacker, t, user, localTestPassword)
			for range secondFactorChallengeAnswers {
				_, _ = env.complete(attacker, challenge, guess.Method, guess.Code)
			}
		}
	}
	refused := func(password string, method SecondFactorMethod, code string) {
		t.Helper()
		_, err := env.complete(attacker, env.challengeFrom(attacker, t, user, password), method, code)
		throttled, ok := errors.AsType[*SecondFactorThrottledError](err)
		if !ok || throttled.RetryAfter <= 50*time.Minute || throttled.RetryAfter > time.Hour {
			t.Fatalf("attacker, %s: %v, want a refusal for the rest of the hour", method, err)
		}
	}

	if _, err := env.complete(home, waiting, SecondFactorTOTP, app.next(t)); err != nil {
		t.Errorf("a sign-in open at a known address: %v", err)
	}
	if _, err := env.complete(home, env.challengeFrom(home, t, user, localTestPassword), SecondFactorRecoveryCode, recovery[0]); err != nil {
		t.Errorf("a recovery code at a known address: %v", err)
	}
	if _, err := env.factors.Verify(t.Context(), session, SecondFactorAnswer{SecondFactorTOTP, app.next(t)}); err != nil {
		t.Errorf("in a session: %v", err)
	}
	refused(localTestPassword, SecondFactorTOTP, app.next(t))
	refused(localTestPassword, SecondFactorRecoveryCode, recovery[1])

	const changed = "margin fossil quench hollow"
	if err := env.svc.ChangePassword(home, user.ID, session.SessionID, localTestPassword, changed, false); err != nil {
		t.Fatal(err)
	}
	refused(changed, SecondFactorTOTP, app.next(t))

	// An address counts for 30 days.
	env.exec(t, `UPDATE auth_second_factor_addresses SET last_used_at = now() - interval '31 days' WHERE user_id = $1`, user.ID)
	_, err := env.complete(home, env.challengeFrom(home, t, user, changed), SecondFactorTOTP, app.next(t))
	if _, ok := errors.AsType[*SecondFactorThrottledError](err); !ok {
		t.Fatalf("after 31 days: %v, want the shared allowance", err)
	}
}

// An IPv6 client changes its address within its network's /64, so the whole
// /64 is known once a second step succeeded in it. An IPv4 address is known
// alone.
func TestKnownAddressCoversTheIPv6NetworkDB(t *testing.T) {
	env := newSecondFactorEnv(t)
	user := env.localAccount(t, "moving", models.RoleUser)
	_, app, _ := env.enroll(t, user, localTestPassword)
	from := func(address, code string) error {
		ctx := clientip.SetContext(t.Context(), address)
		_, err := env.complete(ctx, env.challengeFrom(ctx, t, user, localTestPassword), SecondFactorTOTP, code)
		return err
	}
	for _, address := range []string{"2001:db8:1:2:aaaa::1", "192.0.2.10"} {
		if err := from(address, app.next(t)); err != nil {
			t.Fatal(err)
		}
	}
	for range secondFactorBudgets[SecondFactorTOTP].failures {
		wantErr(t, from("198.51.100.7", app.wrong(t)), ErrSecondFactorCodeInvalid)
	}
	for _, tc := range []struct {
		address string
		known   bool
	}{
		{"2001:db8:1:2:bbbb::2", true},
		{"2001:db8:1:3:aaaa::1", false},
		{"192.0.2.10", true},
		{"192.0.2.11", false},
	} {
		err := from(tc.address, app.next(t))
		if _, throttled := errors.AsType[*SecondFactorThrottledError](err); throttled == tc.known || (tc.known && err != nil) {
			t.Errorf("%s: %v, want known = %v", tc.address, err, tc.known)
		}
	}
}

// The person who signs in with their last recovery code has nothing left to
// prove a change with. That sign-in's own step lets them set up a new app for
// ten minutes.
func TestLastRecoveryCodeSetsUpANewAppDB(t *testing.T) {
	env := newSecondFactorEnv(t)
	user := env.localAccount(t, "last-code", models.RoleUser)
	_, _, recovery := env.enroll(t, user, localTestPassword)
	var pair *TokenPair
	for _, code := range recovery {
		var err error
		if pair, err = env.complete(t.Context(), env.challenge(t, user.Username, localTestPassword), SecondFactorRecoveryCode, code); err != nil {
			t.Fatal(err)
		}
	}
	claims := &Claims{UserID: user.ID, SessionID: pair.SessionID, TokenType: TokenTypeAccess}
	begin := func() (TOTPEnrollment, error) {
		return env.factors.BeginTOTP(t.Context(), SecondFactorChange{Claims: claims, Password: localTestPassword})
	}
	setup, err := begin()
	if err != nil {
		t.Fatalf("right after the sign-in: %v", err)
	}
	app := authenticator{env: env, secret: setup.Secret}
	if _, err := env.factors.ConfirmTOTP(t.Context(), claims, ActingProfile{}, TOTPConfirmation{EnrollmentID: setup.ID, Code: app.code(t, 0)}); err != nil {
		t.Fatal(err)
	}
	if codes, err := env.factors.RegenerateRecoveryCodes(t.Context(), SecondFactorChange{Claims: claims, Password: localTestPassword}); err != nil || len(codes) != recoveryCodeCount {
		t.Fatalf("new recovery codes = %d, %v", len(codes), err)
	}
	_, err = env.factors.BeginTOTP(t.Context(), SecondFactorChange{Claims: claims, Password: "wrong"})
	wantErr(t, err, ErrCurrentPasswordInvalid)
	env.exec(t, `UPDATE auth_sessions SET second_factor_at = now() - make_interval(secs => $2) WHERE id = $1`, claims.SessionID, SecondFactorFreshness.Seconds())
	if _, err := begin(); !errors.Is(err, ErrSecondFactorRequired) {
		t.Fatalf("after ten minutes: %v, want the second factor", err)
	}
}

// An account that moved to a sign-in provider and lost its password sign-in
// still turns two-step sign-in off, with its second factor alone. Where a
// password signs in it stays required.
func TestRemoveSecondFactorWithoutPasswordSignInDB(t *testing.T) {
	env := newSecondFactorEnv(t)
	user := env.localAccount(t, "moved", models.RoleUser)
	claims, app, _ := env.enroll(t, user, localTestPassword)
	remove := func(code string) error {
		return env.factors.RemoveTOTP(t.Context(), SecondFactorChange{Claims: claims, Answer: &SecondFactorAnswer{SecondFactorTOTP, code}})
	}
	if err := remove(app.next(t)); err == nil {
		t.Fatal("removed without the password that signs the account in")
	}
	env.exec(t, `UPDATE users SET local_password_login_enabled = false WHERE id = $1`, user.ID)
	wantErr(t, remove(app.wrong(t)), ErrSecondFactorCodeInvalid)
	if err := remove(app.next(t)); err != nil {
		t.Fatalf("without a password sign-in: %v", err)
	}
}

// After the server's encryption key was replaced no authenticator code can
// match. The app is not offered, and a recovery code still signs in.
func TestUnreadableSecondFactorSecretDB(t *testing.T) {
	env := newSecondFactorEnv(t)
	user := env.localAccount(t, "rekeyed", models.RoleUser)
	_, app, recovery := env.enroll(t, user, localTestPassword)
	other, err := secret.New([]byte("another-second-factor-secret-0123456789"))
	if err != nil {
		t.Fatal(err)
	}
	env.factors.cipher = other
	_, err = env.login(t, user.Username, localTestPassword)
	required, ok := errors.AsType[*SecondFactorRequiredError](err)
	if !ok {
		t.Fatalf("sign-in = %v, want a challenge", err)
	}
	if !slices.Equal(required.Methods, []SecondFactorMethod{SecondFactorRecoveryCode}) {
		t.Errorf("methods = %v, want recovery codes only", required.Methods)
	}
	if _, err = env.complete(t.Context(), required.Challenge, SecondFactorTOTP, app.next(t)); !errors.Is(err, ErrSecondFactorCodeInvalid) {
		t.Errorf("an authenticator code: %v, want a wrong code", err)
	}
	if _, err := env.complete(t.Context(), required.Challenge, SecondFactorRecoveryCode, strings.ToLower(recovery[0])); err != nil {
		t.Fatalf("recovery code: %v", err)
	}
}

// An app that can ask for the second step is not told to update when the
// account has none that works: updating would not help.
func TestSignInWithoutAWorkingSecondFactorSaysSoDB(t *testing.T) {
	env := newSecondFactorEnv(t)
	user := env.localAccount(t, "none-left", models.RoleUser)
	if _, err := env.pool.Exec(t.Context(), `INSERT INTO auth_second_factor_accounts (user_id, enrolled) VALUES ($1, true)`, user.ID); err != nil {
		t.Fatal(err)
	}
	pair, err := env.login(t, user.Username, localTestPassword)
	if pair != nil || !errors.Is(err, ErrSecondFactorUnavailable) || errors.Is(err, ErrSecondFactorUnsupported) {
		t.Fatalf("sign-in = %v, %v; want %v, which does not blame the app", pair, err, ErrSecondFactorUnavailable)
	}
}

// Making an account an administrator hands out as much as any other guarded
// action.
func TestPromotionNeedsAFreshSecondFactorDB(t *testing.T) {
	env := newDoorsEnv(t)
	actor := env.ownerAccount(t, "promoter")
	member := env.localAccount(t, "promoted", models.RoleUser)
	claims := env.loginSession(t, actor, models.SessionOpenedPassword, nil)
	env.enrollIn(t, claims)
	role := models.RoleAdmin
	promote := func(claims *Claims) error {
		_, err := env.users.MutateAdminAccount(WithClaims(t.Context(), claims), member.ID, -1, &models.UpdateUserInput{Role: &role},
			func(*models.User, pgx.Tx) (bool, error) { return false, nil })
		return err
	}
	if err := promote(&Claims{UserID: actor.ID, Role: actor.Role, TokenType: TokenTypeAPIKey}); !errors.Is(err, ErrSecondFactorSessionRequired) {
		t.Errorf("an API key: %v, want a refusal", err)
	}
	env.ageStep(t, claims, SecondFactorFreshness)
	if _, stale := errors.AsType[*FreshSecondFactorRequiredError](promote(claims)); !stale {
		t.Error("a stale step promoted an account")
	}
	env.ageStep(t, claims, time.Minute)
	if err := promote(claims); err != nil {
		t.Errorf("a fresh step: %v", err)
	}
}

// The session an app gets from a browser session a provider opened keeps the
// time of the code given on the page.
func TestAppSignInRecordsTheStepOfAProviderSessionDB(t *testing.T) {
	rig := newAppSignInRig(t)
	username := rig.directoryPerson("app-provider")
	_, user, err := rig.svc.LoginWithSecondFactor(t.Context(), "", username, "dir-pass", "app", "")
	if err != nil {
		t.Fatal(err)
	}
	_, app, _ := rig.enroll(t, user, "dir-pass")
	pair, err := rig.svc.OpenOAuthSession(t.Context(), nil, OAuthCompletion{UserID: user.ID, IdentityID: rig.identityRow(t, rig.identity("app-provider").Subject).ID})
	if err != nil {
		t.Fatal(err)
	}
	claims := &Claims{UserID: user.ID, SessionID: pair.SessionID, TokenType: TokenTypeAccess}
	redirect, err := rig.page.Continue(t.Context(), rig.start(t, "https://silo.test", ""), claims, &SecondFactorAnswer{SecondFactorTOTP, app.next(t)}, "", "")
	if err != nil {
		t.Fatal(err)
	}
	done, err := rig.redeem(t.Context(), rig.code(t, redirect, "https://silo.test"))
	if err != nil {
		t.Fatal(err)
	}
	if evidence, stepped := rig.evidence(t, done.SessionID); evidence != string(EvidenceProvider) || !stepped {
		t.Fatalf("evidence = %s, second step recorded %v", evidence, stepped)
	}
	var current bool
	if err := rig.pool.QueryRow(t.Context(), `SELECT s.second_factor_generation IS NOT DISTINCT FROM a.generation FROM auth_sessions s
		JOIN auth_second_factor_accounts a ON a.user_id = s.user_id WHERE s.id = $1`, done.SessionID).Scan(&current); err != nil || !current {
		t.Fatalf("the factor generation the code was for is recorded: %v, %v", current, err)
	}
	ctx := WithClaims(t.Context(), &Claims{UserID: user.ID, SessionID: done.SessionID, TokenType: TokenTypeAccess})
	if err := requireFreshSecondFactor(ctx, rig.pool, user.ID); err != nil {
		t.Fatalf("right after the code: %v", err)
	}
}

// The page shows the server's name as it is; only the authenticator label
// cannot hold its colon.
func TestAppSignInPageShowsTheServerNameUnalteredDB(t *testing.T) {
	rig := newAppSignInRig(t)
	rig.svc.settings = brandedSettings{}
	page, err := rig.page.Page(t.Context(), rig.start(t, "https://silo.test", ""))
	if err != nil || page.ServerName != "Casa: Silo" {
		t.Fatalf("server name = %q, %v", page.ServerName, err)
	}
	user := rig.localAccount(t, "named", models.RoleUser)
	setup, err := rig.factors.BeginTOTP(t.Context(), SecondFactorChange{Claims: rig.session(t, user), Password: localTestPassword})
	if err != nil || strings.Contains(setup.URI, "Casa:") || strings.Contains(setup.URI, "Casa%3A") {
		t.Fatalf("authenticator label = %q, %v", setup.URI, err)
	}
}

type brandedSettings struct{}

func (brandedSettings) Get(_ context.Context, key string) (string, error) {
	if key == "branding.server_name" {
		return "Casa: Silo", nil
	}
	return "", nil
}
