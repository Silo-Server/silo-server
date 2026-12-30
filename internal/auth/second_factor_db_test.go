package auth

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/Silo-Server/silo-server/internal/auditmutation"
	"github.com/Silo-Server/silo-server/internal/clientip"
	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/secret"
)

const localTestPassword = "correct horse battery"

// secondFactorEnv is a server whose accounts can set up an authenticator,
// with an LDAP directory and a clock the test moves.
type secondFactorEnv struct {
	*externalSignInEnv
	svc       *Service
	factors   *SecondFactors
	directory *directoryPlugin
	now       time.Time
}

func newSecondFactorEnv(t *testing.T) *secondFactorEnv {
	t.Helper()
	base := newExternalSignInEnv(t)
	users, sessions := NewUserRepository(base.pool), NewSessionRepository(base.pool)
	env := &secondFactorEnv{externalSignInEnv: base, now: time.Now(),
		directory: &directoryPlugin{users: map[string]*pluginv1.AuthenticateResponse{}}}
	env.svc = NewService(NewLocalProvider(users, sessions), NewJWTService("synthetic-jwt-secret-synthetic-jwt-secret", time.Minute, time.Hour), sessions, users, nil, nil, nil)
	env.svc.SetSignInAttempts(newCountingSignInAttempts(3))
	provider := NewPluginProviderWithClientFactory(PluginProviderConfig{InstallationID: base.installationID, CapabilityID: "ldap", DisplayName: "Directory", AutoProvision: true},
		sessions, base.resolver, func(context.Context) (pluginAuthClient, error) { return env.directory, nil })
	env.svc.SetPluginProviderSource(staticProviderSource{{
		Info:     LoginProviderInfo{ID: PluginProviderID(base.installationID, "ldap"), Mode: ProviderModeCredentials, InstallationID: base.installationID},
		Provider: provider,
	}})
	cipher, err := secret.New([]byte("second-factor-test-secret-0123456789ab"))
	if err != nil {
		t.Fatal(err)
	}
	env.factors = NewSecondFactors(env.svc, cipher)
	env.factors.now = func() time.Time { return env.now }
	env.factors.enrollment = true
	env.svc.SetSecondFactors(env.factors)
	return env
}

// directoryPerson adds a person with the password "dir-pass" to the LDAP
// directory and returns their username.
func (e *secondFactorEnv) directoryPerson(label string) string {
	person := e.identity(label)
	e.directory.users[person.Username+"\x00dir-pass"] = &pluginv1.AuthenticateResponse{ExternalSubject: person.Subject,
		Issuer: "ldaps://ldap.example.test", Username: person.Username, Email: person.Email}
	return person.Username
}

func (e *secondFactorEnv) login(t *testing.T, username, password string) (*TokenPair, error) {
	t.Helper()
	pair, _, err := e.svc.LoginWithSecondFactor(t.Context(), "", username, password, "browser", "")
	return pair, err
}

// challenge signs in with the password and returns the challenge it answers.
func (e *secondFactorEnv) challenge(t *testing.T, username, password string) string {
	t.Helper()
	pair, err := e.login(t, username, password)
	required, ok := errors.AsType[*SecondFactorRequiredError](err)
	if !ok || pair != nil || required.Challenge == "" {
		t.Fatalf("sign-in = %v, %v; want a challenge", pair, err)
	}
	return required.Challenge
}

func (e *secondFactorEnv) complete(ctx context.Context, challenge string, method SecondFactorMethod, code string) (*TokenPair, error) {
	pair, _, err := e.factors.CompleteSignIn(ctx, SecondFactorSignIn{Challenge: challenge, Answer: SecondFactorAnswer{Method: method, Code: code}})
	return pair, err
}

// authenticator is the person's app.
type authenticator struct {
	env    *secondFactorEnv
	secret string
}

// next moves the clock to a code that was never used and returns it.
func (a authenticator) next(t *testing.T) string {
	t.Helper()
	a.env.now = a.env.now.Add(totpPeriodSeconds * time.Second)
	return a.code(t, 0)
}

func (a authenticator) code(t *testing.T, steps int64) string {
	t.Helper()
	key, err := totpEncoding.DecodeString(a.secret)
	if err != nil {
		t.Fatal(err)
	}
	return totpCode(key, a.env.now.Unix()/totpPeriodSeconds+steps)
}

// wrong returns a code none of the accepted steps has.
func (a authenticator) wrong(t *testing.T) string {
	t.Helper()
	for _, code := range []string{"000000", "111111", "222222", "333333"} {
		if code != a.code(t, -1) && code != a.code(t, 0) && code != a.code(t, 1) {
			return code
		}
	}
	t.Fatal("no wrong code")
	return ""
}

func (e *secondFactorEnv) session(t *testing.T, user *models.User) *Claims {
	t.Helper()
	pair, err := e.svc.openAccountSession(t.Context(), e.pool, user, proofOf(EvidenceAppKey), models.AuthSession{OpenedVia: models.SessionOpenedAppKey})
	if err != nil {
		t.Fatal(err)
	}
	return &Claims{UserID: user.ID, Role: user.Role, SessionID: pair.SessionID, TokenType: TokenTypeAccess}
}

func (e *secondFactorEnv) enroll(t *testing.T, user *models.User, password string) (*Claims, authenticator, []string) {
	t.Helper()
	claims := e.session(t, user)
	setup, err := e.factors.BeginTOTP(t.Context(), SecondFactorChange{Claims: claims, Password: password})
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	app := authenticator{env: e, secret: setup.Secret}
	confirmed, err := e.factors.ConfirmTOTP(t.Context(), claims, ActingProfile{}, TOTPConfirmation{EnrollmentID: setup.ID, Code: app.code(t, 0)})
	codes := confirmed.RecoveryCodes
	if err != nil || len(codes) != recoveryCodeCount || !confirmed.SignInsEnded {
		t.Fatalf("confirm = %d codes, sign-ins ended %v, %v", len(codes), confirmed.SignInsEnded, err)
	}
	return claims, app, codes
}

func (e *secondFactorEnv) evidence(t *testing.T, sessionID string) (evidence string, stepped bool) {
	t.Helper()
	if err := e.pool.QueryRow(t.Context(), `SELECT COALESCE(sign_in_evidence, ''), second_factor_at IS NOT NULL FROM auth_sessions WHERE id = $1`,
		sessionID).Scan(&evidence, &stepped); err != nil {
		t.Fatal(err)
	}
	return evidence, stepped
}

func (e *secondFactorEnv) sessions(t *testing.T, userID int) (n int) {
	t.Helper()
	if err := e.pool.QueryRow(t.Context(), `SELECT count(*) FROM auth_sessions WHERE user_id = $1`, userID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func wantErr(t *testing.T, err, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("err = %v, want %v", err, want)
	}
}

// Each password surface opens a session for an account without a second
// factor as before, asks an enrolled one for the step when the client can,
// and refuses it when the client cannot.
func TestSecondFactorGatesPasswordSignInsDB(t *testing.T) {
	env := newSecondFactorEnv(t)
	ctx := t.Context()
	local := env.localAccount(t, "local", models.RoleUser)
	owner := env.localAccount(t, "glass", models.RoleAdmin)
	if _, err := env.pool.Exec(ctx, `UPDATE users SET break_glass = true WHERE id = $1`, owner.ID); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name, username, password string
		plain, stepped           SignInEvidence
	}{
		{"local", local.Username, localTestPassword, EvidencePassword, EvidencePasswordSecondFactor},
		{"break-glass", owner.Username, localTestPassword, EvidencePassword, EvidencePasswordSecondFactor},
		{"directory", env.directoryPerson("ldap"), "dir-pass", EvidenceDirectoryPassword, EvidenceDirectoryPasswordSecondFactor},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pair, user, err := env.svc.LoginWithProvider(ctx, "", tc.username, tc.password, "app", "")
			if err != nil {
				t.Fatalf("before enrollment: %v", err)
			}
			if got, stepped := env.evidence(t, pair.SessionID); got != string(tc.plain) || stepped {
				t.Fatalf("evidence = %s, stepped %v", got, stepped)
			}
			if status, err := env.factors.Status(ctx, &Claims{UserID: user.ID}); err != nil || !status.HasPassword {
				t.Fatalf("status = %+v, %v, want a password to set up with", status, err)
			}
			_, app, _ := env.enroll(t, user, tc.password)
			before := env.sessions(t, user.ID)

			_, _, err = env.svc.LoginWithProvider(ctx, "", tc.username, tc.password, "app", "")
			wantErr(t, err, ErrLocalLoginDisabled)
			wantErr(t, err, ErrSecondFactorUnsupported)
			_, _, err = env.svc.CompatLogin(ctx, tc.username, tc.password, "jellyfin", "")
			wantErr(t, err, ErrSecondFactorUnsupported)
			if tc.plain == EvidencePassword {
				// What signup, an accepted invitation and a completed
				// password reset sign in with.
				_, _, err = env.svc.Login(ctx, tc.username, tc.password, "reset", "")
				wantErr(t, err, ErrSecondFactorUnsupported)
			}
			challenge := env.challenge(t, tc.username, tc.password)
			if got := env.sessions(t, user.ID); got != before {
				t.Fatalf("%d sessions opened without the second step", got-before)
			}
			pair, err = env.complete(ctx, challenge, SecondFactorTOTP, app.next(t))
			if err != nil {
				t.Fatalf("complete: %v", err)
			}
			if got, stepped := env.evidence(t, pair.SessionID); got != string(tc.stepped) || !stepped {
				t.Fatalf("evidence = %s, stepped %v", got, stepped)
			}
			_, err = env.complete(ctx, challenge, SecondFactorTOTP, app.next(t))
			wantErr(t, err, ErrSecondFactorChallengeInvalid)
		})
	}
}

// Sign-ins that use no password are not asked, and an enrolled account gets
// no session without one of them or the second step, whoever inserts it.
// TestSecondFactorStatusWithoutPasswordDB: an account that signs in with no
// password is not offered a setup BeginTOTP would refuse.
func TestSecondFactorStatusWithoutPasswordDB(t *testing.T) {
	env := newSecondFactorEnv(t)
	user := env.localAccount(t, "passwordless", models.RoleUser)
	if _, err := env.pool.Exec(t.Context(), `UPDATE users SET local_password_login_enabled = false WHERE id = $1`, user.ID); err != nil {
		t.Fatal(err)
	}
	if status, err := env.factors.Status(t.Context(), &Claims{UserID: user.ID}); err != nil || status.HasPassword {
		t.Fatalf("status = %+v, %v", status, err)
	}
	_, err := env.factors.BeginTOTP(t.Context(), SecondFactorChange{Claims: env.session(t, user), Password: localTestPassword})
	wantErr(t, err, ErrPasswordLoginDisabled)
}

func TestSecondFactorTriggerDB(t *testing.T) {
	env := newSecondFactorEnv(t)
	user := env.localAccount(t, "trigger", models.RoleUser)
	insert := func(evidence any) error {
		_, err := env.pool.Exec(t.Context(), `INSERT INTO auth_sessions (id, user_id, device_name, expires_at, sign_in_evidence, second_factor_at)
			VALUES ($1, $2, 'test', now() + interval '1 hour', $3::text, CASE WHEN $3::text LIKE '%second_factor' THEN now() END)`, uuid.NewString(), user.ID, evidence)
		return err
	}
	if err := insert(nil); err != nil {
		t.Fatalf("an account without a second factor: %v", err)
	}
	env.enroll(t, user, localTestPassword)
	for _, evidence := range []any{nil, "password", "directory_password"} {
		err := insert(evidence)
		if pgErr, ok := errors.AsType[*pgconn.PgError](err); !ok || pgErr.ConstraintName != "auth_sessions_second_factor_required" {
			t.Fatalf("evidence %v: %v, want the trigger's refusal", evidence, err)
		}
	}
	for _, evidence := range []SignInEvidence{EvidencePasswordSecondFactor, EvidenceDirectoryPasswordSecondFactor, EvidenceProvider,
		EvidenceNetwork, EvidenceAppKey, EvidenceDeviceLogin, EvidenceImpersonation, EvidenceDemo} {
		if err := insert(string(evidence)); err != nil {
			t.Fatalf("evidence %s: %v", evidence, err)
		}
	}
	for _, proof := range []SignInProof{{}, proofOf(EvidenceProvider), proofOf(EvidencePasswordSecondFactor), proofOf("made up")} {
		err := env.svc.sessions.createWithQuerier(t.Context(), env.pool, proof, models.AuthSession{UserID: user.ID, OpenedVia: models.SessionOpenedPassword})
		wantErr(t, err, errSignInProof)
	}
}

// An enrolled account still signs in without its password: through OIDC, a
// network identity, or an administrator acting as it.
func TestSecondFactorLeavesOtherSignInsAloneDB(t *testing.T) {
	env := newSecondFactorEnv(t)
	ctx := t.Context()
	username := env.directoryPerson("other-ways")
	_, user, err := env.svc.LoginWithSecondFactor(ctx, "", username, "dir-pass", "app", "")
	if err != nil {
		t.Fatal(err)
	}
	env.enroll(t, user, "dir-pass")
	identity := env.identityRow(t, env.identity("other-ways").Subject)
	admin := env.localAccount(t, "other-ways-admin", models.RoleAdmin)

	oauth, err := env.svc.OpenOAuthSession(ctx, nil, OAuthCompletion{UserID: user.ID, IdentityID: identity.ID})
	if err != nil {
		t.Fatalf("OIDC: %v", err)
	}
	network, err := env.svc.OpenIdentitySession(ctx, nil, IdentitySession{UserID: user.ID, IdentityID: identity.ID, Evidence: EvidenceNetwork})
	if err != nil {
		t.Fatalf("network: %v", err)
	}
	acting, _, _, err := env.svc.StartImpersonation(ctx, admin.ID, user.ID, "admin", "")
	if err != nil {
		t.Fatalf("impersonation: %v", err)
	}
	for sessionID, want := range map[string]SignInEvidence{
		oauth.SessionID: EvidenceProvider, network.SessionID: EvidenceNetwork, acting.SessionID: EvidenceImpersonation,
	} {
		if got, stepped := env.evidence(t, sessionID); got != string(want) || stepped {
			t.Fatalf("evidence = %s, stepped %v, want %s", got, stepped, want)
		}
	}
	_, err = env.svc.OpenIdentitySession(ctx, nil, IdentitySession{UserID: user.ID, IdentityID: identity.ID})
	wantErr(t, err, errSignInProof)
}

func TestSecondFactorCodesWorkOnceDB(t *testing.T) {
	env := newSecondFactorEnv(t)
	ctx := t.Context()
	user := env.localAccount(t, "once", models.RoleUser)
	_, app, recovery := env.enroll(t, user, localTestPassword)

	// The code that confirmed the app cannot sign in either.
	_, err := env.complete(ctx, env.challenge(t, user.Username, localTestPassword), SecondFactorTOTP, app.code(t, 0))
	wantErr(t, err, ErrSecondFactorCodeInvalid)

	atOnce := func(answers [2]SecondFactorAnswer, challenges [2]string, loser error) {
		t.Helper()
		var wg sync.WaitGroup
		results := make([]error, 2)
		for i := range answers {
			wg.Go(func() { _, results[i] = env.complete(ctx, challenges[i], answers[i].Method, answers[i].Code) })
		}
		wg.Wait()
		if (results[0] == nil) == (results[1] == nil) || !errors.Is(errors.Join(results...), loser) {
			t.Fatalf("results %v, want one session and one %v", results, loser)
		}
	}
	// Two sign-ins answered at once with one code: one session opens.
	for _, answer := range []SecondFactorAnswer{{SecondFactorTOTP, app.next(t)}, {SecondFactorRecoveryCode, strings.ToLower(recovery[0])}} {
		atOnce([2]SecondFactorAnswer{answer, answer},
			[2]string{env.challenge(t, user.Username, localTestPassword), env.challenge(t, user.Username, localTestPassword)}, ErrSecondFactorCodeInvalid)
	}
	// One sign-in answered at once with two good codes: one session opens.
	challenge := env.challenge(t, user.Username, localTestPassword)
	atOnce([2]SecondFactorAnswer{{SecondFactorTOTP, app.next(t)}, {SecondFactorRecoveryCode, recovery[1]}},
		[2]string{challenge, challenge}, ErrSecondFactorChallengeInvalid)
}

// Whatever let the password through is checked again before the answer.
func TestSecondFactorChallengeEndsWithTheAccountsStateDB(t *testing.T) {
	env := newSecondFactorEnv(t)
	ctx := t.Context()
	type changeFunc func(*testing.T, *models.User, *Claims, authenticator)
	exec := func(sql string) changeFunc {
		return func(t *testing.T, user *models.User, _ *Claims, _ authenticator) {
			t.Helper()
			if _, err := env.pool.Exec(ctx, sql, user.ID); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, tc := range []struct {
		name   string
		change changeFunc
		want   error
	}{
		{"password changed", func(t *testing.T, user *models.User, claims *Claims, _ authenticator) {
			if err := env.svc.ChangePassword(ctx, user.ID, claims.SessionID, localTestPassword, "margin fossil quench hollow", false); err != nil {
				t.Fatal(err)
			}
		}, ErrSecondFactorChallengeInvalid},
		{"account disabled", exec(`UPDATE users SET enabled = false WHERE id = $1`), ErrUserDisabled},
		{"password sign-in off", exec(`UPDATE users SET local_password_login_enabled = false WHERE id = $1`), ErrSecondFactorChallengeInvalid},
		{"factor removed", func(t *testing.T, _ *models.User, claims *Claims, app authenticator) {
			if err := env.factors.RemoveTOTP(ctx, SecondFactorChange{Claims: claims, Password: localTestPassword,
				Answer: &SecondFactorAnswer{SecondFactorTOTP, app.next(t)}}); err != nil {
				t.Fatal(err)
			}
		}, ErrSecondFactorChallengeInvalid},
		{"factor changed", func(t *testing.T, _ *models.User, claims *Claims, app authenticator) {
			if _, err := env.factors.RegenerateRecoveryCodes(ctx, SecondFactorChange{Claims: claims, Password: localTestPassword,
				Answer: &SecondFactorAnswer{SecondFactorTOTP, app.next(t)}}); err != nil {
				t.Fatal(err)
			}
		}, ErrSecondFactorChallengeInvalid},
		{"expired", exec(`UPDATE auth_sign_in_challenges SET expires_at = now() WHERE user_id = $1`), ErrSecondFactorChallengeInvalid},
		// Last: it changes the whole server until the environment is cleaned up.
		{"local passwords off", func(t *testing.T, _ *models.User, _ *Claims, _ authenticator) {
			env.setSetting(t, config.AuthLocalPasswordLoginSettingKey, "false")
		}, ErrLocalLoginDisabled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			user := env.localAccount(t, "state-"+strings.ReplaceAll(tc.name, " ", "-"), models.RoleUser)
			claims, app, _ := env.enroll(t, user, localTestPassword)
			challenge := env.challenge(t, user.Username, localTestPassword)
			tc.change(t, user, claims, app)
			_, err := env.complete(ctx, challenge, SecondFactorTOTP, app.next(t))
			wantErr(t, err, tc.want)
		})
	}

	t.Run("directory identity unlinked", func(t *testing.T) {
		username := env.directoryPerson("unlinked")
		_, user, err := env.svc.LoginWithSecondFactor(ctx, "", username, "dir-pass", "app", "")
		if err != nil {
			t.Fatal(err)
		}
		_, app, _ := env.enroll(t, user, "dir-pass")
		challenge := env.challenge(t, username, "dir-pass")
		if _, err := env.pool.Exec(ctx, `DELETE FROM plugin_auth_identities WHERE user_id = $1`, user.ID); err != nil {
			t.Fatal(err)
		}
		_, err = env.complete(ctx, challenge, SecondFactorTOTP, app.next(t))
		wantErr(t, err, ErrSecondFactorChallengeInvalid)
	})
}

// A challenge takes five wrong answers and an account ten an hour. The right
// password refills neither, and does not lock the name while it waits.
func TestSecondFactorAttemptBudgetsDB(t *testing.T) {
	env := newSecondFactorEnv(t)
	ctx := t.Context()
	user := env.localAccount(t, "budget", models.RoleUser)
	_, app, recovery := env.enroll(t, user, localTestPassword)

	for range 2 {
		challenge := env.challenge(t, user.Username, localTestPassword)
		for range secondFactorChallengeAnswers {
			_, err := env.complete(ctx, challenge, SecondFactorTOTP, app.wrong(t))
			wantErr(t, err, ErrSecondFactorCodeInvalid)
		}
		_, err := env.complete(ctx, challenge, SecondFactorTOTP, app.next(t))
		wantErr(t, err, ErrSecondFactorChallengeInvalid)
	}
	throttled := func(method SecondFactorMethod, code string) {
		t.Helper()
		_, err := env.complete(ctx, env.challenge(t, user.Username, localTestPassword), method, code)
		if refused, ok := errors.AsType[*SecondFactorThrottledError](err); !ok || refused.RetryAfter <= 0 || refused.RetryAfter > time.Hour {
			t.Fatalf("err = %v, want a throttle", err)
		}
	}
	// More sign-ins than the name's budget of three: the right password
	// keeps giving challenges, and the right code stays refused.
	for range 5 {
		throttled(SecondFactorTOTP, app.next(t))
	}
	// Codes of the wrong shape cost nothing.
	challenge := env.challenge(t, user.Username, localTestPassword)
	for _, code := range []string{"", "12345", "1234567", "12345a", "١٢٣٤٥٦"} {
		_, err := env.complete(ctx, challenge, SecondFactorTOTP, code)
		wantErr(t, err, ErrSecondFactorCodeInvalid)
	}
	// Recovery codes have a budget of their own.
	if _, err := env.complete(ctx, challenge, SecondFactorRecoveryCode, recovery[0]); err != nil {
		t.Fatalf("recovery code: %v", err)
	}
	throttled(SecondFactorTOTP, app.next(t))
	challenge = env.challenge(t, user.Username, localTestPassword)
	for range secondFactorBudgets[SecondFactorRecoveryCode].failures {
		_, err := env.complete(ctx, challenge, SecondFactorRecoveryCode, "AAAA-AAAA-AAAA-AAAA")
		wantErr(t, err, ErrSecondFactorCodeInvalid)
	}
	throttled(SecondFactorRecoveryCode, recovery[1])

	if _, err := env.pool.Exec(ctx, `UPDATE auth_second_factor_attempts SET window_started_at = now() - interval '61 minutes' WHERE user_id = $1`, user.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := env.complete(ctx, env.challenge(t, user.Username, localTestPassword), SecondFactorTOTP, app.next(t)); err != nil {
		t.Fatalf("after the window: %v", err)
	}
	var open int
	if err := env.pool.QueryRow(ctx, `SELECT count(*) FROM auth_sign_in_challenges WHERE user_id = $1`, user.ID).Scan(&open); err != nil || open > secondFactorOpenChallenges {
		t.Fatalf("%d challenges stored, %v", open, err)
	}
}

func TestSecondFactorAccountChangesDB(t *testing.T) {
	env := newSecondFactorEnv(t)
	user := env.localAccount(t, "changes", models.RoleUser)

	// The route's audit context: every change writes its row, naming fields
	// only.
	request := httptest.NewRequest(http.MethodPost, "/api/v2/account/second-factor/totp", nil)
	ctx := auditmutation.WithDomainAudit(auditmutation.SetLogContext(clientip.SetContext(t.Context(), "192.0.2.10"), &auditmutation.LogContext{Request: request, UserID: &user.ID, Started: time.Now()}))

	claims := env.session(t, user)
	change := func(password string, answer *SecondFactorAnswer) SecondFactorChange {
		return SecondFactorChange{Claims: claims, Password: password, Answer: answer}
	}
	_, err := env.factors.BeginTOTP(ctx, change("wrong password", nil))
	wantErr(t, err, ErrCurrentPasswordInvalid)
	wantErr(t, env.factors.RemoveTOTP(ctx, change(localTestPassword, nil)), ErrSecondFactorNotEnrolled)
	for name, bad := range map[string]*Claims{
		"API key":       {UserID: user.ID, TokenType: TokenTypeAPIKey},
		"impersonation": {UserID: user.ID, TokenType: TokenTypeAccess, SessionID: claims.SessionID, ImpersonatorUserID: &user.ID},
	} {
		if _, err := env.factors.BeginTOTP(ctx, SecondFactorChange{Claims: bad, Password: localTestPassword}); err == nil {
			t.Fatalf("%s started a setup", name)
		}
	}

	setup, err := env.factors.BeginTOTP(ctx, change(localTestPassword, nil))
	if err != nil {
		t.Fatal(err)
	}
	var stored string
	if err := env.pool.QueryRow(ctx, `SELECT totp_secret FROM auth_second_factors WHERE id = $1`, setup.ID).Scan(&stored); err != nil || strings.Contains(stored, setup.Secret) {
		t.Fatalf("secret stored readable, %v", err)
	}
	app := authenticator{env: env, secret: setup.Secret}
	// Unconfirmed, it changes nothing about signing in.
	if _, err := env.login(t, user.Username, localTestPassword); err != nil {
		t.Fatalf("sign-in during setup: %v", err)
	}
	_, err = env.factors.ConfirmTOTP(ctx, env.session(t, user), ActingProfile{}, TOTPConfirmation{EnrollmentID: setup.ID, Code: app.code(t, 0)})
	wantErr(t, err, ErrSecondFactorEnrollmentGone)
	_, err = env.factors.ConfirmTOTP(ctx, claims, ActingProfile{}, TOTPConfirmation{EnrollmentID: setup.ID, Code: app.wrong(t)})
	wantErr(t, err, ErrSecondFactorCodeInvalid)
	_, err = env.factors.ConfirmTOTP(ctx, claims, ActingProfile{}, TOTPConfirmation{EnrollmentID: "not-an-id", Code: app.code(t, 0)})
	wantErr(t, err, ErrSecondFactorEnrollmentGone)
	confirmed, err := env.factors.ConfirmTOTP(ctx, claims, ActingProfile{}, TOTPConfirmation{EnrollmentID: setup.ID, Code: app.code(t, 0)})
	first := confirmed.RecoveryCodes
	if err != nil || len(first) != recoveryCodeCount {
		t.Fatalf("confirm = %d codes, %v", len(first), err)
	}

	// Enrolled, every change needs the second factor too once the session's
	// own step is ten minutes old, and a wrong one counts.
	env.exec(t, `UPDATE auth_sessions SET second_factor_at = now() - interval '10 minutes' WHERE id = $1`, claims.SessionID)
	_, err = env.factors.BeginTOTP(ctx, change(localTestPassword, nil))
	required, ok := errors.AsType[*SecondFactorRequiredError](err)
	if !ok || required.Challenge != "" || len(required.Methods) != 2 {
		t.Fatalf("begin without the second factor = %v", err)
	}
	wantErr(t, env.factors.RemoveTOTP(ctx, change(localTestPassword, &SecondFactorAnswer{SecondFactorTOTP, app.wrong(t)})), ErrSecondFactorCodeInvalid)
	var failures int
	if err := env.pool.QueryRow(ctx, `SELECT failures FROM auth_second_factor_attempts WHERE user_id = $1 AND lane = 'code'`, user.ID).Scan(&failures); err != nil || failures != 1 {
		t.Fatalf("%d failures counted, %v", failures, err)
	}

	// A new app replaces the old one and keeps the recovery codes.
	setup, err = env.factors.BeginTOTP(ctx, change(localTestPassword, &SecondFactorAnswer{SecondFactorTOTP, app.next(t)}))
	if err != nil {
		t.Fatal(err)
	}
	replacement := authenticator{env: env, secret: setup.Secret}
	if got, err := env.factors.ConfirmTOTP(ctx, claims, ActingProfile{}, TOTPConfirmation{EnrollmentID: setup.ID, Code: replacement.code(t, 0)}); err != nil || len(got.RecoveryCodes) != 0 || got.SignInsEnded {
		t.Fatalf("replace = %+v, %v", got, err)
	}
	_, err = env.complete(ctx, env.challenge(t, user.Username, localTestPassword), SecondFactorTOTP, app.next(t))
	wantErr(t, err, ErrSecondFactorCodeInvalid)

	second, err := env.factors.RegenerateRecoveryCodes(ctx, change(localTestPassword, &SecondFactorAnswer{SecondFactorRecoveryCode, first[0]}))
	if err != nil {
		t.Fatal(err)
	}
	_, err = env.complete(ctx, env.challenge(t, user.Username, localTestPassword), SecondFactorRecoveryCode, first[1])
	wantErr(t, err, ErrSecondFactorCodeInvalid)
	status, err := env.factors.Status(ctx, &Claims{UserID: user.ID})
	if err != nil || !status.Enrolled || status.TOTPConfirmedAt == nil || status.RecoveryCodesRemaining != recoveryCodeCount || status.RecoveryCodesCreatedAt == nil {
		t.Fatalf("status = %+v, %v", status, err)
	}

	// Off, the switch stops new setups, not leaving.
	env.factors.enrollment = false
	_, err = env.factors.BeginTOTP(ctx, change(localTestPassword, nil))
	wantErr(t, err, ErrSecondFactorEnrollmentOff)
	if err := env.factors.RemoveTOTP(ctx, change(localTestPassword, &SecondFactorAnswer{SecondFactorRecoveryCode, second[0]})); err != nil {
		t.Fatal(err)
	}
	if _, err := env.login(t, user.Username, localTestPassword); err != nil {
		t.Fatalf("sign-in after removal: %v", err)
	}

	rows, err := env.pool.Query(ctx, `SELECT action, changes::text FROM activity_log WHERE target_type = 'user' AND target_id = $1::bigint::text ORDER BY id`, user.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var actions []string
	for rows.Next() {
		var action, changes string
		if err := rows.Scan(&action, &changes); err != nil {
			t.Fatal(err)
		}
		if changes != `[{"field": "totp"}]` && changes != `[{"field": "recovery_codes"}]` {
			t.Fatalf("%s carries more than its field: %s", action, changes)
		}
		actions = append(actions, strings.TrimPrefix(action, "user."))
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	want := "second_factor_added second_factor_added recovery_code_used recovery_codes_regenerated recovery_code_used second_factor_removed"
	if got := strings.Join(actions, " "); got != want {
		t.Fatalf("audit = %s, want %s", got, want)
	}
}

// Lost factor rows keep the account closed to its password.
func TestSecondFactorLostMaterialStaysClosedDB(t *testing.T) {
	env := newSecondFactorEnv(t)
	user := env.localAccount(t, "lost", models.RoleUser)
	env.enroll(t, user, localTestPassword)
	for _, table := range []string{"auth_second_factors", "auth_recovery_codes"} {
		if _, err := env.pool.Exec(t.Context(), `DELETE FROM `+table+` WHERE user_id = $1`, user.ID); err != nil {
			t.Fatal(err)
		}
	}
	_, err := env.login(t, user.Username, localTestPassword)
	wantErr(t, err, ErrSecondFactorUnavailable)
	// An app from before two-step sign-in gets the refusal it knows.
	_, _, err = env.svc.LoginWithProvider(t.Context(), "", user.Username, localTestPassword, "app", "")
	wantErr(t, err, ErrLocalLoginDisabled)
}
