package auth

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/Silo-Server/silo-server/internal/models"
)

const (
	appSignInVerifier = "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"
	appSignInState    = "app-state-of-the-phone"
)

// appSignInRig is a server whose own sign-in page signs apps in.
type appSignInRig struct {
	*secondFactorEnv
	oauth *OAuthHandler
	page  *AppSignIns
}

func newAppSignInRig(t *testing.T) *appSignInRig {
	t.Helper()
	env := newSecondFactorEnv(t)
	oauth := NewOAuthHandler(OAuthHandlerDeps{
		Store:       NewPGOAuthStore(env.pool, []byte("synthetic-oauth-db-secret")),
		StateSecret: []byte("synthetic-state-secret"),
		HostBaseURL: "https://silo.test",
		ResolveClient: func(context.Context, int) (OAuthClient, string, string, error) {
			return nil, "", "", errors.New("the server's own page has no plugin")
		},
		LoginCompleter: env.svc,
		ServerID:       func(context.Context) (string, error) { return testServerID, nil },
		RevokeSession:  env.svc.Logout,
	})
	return &appSignInRig{secondFactorEnv: env, oauth: oauth, page: NewAppSignIns(env.svc, env.factors, oauth)}
}

// start opens the page as an app whose saved server is origin, following the
// redirect to the public origin.
func (rig *appSignInRig) start(t *testing.T, origin, prompt string) AppSignInFlow {
	t.Helper()
	req := OAuthStartRequest{Prefix: "/api/v2", Native: true, AppSignIn: true, Prompt: prompt,
		CodeChallenge: PKCEChallengeS256(appSignInVerifier), AppState: appSignInState}
	for range 2 {
		w := httptest.NewRecorder()
		rig.oauth.ServeStart(w, httptest.NewRequest(http.MethodGet, origin+AppSignInStartPath("/api/v2"), nil), req, "", 0)
		loc, err := url.Parse(w.Header().Get("Location"))
		if err != nil || w.Code != http.StatusFound || loc.Host != "silo.test" {
			t.Fatalf("start: %d %s %q", w.Code, w.Header().Get("Location"), w.Body)
		}
		if loc.Path == appSignInPagePath {
			flow := AppSignInFlow{ID: loc.Query().Get("flow")}
			for _, c := range w.Result().Cookies() {
				if c.Name == AppSignInCookieName(flow.ID) && c.HttpOnly && c.Secure && c.Path == "/api/v2/auth/app-sign-in" {
					flow.Binder = c.Value
				}
			}
			if flow.Binder == "" || len(loc.Query()) != 1 {
				t.Fatalf("page %s, cookies %v", loc, w.Result().Cookies())
			}
			return flow
		}
		if loc.Path != AppSignInStartPath("/api/v2") || len(loc.Query()) != 1 {
			t.Fatalf("parked start went to %s", loc)
		}
		origin, req = "https://silo.test", OAuthStartRequest{Prefix: "/api/v2", Native: true, AppSignIn: true, Flow: loc.Query().Get("flow")}
	}
	t.Fatal("the start never reached the page")
	return AppSignInFlow{}
}

// code checks an app redirect as the released apps do and returns its code.
func (rig *appSignInRig) code(t *testing.T, redirect, origin string) string {
	t.Helper()
	u, err := url.Parse(redirect)
	if err != nil || u.Scheme != "org.siloserver.silo" || u.Path != "/auth/callback" {
		t.Fatalf("redirect = %q, %v", redirect, err)
	}
	q := u.Query()
	if q.Get("state") != appSignInState || q.Get("server") != testServerID || q.Get("iss") != origin || q.Get("code") == "" {
		t.Fatalf("redirect = %q", redirect)
	}
	return q.Get("code")
}

func (rig *appSignInRig) redeem(ctx context.Context, code string) (OAuthCompletion, error) {
	return rig.oauth.Complete(ctx, code, appSignInVerifier, "")
}

// passwordCode signs in on a new page with the password, and the second step
// when app is set, and returns the app's code.
func (rig *appSignInRig) passwordCode(t *testing.T, username, password string, app *authenticator) string {
	t.Helper()
	flow := rig.start(t, "https://silo.test", "")
	redirect, err := rig.page.Password(t.Context(), flow, username, password, "browser", "")
	if app != nil {
		required, ok := errors.AsType[*SecondFactorRequiredError](err)
		if !ok {
			t.Fatalf("password = %q, %v; want a challenge", redirect, err)
		}
		redirect, err = rig.page.SecondFactor(t.Context(), flow, SecondFactorSignIn{Challenge: required.Challenge,
			Answer: SecondFactorAnswer{Method: SecondFactorTOTP, Code: app.next(t)}})
	}
	if err != nil {
		t.Fatal(err)
	}
	return rig.code(t, redirect, "https://silo.test")
}

// An app signs in on the page with a password, with and without a second
// step, for Silo and directory accounts, and from a server saved by its
// local address. The page itself opens no session, and the app's session
// says what was proved.
func TestAppSignInOpensTheAppsSessionDB(t *testing.T) {
	rig := newAppSignInRig(t)
	const lan = "http://192.168.1.20:8080"

	plain := rig.localAccount(t, "app-plain", models.RoleUser)
	flow := rig.start(t, lan, "")
	redirect, err := rig.page.Password(t.Context(), flow, plain.Username, localTestPassword, "browser", "")
	if err != nil {
		t.Fatal(err)
	}
	if n := rig.sessions(t, plain.ID); n != 0 {
		t.Fatalf("the page opened %d sessions", n)
	}
	done, err := rig.redeem(t.Context(), rig.code(t, redirect, lan))
	if err != nil || done.UserID != plain.ID || done.AccessToken == "" {
		t.Fatalf("redeem = %+v, %v", done, err)
	}
	if evidence, stepped := rig.evidence(t, done.SessionID); evidence != "password" || stepped {
		t.Fatalf("evidence = %s, %v", evidence, stepped)
	}

	enrolled := rig.localAccount(t, "app-enrolled", models.RoleUser)
	_, app, _ := rig.enroll(t, enrolled, localTestPassword)
	before := rig.sessions(t, enrolled.ID)
	code := rig.passwordCode(t, enrolled.Username, localTestPassword, &app)
	if n := rig.sessions(t, enrolled.ID); n != before {
		t.Fatalf("the page opened %d sessions", n-before)
	}
	done, err = rig.redeem(t.Context(), code)
	if err != nil {
		t.Fatal(err)
	}
	if evidence, stepped := rig.evidence(t, done.SessionID); evidence != "password_second_factor" || !stepped {
		t.Fatalf("evidence = %s, %v", evidence, stepped)
	}

	person := rig.directoryPerson("app-directory")
	done, err = rig.redeem(t.Context(), rig.passwordCode(t, person, "dir-pass", nil))
	if err != nil {
		t.Fatal(err)
	}
	if evidence, _ := rig.evidence(t, done.SessionID); evidence != "directory_password" {
		t.Fatalf("evidence = %s", evidence)
	}
}

// Only the app that started the sign-in gets the session, once, and only the
// browser that started it can go on with the page.
func TestAppSignInCannotBeTakenOverDB(t *testing.T) {
	rig := newAppSignInRig(t)
	user := rig.localAccount(t, "app-takeover", models.RoleUser)
	_, app, _ := rig.enroll(t, user, localTestPassword)

	// Login CSRF: the attacker's page address in the victim's browser.
	flow := rig.start(t, "https://silo.test", "")
	other := rig.start(t, "https://silo.test", "")
	for name, foreign := range map[string]AppSignInFlow{
		"no cookie":      {ID: flow.ID},
		"another cookie": {ID: flow.ID, Binder: other.Binder},
		"unknown flow":   {ID: "unknown", Binder: flow.Binder},
	} {
		if _, err := rig.page.Page(t.Context(), foreign); !errors.Is(err, ErrAppSignInGone) {
			t.Fatalf("%s: page = %v", name, err)
		}
		if _, err := rig.page.Password(t.Context(), foreign, user.Username, localTestPassword, "", ""); !errors.Is(err, ErrAppSignInGone) {
			t.Fatalf("%s: password = %v", name, err)
		}
		if _, err := rig.page.Cancel(t.Context(), foreign); !errors.Is(err, ErrAppSignInGone) {
			t.Fatalf("%s: cancel = %v", name, err)
		}
	}

	_, err := rig.page.Password(t.Context(), flow, "a\x00", localTestPassword, "", "")
	wantErr(t, err, ErrInvalidCredentials)

	// A login challenge and a page's challenge do not stand in for each other.
	answer := SecondFactorAnswer{Method: SecondFactorTOTP, Code: app.next(t)}
	_, err = rig.page.SecondFactor(t.Context(), flow, SecondFactorSignIn{Challenge: rig.challenge(t, user.Username, localTestPassword), Answer: answer})
	wantErr(t, err, ErrSecondFactorChallengeInvalid)
	_, err = rig.page.Password(t.Context(), flow, user.Username, localTestPassword, "", "")
	required, ok := errors.AsType[*SecondFactorRequiredError](err)
	if !ok {
		t.Fatalf("password = %v", err)
	}
	_, _, err = rig.factors.CompleteSignIn(t.Context(), SecondFactorSignIn{Challenge: required.Challenge, Answer: answer})
	wantErr(t, err, ErrSecondFactorChallengeInvalid)

	// A wrong code can be corrected; the finished page cannot be used again.
	_, err = rig.page.SecondFactor(t.Context(), flow, SecondFactorSignIn{Challenge: required.Challenge, Answer: SecondFactorAnswer{Method: SecondFactorTOTP, Code: app.wrong(t)}})
	wantErr(t, err, ErrSecondFactorCodeInvalid)
	redirect, err := rig.page.SecondFactor(t.Context(), flow, SecondFactorSignIn{Challenge: required.Challenge, Answer: answer})
	if err != nil {
		t.Fatal(err)
	}
	_, err = rig.page.Password(t.Context(), flow, user.Username, localTestPassword, "", "")
	wantErr(t, err, ErrAppSignInGone)

	// The wrong verifier leaves the code for the right app.
	code := rig.code(t, redirect, "https://silo.test")
	before := rig.sessions(t, user.ID)
	for _, verifier := range []string{"", strings.Repeat("a", 43)} {
		_, err = rig.oauth.Complete(t.Context(), code, verifier, "")
		wantErr(t, err, ErrOAuthInvalidGrant)
	}
	var (
		wg     sync.WaitGroup
		mu     sync.Mutex
		opened []OAuthCompletion
	)
	for range 6 {
		wg.Go(func() {
			if done, err := rig.redeem(t.Context(), code); err == nil {
				mu.Lock()
				defer mu.Unlock()
				opened = append(opened, done)
			}
		})
	}
	wg.Wait()
	if n := rig.sessions(t, user.ID); len(opened) != 1 || n != before+1 {
		t.Fatalf("%d redemptions won, %d sessions opened; want 1 and 1", len(opened), n-before)
	}
	// A second redemption ends the session of the first.
	if _, err := rig.svc.sessions.LiveSession(t.Context(), user.ID, opened[0].SessionID); !errors.Is(err, ErrSessionNotFound) {
		t.Fatalf("the replayed code's session: %v", err)
	}
}

// Whatever changes about the account between the page and the app's
// redemption is honored.
func TestAppSignInChecksTheAccountAgainDB(t *testing.T) {
	rig := newAppSignInRig(t)
	exec := func(sql string) func(*testing.T, *models.User) {
		return func(t *testing.T, user *models.User) {
			if _, err := rig.pool.Exec(t.Context(), sql, user.ID); err != nil {
				t.Fatal(err)
			}
		}
	}
	for name, change := range map[string]func(*testing.T, *models.User){
		"disabled":           exec(`UPDATE users SET enabled = false WHERE id = $1`),
		"password changed":   exec(`UPDATE users SET password_hash = password_hash || 'x' WHERE id = $1`),
		"password login off": exec(`UPDATE users SET local_password_login_enabled = false WHERE id = $1`),
		"enrolled": func(t *testing.T, user *models.User) {
			rig.enroll(t, user, localTestPassword)
		},
	} {
		t.Run(name, func(t *testing.T) {
			user := rig.localAccount(t, "app-"+strings.ReplaceAll(name, " ", "-"), models.RoleUser)
			code := rig.passwordCode(t, user.Username, localTestPassword, nil)
			change(t, user)
			before := rig.sessions(t, user.ID)
			_, err := rig.redeem(t.Context(), code)
			wantErr(t, err, ErrOAuthCompletionInvalid)
			if n := rig.sessions(t, user.ID); n != before {
				t.Fatalf("%d sessions opened", n-before)
			}
		})
	}
	t.Run("directory person unlinked", func(t *testing.T) {
		person := rig.directoryPerson("app-unlinked")
		code := rig.passwordCode(t, person, "dir-pass", nil)
		if _, err := rig.pool.Exec(t.Context(), `UPDATE plugin_auth_identities SET last_check_status = $2
			WHERE user_id = (SELECT id FROM users WHERE username = $1)`, person, CheckStatusDisabled); err != nil {
			t.Fatal(err)
		}
		_, err := rig.redeem(t.Context(), code)
		wantErr(t, err, ErrOAuthCompletionInvalid)
	})
}

// A signed-in browser confirms its account, with a new code when the account
// has two-step sign-in, and the app's session does not outlive a browser
// session ended in between.
func TestAppSignInContinuesTheBrowsersAccountDB(t *testing.T) {
	rig := newAppSignInRig(t)
	browser := func(pair *TokenPair, err error) *Claims {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return &Claims{UserID: pair.User.ID, SessionID: pair.SessionID, TokenType: TokenTypeAccess}
	}
	user := rig.localAccount(t, "app-continue", models.RoleUser)
	claims := browser(rig.login(t, user.Username, localTestPassword))

	redirect, err := rig.page.Continue(t.Context(), rig.start(t, "https://silo.test", ""), claims, nil, "", "")
	if err != nil {
		t.Fatal(err)
	}
	done, err := rig.redeem(t.Context(), rig.code(t, redirect, "https://silo.test"))
	if err != nil || done.UserID != user.ID {
		t.Fatalf("redeem = %+v, %v", done, err)
	}
	if evidence, stepped := rig.evidence(t, done.SessionID); evidence != "password" || stepped {
		t.Fatalf("evidence = %s, %v", evidence, stepped)
	}

	redirect, err = rig.page.Continue(t.Context(), rig.start(t, "https://silo.test", ""), claims, nil, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := rig.svc.Logout(t.Context(), claims.SessionID); err != nil {
		t.Fatal(err)
	}
	_, err = rig.redeem(t.Context(), rig.code(t, redirect, "https://silo.test"))
	wantErr(t, err, ErrOAuthCompletionInvalid)

	_, app, _ := rig.enroll(t, user, localTestPassword)
	claims = browser(rig.complete(t.Context(), rig.challenge(t, user.Username, localTestPassword), SecondFactorTOTP, app.next(t)))
	flow := rig.start(t, "https://silo.test", OIDCPromptSelectAccount)
	if page, err := rig.page.Page(t.Context(), flow); err != nil || !page.ChooseAccount {
		t.Fatalf("page = %+v, %v", page, err)
	}
	_, err = rig.page.Continue(t.Context(), flow, claims, nil, "", "")
	required, ok := errors.AsType[*SecondFactorRequiredError](err)
	if !ok || required.Challenge != "" || len(required.Methods) == 0 {
		t.Fatalf("continue = %v; want the methods", err)
	}
	_, err = rig.page.Continue(t.Context(), flow, claims, &SecondFactorAnswer{Method: SecondFactorTOTP, Code: app.wrong(t)}, "", "")
	wantErr(t, err, ErrSecondFactorCodeInvalid)
	redirect, err = rig.page.Continue(t.Context(), flow, claims, &SecondFactorAnswer{Method: SecondFactorTOTP, Code: app.next(t)}, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if done, err = rig.redeem(t.Context(), rig.code(t, redirect, "https://silo.test")); err != nil {
		t.Fatal(err)
	}
	if evidence, stepped := rig.evidence(t, done.SessionID); evidence != "password_second_factor" || !stepped {
		t.Fatalf("evidence = %s, %v", evidence, stepped)
	}

	// A session an app's key opened cannot sign another app in.
	_, err = rig.page.Continue(t.Context(), rig.start(t, "https://silo.test", ""), rig.session(t, user), nil, "", "")
	wantErr(t, err, ErrAppSignInSession)
}

// The start refuses what a provider's native start refuses, an expired page
// is gone and cleaned up, and canceling tells the app.
func TestAppSignInStartAndEndDB(t *testing.T) {
	rig := newAppSignInRig(t)
	valid := OAuthStartRequest{Prefix: "/api/v2", Native: true, AppSignIn: true, CodeChallenge: PKCEChallengeS256(appSignInVerifier), AppState: appSignInState}
	for name, tc := range map[string]struct {
		origin string
		change func(*OAuthStartRequest)
	}{
		"bad challenge":      {"https://silo.test", func(r *OAuthStartRequest) { r.CodeChallenge = "short" }},
		"bad state":          {"https://silo.test", func(r *OAuthStartRequest) { r.AppState = "a b" }},
		"link ticket":        {"https://silo.test", func(r *OAuthStartRequest) { r.LinkTicket = "ticket" }},
		"relayed origin":     {"https://hostile.example.com", func(*OAuthStartRequest) {}},
		"unknown parked one": {"https://silo.test", func(r *OAuthStartRequest) { r.Flow = "unknown" }},
	} {
		req := valid
		tc.change(&req)
		w := httptest.NewRecorder()
		rig.oauth.ServeStart(w, httptest.NewRequest(http.MethodGet, tc.origin+AppSignInStartPath("/api/v2"), nil), req, "", 0)
		if w.Code != http.StatusBadRequest {
			t.Errorf("%s: %d %s", name, w.Code, w.Header().Get("Location"))
		}
	}

	flow := rig.start(t, "https://silo.test", "")
	redirect, err := rig.page.Cancel(t.Context(), flow)
	if err != nil || !strings.Contains(redirect, "error=canceled") || !strings.Contains(redirect, "state="+appSignInState) {
		t.Fatalf("cancel = %q, %v", redirect, err)
	}

	flow = rig.start(t, "https://silo.test", "")
	if _, err := rig.pool.Exec(t.Context(), `UPDATE auth_app_sign_ins SET expires_at = now() - interval '1 second' WHERE flow_hash = $1`, oauthCompletionCodeHash(flow.ID)); err != nil {
		t.Fatal(err)
	}
	_, err = rig.page.Page(t.Context(), flow)
	wantErr(t, err, ErrAppSignInGone)
	if n, err := NewPGOAuthStore(rig.pool, []byte("synthetic-oauth-db-secret")).DeleteExpiredFlows(t.Context()); err != nil || n == 0 {
		t.Fatalf("cleanup = %d, %v", n, err)
	}
}

// Discovery lists the page only on a server that can serve it to someone.
func TestAppSignInOfferedDB(t *testing.T) {
	rig := newAppSignInRig(t)
	offered := func() bool {
		t.Helper()
		on, err := rig.page.Offered(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		return on
	}
	rig.enroll(t, rig.localAccount(t, "app-offered", models.RoleUser), localTestPassword)
	if !offered() {
		t.Fatal("not offered although an account needs a second step")
	}
	rig.oauth.SetHostBaseURL("")
	if offered() {
		t.Fatal("offered without a public URL")
	}
}
