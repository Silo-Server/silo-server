package apiv2

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/auth"
)

const (
	appSignInFlow   = "fixture-flow"
	appSignInBinder = "browser-binding"
	appSignInReturn = "org.siloserver.silo:/auth/callback?code=c0de&iss=https%3A%2F%2Fsilo.example.test&server=" + fixtureServerID + "&state=app-state"
)

// fakeAppSignIns serves one open page, in the browser with its cookie, and
// answers with err or the app's address.
type fakeAppSignIns struct {
	hidden, unavailable bool
	err                 error
	calls               []string
	answer              *auth.SecondFactorAnswer
}

func (f *fakeAppSignIns) step(call string, flow auth.AppSignInFlow) (string, error) {
	if flow != (auth.AppSignInFlow{ID: appSignInFlow, Binder: appSignInBinder}) {
		return "", auth.ErrAppSignInGone
	}
	f.calls = append(f.calls, call)
	return appSignInReturn, f.err
}

func (f *fakeAppSignIns) Available(context.Context) (bool, error) { return !f.unavailable, nil }
func (f *fakeAppSignIns) Offered(context.Context) (bool, error)   { return !f.hidden, nil }

func (f *fakeAppSignIns) Page(_ context.Context, flow auth.AppSignInFlow) (auth.AppSignInPage, error) {
	_, err := f.step("page", flow)
	return auth.AppSignInPage{ServerName: "Silo", ExpiresAt: fixtureSecondFactorAt}, err
}

func (f *fakeAppSignIns) Password(_ context.Context, flow auth.AppSignInFlow, username, _, _, _ string) (string, error) {
	redirect, err := f.step("password", flow)
	if err == nil && username == "twostep" {
		return "", &auth.SecondFactorRequiredError{Challenge: "fixture-challenge", Methods: []auth.SecondFactorMethod{auth.SecondFactorTOTP, auth.SecondFactorRecoveryCode}, ExpiresAt: fixtureSecondFactorAt}
	}
	return redirect, err
}

func (f *fakeAppSignIns) SecondFactor(_ context.Context, flow auth.AppSignInFlow, in auth.SecondFactorSignIn) (string, error) {
	f.answer = &in.Answer
	return f.step("second-factor", flow)
}

func (f *fakeAppSignIns) Continue(_ context.Context, flow auth.AppSignInFlow, _ *auth.Claims, answer *auth.SecondFactorAnswer, _, _ string) (string, error) {
	f.answer = answer
	return f.step("continue", flow)
}

func (f *fakeAppSignIns) Cancel(_ context.Context, flow auth.AppSignInFlow) (string, error) {
	_, err := f.step("cancel", flow)
	return "org.siloserver.silo:/auth/callback?error=canceled&iss=https%3A%2F%2Fsilo.example.test&server=" + fixtureServerID + "&state=app-state", err
}

const appSignInPath = "/api/v2/auth/app-sign-in/" + appSignInFlow

// appSignInCookie is the Cookie header of the browser the page opened in.
func appSignInCookie() map[string]string {
	return map[string]string{"Cookie": auth.AppSignInCookieName(appSignInFlow) + "=" + appSignInBinder}
}

func appSignInCaller(token string) map[string]string {
	return with(bearer(token), "Cookie", appSignInCookie()["Cookie"])
}

func appSignInHandler(t *testing.T) (http.Handler, *fakeAppSignIns, *fakeSessionService, *fakeSettings) {
	t.Helper()
	deps := pilotDeps(nil, nil)
	pages, sessions, settings := &fakeAppSignIns{}, &fakeSessionService{}, &fakeSettings{}
	deps.AppSignIns, deps.Sessions, deps.OAuth, deps.DemoSettings = pages, sessions, fakeOAuth{}, settings
	return newTestHandler(t, deps), pages, sessions, settings
}

// TestAppSignInListing pins the entry released apps build their button from:
// an oauth provider with a native start and no installation_id, which the web
// login page skips. It is absent where the page could not sign anyone in.
func TestAppSignInListing(t *testing.T) {
	h, pages, sessions, _ := appSignInHandler(t)
	entry := func() *AuthProvider {
		var got AuthProviderCollection
		rec := do(t, h, http.MethodGet, "/api/v2/auth/providers", "", nil)
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || rec.Code != http.StatusOK {
			t.Fatalf("%d %s", rec.Code, rec.Body.String())
		}
		for _, p := range got.Items {
			if p.ID == auth.AppSignInProviderID {
				return &p
			}
		}
		return nil
	}
	got := entry()
	if got == nil || got.Mode != "oauth" || got.InstallationID != "" || got.Default || got.NativeStartPath != "/api/v2/auth/oauth/silo/native/start" {
		t.Fatalf("entry = %+v", got)
	}
	sessions.localLoginOff = true
	if got := entry(); got != nil {
		t.Fatalf("listed while no password is taken: %+v", got)
	}
	sessions.localLoginOff, pages.hidden = false, true
	if got := entry(); got != nil {
		t.Fatalf("listed while not offered: %+v", got)
	}
}

// TestSelectAccountNeedsASignInProvider: apps offer "use a different account"
// for a provider's account, so the server's own page alone does not turn it
// on.
func TestSelectAccountNeedsASignInProvider(t *testing.T) {
	h, _, sessions, _ := appSignInHandler(t)
	for _, only := range []bool{false, true} {
		sessions.noProvider = only
		rec := do(t, h, http.MethodGet, "/api/v2/auth/oauth/capabilities", "", nil)
		if want := fmt.Sprintf(`"select_account":%v`, !only); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), want) {
			t.Errorf("no provider %v: %d %s, want %s", only, rec.Code, rec.Body.String(), want)
		}
	}
}

// The list of providers only decides one offer: an app must still learn that it
// can sign in at all while that list cannot be read.
func TestSignInCapabilitiesOutliveTheProviderList(t *testing.T) {
	h, _, sessions, _ := appSignInHandler(t)
	sessions.discoverErr = errors.New("database unavailable")
	rec := do(t, h, http.MethodGet, "/api/v2/auth/oauth/capabilities", "", nil)
	if body := rec.Body.String(); rec.Code != http.StatusOK || !strings.Contains(body, `"available":true`) || !strings.Contains(body, `"select_account":false`) {
		t.Errorf("capabilities without a provider list: %d %s", rec.Code, body)
	}
}

// TestAppSignInCallers pins who may use an open page: only its own browser,
// and for the account it is signed in to only that account's own session.
func TestAppSignInCallers(t *testing.T) {
	h, pages, _, settings := appSignInHandler(t)
	const password = `{"username":"alice","password":"pw"}`
	routes := []struct{ method, step, body string }{
		{http.MethodGet, "", ""},
		{http.MethodPost, "/password", password},
		{http.MethodPost, "/second-factor", `{"challenge":"c","method":"totp","code":"123456"}`},
		{http.MethodPost, "/continue", `{}`},
		{http.MethodPost, "/cancel", ""},
	}
	for _, route := range routes {
		requireProblem(t, do(t, h, route.method, appSignInPath+route.step, route.body, bearer(memberToken)), TypeNotFound)
		requireProblem(t, do(t, h, route.method, appSignInPath+route.step, route.body, with(appSignInCaller(memberToken), "Sec-Fetch-Site", "cross-site")), TypePermissionDenied)
		if len(pages.calls) != 0 {
			t.Fatalf("%s ran for another browser or site", route.step)
		}
		rec := do(t, h, route.method, appSignInPath+route.step, route.body, appSignInCaller(memberToken))
		if rec.Code != http.StatusOK || len(pages.calls) != 1 || !strings.Contains(rec.Header().Get("Cache-Control"), "no-store") {
			t.Fatalf("%s: %d %s", route.step, rec.Code, rec.Body.String())
		}
		pages.calls = nil
	}
	for _, tc := range []struct {
		name    string
		headers map[string]string
		demo    bool
		want    ProblemType
	}{
		{"nobody", appSignInCookie(), false, TypeAuthenticationRequired},
		{"an API key", appSignInCaller(apiKeyToken), false, TypePermissionDenied},
		{"an administrator acting as the account", appSignInCaller(impersonatedToken), false, TypePermissionDenied},
		{"demo mode", appSignInCaller(memberToken), true, TypePermissionDenied},
	} {
		settings.demo = tc.demo
		requireProblem(t, do(t, h, http.MethodPost, appSignInPath+"/continue", `{}`, tc.headers), tc.want)
		if len(pages.calls) != 0 {
			t.Fatalf("continue ran for %s", tc.name)
		}
	}
}

// TestAppSignInProblems pins how the page's refusals read, and that malformed
// input is refused before the service.
func TestAppSignInProblems(t *testing.T) {
	h, pages, _, _ := appSignInHandler(t)
	const (
		password = `{"username":"alice","password":"pw"}`
		code     = `{"challenge":"c","method":"totp","code":"123456"}`
		proceed  = `{"second_factor":{"method":"totp","code":"123456"}}`
	)
	for _, tc := range []struct {
		name, step, body string
		err              error
		want             ProblemType
		location         string
	}{
		{"expired", "/password", password, auth.ErrAppSignInGone, TypeNotFound, ""},
		{"wrong password", "/password", password, auth.ErrInvalidCredentials, TypeInvalidToken, ""},
		{"disabled account", "/password", password, auth.ErrUserDisabled, TypePermissionDenied, ""},
		{"password sign-in off", "/password", password, auth.ErrLocalLoginDisabled, TypeLocalLoginDisabled, ""},
		{"too many passwords", "/password", password, &auth.SignInThrottledError{RetryAfter: time.Minute}, TypeRateLimited, ""},
		{"wrong code", "/second-factor", code, auth.ErrSecondFactorCodeInvalid, TypeValidationFailed, "body.code"},
		{"challenge over", "/second-factor", code, auth.ErrSecondFactorChallengeInvalid, TypeChallengeInvalid, ""},
		{"too many codes", "/second-factor", code, &auth.SecondFactorThrottledError{RetryAfter: time.Minute}, TypeRateLimited, ""},
		{"wrong code for the browser's account", "/continue", proceed, auth.ErrSecondFactorCodeInvalid, TypeValidationFailed, "body.second_factor.code"},
		{"session cannot continue", "/continue", proceed, auth.ErrAppSignInSession, TypePermissionDenied, ""},
		{"unexpected", "/password", password, errors.New("boom: secret"), TypeInternalError, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pages.err = tc.err
			rec := do(t, h, http.MethodPost, appSignInPath+tc.step, tc.body, appSignInCaller(memberToken))
			p := requireProblem(t, rec, tc.want)
			if tc.location != "" && (len(p.Errors) != 1 || p.Errors[0].Location != tc.location) {
				t.Fatalf("errors = %+v", p.Errors)
			}
			if strings.Contains(rec.Body.String(), "boom") {
				t.Fatal("an internal error reached the client")
			}
		})
	}

	pages.err = &auth.SecondFactorRequiredError{Methods: []auth.SecondFactorMethod{auth.SecondFactorTOTP}}
	p := requireProblem(t, do(t, h, http.MethodPost, appSignInPath+"/continue", `{}`, appSignInCaller(memberToken)), TypeSecondFactorRequired)
	if pages.answer != nil || p.SecondFactor == nil || !slices.Equal(p.SecondFactor.Methods, []string{"totp"}) {
		t.Fatalf("answer %+v, second_factor %+v", pages.answer, p.SecondFactor)
	}

	pages.err, pages.calls = nil, nil
	for _, tc := range []struct{ path, body string }{
		{appSignInPath + "/password", ``},
		{appSignInPath + "/password", `[]`},
		{appSignInPath + "/password", `{"username":"alice"}`},
		{appSignInPath + "/password", `{"username":"","password":"pw"}`},
		{appSignInPath + "/password", `{"username":"alice","password":null}`},
		{appSignInPath + "/password", `{"username":"alice","password":"` + strings.Repeat("p", 1025) + `"}`},
		{appSignInPath + "/second-factor", `{"challenge":"","method":"totp","code":"1"}`},
		{appSignInPath + "/second-factor", `{"challenge":"c","method":"sms","code":"1"}`},
		{appSignInPath + "/second-factor", `{"challenge":"c","method":"totp","code":1}`},
		{appSignInPath + "/continue", `{"second_factor":null}`},
		{appSignInPath + "/continue", `{"second_factor":{"method":"totp"}}`},
		{"/api/v2/auth/app-sign-in/" + strings.Repeat("f", 129) + "/cancel", ``},
	} {
		if rec := do(t, h, http.MethodPost, tc.path, tc.body, appSignInCaller(memberToken)); rec.Code/100 != 4 {
			t.Errorf("%s %s: %d", tc.path, tc.body, rec.Code)
		}
	}
	if len(pages.calls) != 0 {
		t.Fatalf("the service ran for malformed input: %v", pages.calls)
	}
}

// TestAppSignInStartRefusesMalformedRequests: the page's start validates like
// another provider's, and never opens a flow for a bad request.
func TestAppSignInStartRefusesMalformedRequests(t *testing.T) {
	rig := newHandshakeRig(t)
	good := url.Values{"code_challenge": {strings.Repeat("A", 43)}, "code_challenge_method": {"S256"}, "app_state": {"app-state-0123456789"}}
	for name, change := range map[string]func(url.Values){
		"no challenge":      func(q url.Values) { q.Del("code_challenge") },
		"short challenge":   func(q url.Values) { q.Set("code_challenge", "A") },
		"plain challenge":   func(q url.Values) { q.Set("code_challenge_method", "plain") },
		"no method":         func(q url.Values) { q.Del("code_challenge_method") },
		"no state":          func(q url.Values) { q.Del("app_state") },
		"unknown prompt":    func(q url.Values) { q.Set("prompt", "none") },
		"a link ticket":     func(q url.Values) { q.Set("link_ticket", fixtureLinkTicket) },
		"oversized state":   func(q url.Values) { q.Set("app_state", strings.Repeat("s", 5000)) },
		"unprintable state": func(q url.Values) { q.Set("app_state", "state\x00with-a-nul-byte") },
	} {
		t.Run(name, func(t *testing.T) {
			q := url.Values{}
			for k, v := range good {
				q[k] = slices.Clone(v)
			}
			change(q)
			rec := rig.serve(http.MethodGet, "https://silo.example"+auth.AppSignInStartPath(Prefix)+"?"+q.Encode())
			if rec.Code != http.StatusBadRequest || rig.store.inserts != 0 {
				t.Fatalf("%d %s, %d flows", rec.Code, rec.Body.String(), rig.store.inserts)
			}
		})
	}
}

func appSignInFixtureCases() []fixtureCase {
	const problem = "#/components/schemas/Problem"
	const redirect = "#/components/schemas/AppSignInRedirect"
	headers := []string{"Content-Type", "Cache-Control"}
	return []fixtureCase{
		{name: "get_app_sign_in_ok", operationID: "getAppSignIn",
			scenario: "The open sign-in page of an app, in the browser it opened in.",
			method:   http.MethodGet, path: appSignInPath, headers: appSignInCookie(),
			status: http.StatusOK, assertHeaders: headers, schema: "#/components/schemas/AppSignIn"},
		{name: "get_app_sign_in_not_found", operationID: "getAppSignIn",
			scenario: "The same address in a browser without the flow's cookie: not found, as for an expired or used flow.",
			method:   http.MethodGet, path: appSignInPath,
			status: http.StatusNotFound, assertHeaders: headers, schema: problem},
		{name: "sign_in_app_with_password_ok", operationID: "signInAppWithPassword",
			scenario: "The password of an account without two-step sign-in: the browser goes back to the app with a one-time code.",
			method:   http.MethodPost, path: appSignInPath + "/password", headers: appSignInCookie(), body: `{"username":"alice","password":"pw"}`,
			status: http.StatusOK, assertHeaders: headers, schema: redirect},
		{name: "sign_in_app_with_password_second_factor_required", operationID: "signInAppWithPassword",
			scenario: "The right password of an account with two-step sign-in: the challenge for completeAppSignInSecondFactor.",
			method:   http.MethodPost, path: appSignInPath + "/password", headers: appSignInCookie(), body: `{"username":"twostep","password":"pw"}`,
			status: http.StatusForbidden, assertHeaders: headers, schema: problem},
		{name: "cancel_app_sign_in_ok", operationID: "cancelAppSignIn",
			scenario: "The person stopped: the browser goes back to the app with error=canceled.",
			method:   http.MethodPost, path: appSignInPath + "/cancel", headers: appSignInCookie(),
			status: http.StatusOK, assertHeaders: headers, schema: redirect},
	}
}
