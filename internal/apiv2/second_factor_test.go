package apiv2

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/auth"
)

// fakeSecondFactors answers the account's two-step sign-in operations with
// err, or with fixed values, and records what each one got.
type fakeSecondFactors struct {
	enrollment bool
	noPassword bool
	err        error
	calls      []string
	change     auth.SecondFactorChange
	confirmed  auth.TOTPConfirmation
	verified   auth.SecondFactorAnswer
	codes      []string
}

var fixtureSecondFactorAt = time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)

func (f *fakeSecondFactors) EnrollmentEnabled() bool { return f.enrollment }

func (f *fakeSecondFactors) Status(context.Context, *auth.Claims) (auth.SecondFactorStatus, error) {
	f.calls = append(f.calls, "status")
	at := fixtureSecondFactorAt
	return auth.SecondFactorStatus{Enrolled: true, HasPassword: !f.noPassword, PasswordSignIn: !f.noPassword, FreshUntil: &at, TOTPConfirmedAt: &at, RecoveryCodesRemaining: 9, RecoveryCodesCreatedAt: &at}, f.err
}

func (f *fakeSecondFactors) BeginTOTP(_ context.Context, in auth.SecondFactorChange) (auth.TOTPEnrollment, error) {
	f.calls, f.change = append(f.calls, "begin"), in
	return auth.TOTPEnrollment{ID: "setup", Secret: "KEY", URI: "otpauth://totp/x", ExpiresAt: fixtureSecondFactorAt}, f.err
}

func (f *fakeSecondFactors) ConfirmTOTP(_ context.Context, claims *auth.Claims, acting auth.ActingProfile, in auth.TOTPConfirmation) (auth.ConfirmedTOTP, error) {
	f.calls, f.change, f.confirmed = append(f.calls, "confirm"), auth.SecondFactorChange{Claims: claims, Acting: acting}, in
	return auth.ConfirmedTOTP{RecoveryCodes: f.codes, SignInsEnded: len(f.codes) > 0}, f.err
}

func (f *fakeSecondFactors) Verify(_ context.Context, claims *auth.Claims, answer auth.SecondFactorAnswer) (auth.SecondFactorVerification, error) {
	f.calls, f.change, f.verified = append(f.calls, "verify"), auth.SecondFactorChange{Claims: claims}, answer
	return auth.SecondFactorVerification{At: fixtureSecondFactorAt, FreshUntil: fixtureSecondFactorAt.Add(auth.SecondFactorFreshness)}, f.err
}

func (f *fakeSecondFactors) RemoveTOTP(_ context.Context, in auth.SecondFactorChange) error {
	f.calls, f.change = append(f.calls, "remove"), in
	return f.err
}

func (f *fakeSecondFactors) RegenerateRecoveryCodes(_ context.Context, in auth.SecondFactorChange) ([]string, error) {
	f.calls, f.change = append(f.calls, "regenerate"), in
	return f.codes, f.err
}

const secondFactorPath = "/api/v2/account/second-factor"

// secondFactorRoutes are the operations on the account's own two-step
// sign-in, each with a body it accepts.
var secondFactorRoutes = []struct{ method, path, body, call string }{
	{http.MethodGet, secondFactorPath, "", "status"},
	{http.MethodPost, secondFactorPath + "/totp", `{"current_password":"pw"}`, "begin"},
	{http.MethodPost, secondFactorPath + "/totp/confirm", `{"enrollment_id":"setup","code":"123456"}`, "confirm"},
	{http.MethodPost, secondFactorPath + "/totp/remove", `{"current_password":"pw","second_factor":{"method":"totp","code":"123456"}}`, "remove"},
	{http.MethodPost, secondFactorPath + "/recovery-codes", `{"current_password":"pw","second_factor":{"method":"recovery_code","code":"AAAA"}}`, "regenerate"},
}

// TestAccountSecondFactorCallers pins who may read and change an account's
// two-step sign-in: a refused caller never reaches the service.
func TestAccountSecondFactorCallers(t *testing.T) {
	keys, factors, settings := &fakeAppKeys{}, &fakeSecondFactors{}, &fakeSettings{}
	deps := appKeyDeps(keys)
	deps.SecondFactors, deps.DemoSettings = factors, settings
	h := newTestHandler(t, deps)
	locked := with(bearer(householdToken), "X-Profile-Id", "p-primary-locked")
	for _, tc := range []struct {
		name       string
		headers    map[string]string
		credential error
		demo       bool
		want       *ProblemType
	}{
		{name: "the main profile", headers: mainProfile(memberToken)},
		{name: "the main profile with its PIN proved", headers: with(locked, "X-Profile-Token", "ptok")},
		{name: "nobody", want: &TypeAuthenticationRequired},
		{name: "an API key", headers: with(bearer(apiKeyToken), "X-Profile-Id", "p-primary"), want: &TypePermissionDenied},
		{name: "an administrator acting as the account", headers: bearer(impersonatedToken), want: &TypePermissionDenied},
		{name: "a remote-playback session", headers: bearer(remotePlaybackToken), want: &TypePermissionDenied},
		{name: "a session another app or demo sign-in opened", headers: mainProfile(memberToken), credential: auth.ErrSessionNotAllowed, want: &TypePermissionDenied},
		{name: "another profile", headers: with(bearer(householdToken), "X-Profile-Id", "p-kid"), want: &TypeMainProfileRequired},
		{name: "no profile named", headers: bearer(memberToken), want: &TypeMainProfileRequired},
		{name: "the main profile, PIN unproved", headers: locked, want: &TypeProfileVerificationRequired},
		{name: "demo mode", headers: mainProfile(memberToken), demo: true, want: &TypePermissionDenied},
	} {
		for _, route := range secondFactorRoutes {
			if tc.demo && route.method == http.MethodGet {
				continue
			}
			t.Run(tc.name+" "+route.call, func(t *testing.T) {
				*keys = fakeAppKeys{enabled: true, credentialErr: tc.credential}
				*factors, settings.demo = fakeSecondFactors{}, tc.demo
				rec := do(t, h, route.method, route.path, route.body, tc.headers)
				if tc.want != nil {
					requireProblem(t, rec, *tc.want)
					if len(factors.calls) != 0 {
						t.Fatalf("the service ran for a refused caller: %v", factors.calls)
					}
					return
				}
				if rec.Code/100 != 2 || !slices.Equal(factors.calls, []string{route.call}) {
					t.Fatalf("%d %s, calls %v", rec.Code, rec.Body.String(), factors.calls)
				}
				if route.call != "status" && (factors.change.Claims == nil || factors.change.Acting.ID == "") {
					t.Fatalf("the service got no session or profile: %+v", factors.change)
				}
			})
		}
	}
}

// TestAccountSecondFactorCanSetUp: an account is offered a setup only while it
// has a password to prove and demo mode lets the caller make one.
func TestAccountSecondFactorCanSetUp(t *testing.T) {
	factors, settings := &fakeSecondFactors{}, &fakeSettings{}
	deps := appKeyDeps(&fakeAppKeys{enabled: true})
	deps.SecondFactors, deps.DemoSettings = factors, settings
	h := newTestHandler(t, deps)
	for _, tc := range []struct {
		name             string
		noPassword, demo bool
		want             bool
	}{
		{name: "a password", want: true},
		{name: "no password", noPassword: true},
		{name: "a password in demo mode", demo: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			factors.noPassword, settings.demo = tc.noPassword, tc.demo
			rec := do(t, h, http.MethodGet, secondFactorPath, "", mainProfile(memberToken))
			var body struct {
				CanSetUp       *bool   `json:"can_set_up"`
				PasswordSignIn *bool   `json:"password_sign_in"`
				FreshUntil     *string `json:"fresh_until"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || body.CanSetUp == nil || *body.CanSetUp != tc.want {
				t.Fatalf("%d %s, want can_set_up %v (%v)", rec.Code, rec.Body.String(), tc.want, err)
			}
			if body.PasswordSignIn == nil || *body.PasswordSignIn == tc.noPassword || body.FreshUntil == nil {
				t.Fatalf("%s, want password_sign_in %v and fresh_until", rec.Body.String(), !tc.noPassword)
			}
		})
	}
}

// TestAccountSecondFactorProblems pins how each refusal of the service reads,
// and that malformed input is refused before it.
func TestAccountSecondFactorProblems(t *testing.T) {
	factors := &fakeSecondFactors{}
	deps := appKeyDeps(&fakeAppKeys{enabled: true})
	deps.SecondFactors = factors
	h := newTestHandler(t, deps)
	begin, confirm, remove := secondFactorRoutes[1], secondFactorRoutes[2], secondFactorRoutes[3]
	const verify = secondFactorPath + "/verify"
	for _, tc := range []struct {
		name     string
		path     string
		body     string
		err      error
		want     ProblemType
		location string
	}{
		{"wrong password", begin.path, begin.body, auth.ErrCurrentPasswordInvalid, TypeValidationFailed, "body.current_password"},
		{"wrong code", remove.path, remove.body, auth.ErrSecondFactorCodeInvalid, TypeValidationFailed, "body.second_factor.code"},
		{"wrong setup code", confirm.path, confirm.body, auth.ErrSecondFactorCodeInvalid, TypeValidationFailed, "body.code"},
		{"setup gone", confirm.path, confirm.body, auth.ErrSecondFactorEnrollmentGone, TypeNotFound, ""},
		{"enrollment off", begin.path, begin.body, auth.ErrSecondFactorEnrollmentOff, TypeCapabilityDisabled, ""},
		{"password left out", remove.path, `{}`, auth.ErrCurrentPasswordRequired, TypeValidationFailed, "body.current_password"},
		{"no password", begin.path, begin.body, auth.ErrPasswordLoginDisabled, TypeConflict, ""},
		{"nothing to remove", remove.path, remove.body, auth.ErrSecondFactorNotEnrolled, TypeConflict, ""},
		{"too many codes", remove.path, remove.body, &auth.SecondFactorThrottledError{RetryAfter: time.Minute}, TypeRateLimited, ""},
		{"too many passwords", remove.path, remove.body, &auth.SignInThrottledError{RetryAfter: time.Minute}, TypeRateLimited, ""},
		{"profile changed", remove.path, remove.body, auth.ErrActingProfileChanged, TypeProfileVerificationRequired, ""},
		{"an API key that is not the account's", confirm.path, confirm.body, auth.ErrAPIKeyNotFound, TypeValidationFailed, "body.revoke_api_keys"},
		{"wrong code again", verify, `{"method":"totp","code":"1"}`, auth.ErrSecondFactorCodeInvalid, TypeValidationFailed, "body.code"},
		{"nothing to verify", verify, `{"method":"totp","code":"1"}`, auth.ErrSecondFactorNotEnrolled, TypeConflict, ""},
		{"session ended", remove.path, remove.body, auth.ErrSessionRevoked, TypeSessionExpired, ""},
		{"unexpected", remove.path, remove.body, errors.New("boom: secret"), TypeInternalError, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			*factors = fakeSecondFactors{err: tc.err}
			rec := do(t, h, http.MethodPost, tc.path, tc.body, mainProfile(memberToken))
			p := requireProblem(t, rec, tc.want)
			if tc.location != "" && (len(p.Errors) != 1 || p.Errors[0].Location != tc.location) {
				t.Fatalf("errors = %+v", p.Errors)
			}
			if tc.want == TypeRateLimited && rec.Header().Get("Retry-After") != "60" {
				t.Fatalf("Retry-After = %q", rec.Header().Get("Retry-After"))
			}
			if strings.Contains(rec.Body.String(), "boom") {
				t.Fatal("an internal error reached the client")
			}
		})
	}

	t.Run("second factor left out", func(t *testing.T) {
		*factors = fakeSecondFactors{err: &auth.SecondFactorRequiredError{Methods: []auth.SecondFactorMethod{auth.SecondFactorTOTP}}}
		p := requireProblem(t, do(t, h, http.MethodPost, begin.path, begin.body, mainProfile(memberToken)), TypeSecondFactorRequired)
		if factors.change.Answer != nil || p.SecondFactor == nil || p.SecondFactor.Challenge != "" || p.SecondFactor.ExpiresAt != nil || !slices.Equal(p.SecondFactor.Methods, []string{"totp"}) {
			t.Fatalf("answer %+v, second_factor %+v", factors.change.Answer, p.SecondFactor)
		}
	})

	*factors = fakeSecondFactors{}
	for _, tc := range []struct{ path, body string }{
		{begin.path, `{`},
		{begin.path, `{}`},
		{begin.path, `{"current_password":null}`},
		{begin.path, `{"current_password":"pw","second_factor":null}`},
		{remove.path, `null`},
		{remove.path, `{"current_password":null}`},
		{remove.path, `{"current_password":7}`},
		{remove.path, `{"current_password":"` + strings.Repeat("p", 1025) + `"}`},
		{remove.path, `{"current_password":"pw","second_factor":{"method":"sms","code":"1"}}`},
		{remove.path, `{"current_password":"pw","second_factor":{"method":"totp"}}`},
		{remove.path, `{"current_password":"pw","second_factor":{"method":"totp","code":"` + strings.Repeat("1", 65) + `"}}`},
		{confirm.path, `{"enrollment_id":"","code":"1"}`},
		{confirm.path, `{"enrollment_id":"setup","code":"1","revoke_api_keys":null}`},
		{confirm.path, `{"enrollment_id":"setup","code":"1","revoke_api_keys":[12]}`},
		{confirm.path, `{"enrollment_id":"setup","code":"1","revoke_api_keys":["-3"]}`},
		{confirm.path, `{"enrollment_id":"setup","code":"1","revoke_api_keys":["99999999999999999999"]}`},
		{verify, `{`},
		{verify, `null`},
		{verify, `{"method":"sms","code":"1"}`},
		{verify, `{"method":"totp"}`},
		{verify, `{"method":"totp","code":null}`},
		{verify, `{"method":"totp","code":"` + strings.Repeat("1", 65) + `"}`},
	} {
		if rec := do(t, h, http.MethodPost, tc.path, tc.body, mainProfile(memberToken)); rec.Code/100 != 4 {
			t.Errorf("%s %s: %d", tc.path, tc.body, rec.Code)
		}
	}
	if len(factors.calls) != 0 {
		t.Fatalf("the service ran for malformed input: %v", factors.calls)
	}

	// Replacing an app makes no new codes: an empty list, never null.
	rec := do(t, h, http.MethodPost, confirm.path, confirm.body, mainProfile(memberToken))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"recovery_codes":[]`) {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
}

// TestVerifySecondFactor pins who may prove the second step again (any
// profile, unlike changing it) and its answer.
func TestVerifySecondFactor(t *testing.T) {
	keys, factors := &fakeAppKeys{enabled: true}, &fakeSecondFactors{}
	deps := appKeyDeps(keys)
	deps.SecondFactors = factors
	h := newTestHandler(t, deps)
	const path, body = secondFactorPath + "/verify", `{"method":"totp","code":"123456"}`
	for name, headers := range map[string]map[string]string{
		"another profile": with(bearer(householdToken), "X-Profile-Id", "p-kid"), "no profile": bearer(memberToken),
	} {
		*factors = fakeSecondFactors{}
		rec := do(t, h, http.MethodPost, path, body, headers)
		if rec.Code != http.StatusOK || factors.verified.Code != "123456" ||
			!strings.Contains(rec.Body.String(), `"second_factor_at":"2026-03-01T12:00:00.000Z"`) || !strings.Contains(rec.Body.String(), `"fresh_until":"2026-03-01T12:10:00.000Z"`) {
			t.Errorf("%s: %d %s", name, rec.Code, rec.Body.String())
		}
	}
	*factors = fakeSecondFactors{}
	requireProblem(t, do(t, h, http.MethodPost, path, body, nil), TypeAuthenticationRequired)
	requireProblem(t, do(t, h, http.MethodPost, path, body, bearer(apiKeyToken)), TypePermissionDenied)
	requireProblem(t, do(t, h, http.MethodPost, path, body, bearer(impersonatedToken)), TypePermissionDenied)
	if len(factors.calls) != 0 {
		t.Fatalf("the service ran for a refused caller: %v", factors.calls)
	}
}

// TestFreshStepProblem pins that every mapping a guarded operation answers
// with asks for the second step, also when a shared handler wrapped it.
func TestFreshStepProblem(t *testing.T) {
	stale := &auth.FreshSecondFactorRequiredError{Methods: []auth.SecondFactorMethod{auth.SecondFactorTOTP, auth.SecondFactorRecoveryCode}}
	mappers := map[string]func(error) error{
		"service":        func(err error) error { return serviceProblem(err) },
		"device":         func(err error) error { return deviceProblem(err) },
		"account":        func(err error) error { return adminAccountError(err) },
		"app key":        appKeyProblem,
		"app code":       appCodeIssueProblem,
		"admin API key":  func(err error) error { return adminAPIKeyProblem(t.Context(), err) },
		"personal key":   func(err error) error { return personalAPIKeyProblem(t.Context(), err) },
		"password reset": func(err error) error { return passwordResetProblem(err) },
		"sign-in link":   signInLinkProblem,
		"directory link": credentialsLinkProblem,
		"network link":   networkLinkProblem,
		"OAuth link":     linkCompletionProblem,
	}
	for name, mapper := range mappers {
		for _, err := range []error{stale, (&handlers.APIError{Status: 500, Code: "internal_error"}).WithCause(stale)} {
			p, ok := errors.AsType[*Problem](mapper(err))
			if !ok || p.Status != http.StatusForbidden || !strings.HasSuffix(p.Type, "/"+TypeRecentSecondFactorRequired.ID) ||
				p.SecondFactor == nil || !slices.Equal(p.SecondFactor.Methods, []string{"totp", "recovery_code"}) {
				t.Errorf("%s: %+v", name, p)
			}
		}
		if p, ok := errors.AsType[*Problem](mapper(auth.ErrSecondFactorSessionRequired)); !ok || !strings.HasSuffix(p.Type, "/"+TypePermissionDenied.ID) || p.SecondFactor != nil {
			t.Errorf("%s, no session to prove it in: %+v", name, p)
		}
	}
}

type fakeSecondFactorResets struct {
	reset    []int
	delivery string
	err      error
}

func (f *fakeSecondFactorResets) ResetAccountSecondFactor(_ context.Context, id int) (string, error) {
	f.reset = append(f.reset, id)
	return f.delivery, f.err
}

// TestResetAdminUserSecondFactor pins who reaches the reset, malformed
// account ids and its answers.
func TestResetAdminUserSecondFactor(t *testing.T) {
	resets := &fakeSecondFactorResets{delivery: "failed_or_unknown"}
	deps := pilotDeps(nil, nil)
	deps.SecondFactorResets = resets
	h := newTestHandler(t, deps)
	path := func(id string) string { return "/api/v2/admin/users/" + id + "/second-factor/reset" }
	requireProblem(t, do(t, h, http.MethodPost, path("2"), "", nil), TypeAuthenticationRequired)
	requireProblem(t, do(t, h, http.MethodPost, path("2"), "", bearer(memberToken)), TypePermissionDenied)
	for _, id := range []string{"0", "-1", "x", "1.5", "99999999999999999999", "%00"} {
		if rec := do(t, h, http.MethodPost, path(id), "", bearer(adminToken)); rec.Code/100 != 4 {
			t.Errorf("%s: %d", id, rec.Code)
		}
	}
	if len(resets.reset) != 0 {
		t.Fatalf("a refused request reset %v", resets.reset)
	}
	if rec := do(t, h, http.MethodPost, path("2"), "", bearer(adminToken)); rec.Code != http.StatusOK ||
		!strings.Contains(rec.Body.String(), `"delivery_status":"failed_or_unknown"`) || !slices.Equal(resets.reset, []int{2}) {
		t.Fatalf("%d %s, reset %v", rec.Code, rec.Body.String(), resets.reset)
	}
	resets.err = auth.ErrNotFound
	requireProblem(t, do(t, h, http.MethodPost, path("2"), "", bearer(adminToken)), TypeNotFound)
}

// TestLoginSecondFactor pins both steps of a login on the wire: what tells
// the service that the client can complete the second one, the challenge it
// then gets, and how the second step's refusals read.
func TestLoginSecondFactor(t *testing.T) {
	deps := pilotDeps(nil, nil)
	sessions := &fakeSessionService{}
	deps.Sessions = sessions
	h := newTestHandler(t, deps)
	const login, complete = "/api/v2/auth/login", "/api/v2/auth/login/second-factor"

	for body, want := range map[string]bool{
		`{"username":"laura","password":"pw"}`:                       false,
		`{"username":"laura","password":"pw","second_factor":false}`: false,
		`{"username":"laura","password":"pw","second_factor":true}`:  true,
	} {
		if rec := do(t, h, http.MethodPost, login, body, nil); rec.Code != http.StatusOK || sessions.lastLogin.SecondFactor != want {
			t.Fatalf("%s: %d, second factor %v", body, rec.Code, sessions.lastLogin.SecondFactor)
		}
	}
	requireProblem(t, do(t, h, http.MethodPost, login, `{"username":"laura","password":"pw","second_factor":null}`, nil), TypeValidationFailed)

	sessions.err = &auth.SecondFactorRequiredError{Challenge: "the-challenge", Methods: []auth.SecondFactorMethod{auth.SecondFactorTOTP, auth.SecondFactorRecoveryCode}, ExpiresAt: fixtureSecondFactorAt}
	rec := do(t, h, http.MethodPost, login, `{"username":"laura","password":"pw","second_factor":true}`, nil)
	requireProblem(t, rec, TypeSecondFactorRequired)
	var got struct {
		SecondFactor map[string]any `json:"second_factor"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.SecondFactor["challenge"] != "the-challenge" || got.SecondFactor["expires_at"] == nil || len(got.SecondFactor["methods"].([]any)) != 2 {
		t.Fatalf("second_factor = %v", got.SecondFactor)
	}
	if cache := rec.Header().Get("Cache-Control"); !strings.Contains(cache, "no-store") {
		t.Fatalf("Cache-Control = %q", cache)
	}

	const answer = `{"challenge":"the-challenge","method":"totp","code":"123456"}`
	sessions.err = nil
	if rec := do(t, h, http.MethodPost, complete, answer, nil); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"access_token":"acc"`) {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	if in := sessions.lastSecondFactor; in.Challenge != "the-challenge" || in.Answer != (auth.SecondFactorAnswer{Method: auth.SecondFactorTOTP, Code: "123456"}) {
		t.Fatalf("service got %+v", in)
	}
	for _, tc := range []struct {
		err  error
		want ProblemType
	}{
		{auth.ErrSecondFactorChallengeInvalid, TypeChallengeInvalid},
		{auth.ErrSecondFactorCodeInvalid, TypeValidationFailed},
		{&auth.SecondFactorThrottledError{RetryAfter: time.Second}, TypeRateLimited},
	} {
		sessions.err = tc.err
		p := requireProblem(t, do(t, h, http.MethodPost, complete, answer, nil), tc.want)
		if tc.want == TypeValidationFailed && (len(p.Errors) != 1 || p.Errors[0].Location != "body.code") {
			t.Fatalf("errors = %+v", p.Errors)
		}
	}
	sessions.err, sessions.lastSecondFactor = nil, auth.SecondFactorSignIn{}
	for _, body := range []string{
		``, `{}`, `[]`, `{"challenge":"","method":"totp","code":"1"}`, `{"challenge":"c","method":"passkey","code":"1"}`,
		`{"challenge":"c","method":"totp","code":1}`, `{"challenge":"` + strings.Repeat("c", 129) + `","method":"totp","code":"1"}`,
	} {
		if rec := do(t, h, http.MethodPost, complete, body, nil); rec.Code/100 != 4 {
			t.Errorf("%q: %d", body, rec.Code)
		}
	}
	if sessions.lastSecondFactor.Challenge != "" {
		t.Fatal("the service ran for malformed input")
	}
}

// TestSecondFactorCapability pins the switch a client reads before it sends
// second_factor or offers the setup.
func TestSecondFactorCapability(t *testing.T) {
	for _, tc := range []struct {
		name    string
		factors SecondFactorService
		pages   AppSignInService
		want    SecondFactorCapability
	}{
		{"not wired", nil, &fakeAppSignIns{}, SecondFactorCapability{Capability: Capability{State: StateNotConfigured}, Methods: []string{}}},
		{"setup off, no page for apps", &fakeSecondFactors{}, &fakeAppSignIns{unavailable: true}, SecondFactorCapability{Capability: Capability{State: StateAvailable}, SignIn: true, Methods: []string{"totp", "recovery_code"}}},
		{"setup on, nobody enrolled yet", &fakeSecondFactors{enrollment: true}, &fakeAppSignIns{hidden: true}, SecondFactorCapability{Capability: Capability{State: StateAvailable}, SignIn: true, Enrollment: true, AppBrowserSignIn: true, Methods: []string{"totp", "recovery_code"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			deps := pilotDeps(nil, nil)
			deps.SecondFactors, deps.AppSignIns = tc.factors, tc.pages
			rec := do(t, newTestHandler(t, deps), http.MethodGet, "/api/v2/auth/second-factor/capability", "", nil)
			var got SecondFactorCapability
			if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || rec.Code != http.StatusOK {
				t.Fatalf("%d %s", rec.Code, rec.Body.String())
			}
			if got.State != tc.want.State || got.SignIn != tc.want.SignIn || got.Enrollment != tc.want.Enrollment || got.AppBrowserSignIn != tc.want.AppBrowserSignIn || !slices.Equal(got.Methods, tc.want.Methods) {
				t.Fatalf("got %+v, want %+v", got, tc.want)
			}
		})
	}
}

func secondFactorFixtureCases() []fixtureCase {
	const problem = "#/components/schemas/Problem"
	return []fixtureCase{
		{name: "login_second_factor_required", operationID: "login",
			scenario: "The right password of an account with two-step sign-in, from a client that can complete it: the challenge and methods, and no session.",
			method:   http.MethodPost, path: "/api/v2/auth/login", body: `{"username":"twostep","password":"pw","second_factor":true}`,
			status: http.StatusForbidden, assertHeaders: []string{"Content-Type", "Cache-Control"}, schema: problem},
		{name: "login_second_factor_unavailable", operationID: "login",
			scenario: "The right password from such a client, for an account with no authenticator app or recovery code left that works.",
			method:   http.MethodPost, path: "/api/v2/auth/login", body: `{"username":"lostfactors","password":"pw","second_factor":true}`,
			status: http.StatusForbidden, assertHeaders: []string{"Content-Type", "Cache-Control"}, schema: problem},
		{name: "login_second_factor_unsupported", operationID: "login",
			scenario: "The same account from a client that did not send second_factor: the refusal apps from before two-step sign-in handle.",
			method:   http.MethodPost, path: "/api/v2/auth/login", body: `{"username":"twostep","password":"pw"}`,
			status: http.StatusForbidden, assertHeaders: []string{"Content-Type", "Cache-Control"}, schema: problem},
		{name: "complete_login_second_factor_ok", operationID: "completeLoginSecondFactor",
			scenario: "A code from the authenticator app completes the login.",
			method:   http.MethodPost, path: "/api/v2/auth/login/second-factor", body: `{"challenge":"fixture-challenge","method":"totp","code":"492039"}`,
			status: http.StatusOK, assertHeaders: []string{"Content-Type", "Cache-Control"}, schema: "#/components/schemas/TokenPair"},
	}
}
