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

	"github.com/Silo-Server/silo-server/internal/auth"
)

// fakeSecondFactors answers the account's two-step sign-in operations with
// err, or with fixed values, and records what each one got.
type fakeSecondFactors struct {
	enrollment bool
	err        error
	calls      []string
	change     auth.SecondFactorChange
	confirmed  [2]string
	codes      []string
}

var fixtureSecondFactorAt = time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)

func (f *fakeSecondFactors) EnrollmentEnabled() bool { return f.enrollment }

func (f *fakeSecondFactors) Status(context.Context, int) (auth.SecondFactorStatus, error) {
	f.calls = append(f.calls, "status")
	at := fixtureSecondFactorAt
	return auth.SecondFactorStatus{Enrolled: true, TOTPConfirmedAt: &at, RecoveryCodesRemaining: 9, RecoveryCodesCreatedAt: &at}, f.err
}

func (f *fakeSecondFactors) BeginTOTP(_ context.Context, in auth.SecondFactorChange) (auth.TOTPEnrollment, error) {
	f.calls, f.change = append(f.calls, "begin"), in
	return auth.TOTPEnrollment{ID: "setup", Secret: "KEY", URI: "otpauth://totp/x", ExpiresAt: fixtureSecondFactorAt}, f.err
}

func (f *fakeSecondFactors) ConfirmTOTP(_ context.Context, claims *auth.Claims, acting auth.ActingProfile, id, code string) ([]string, error) {
	f.calls, f.change, f.confirmed = append(f.calls, "confirm"), auth.SecondFactorChange{Claims: claims, Acting: acting}, [2]string{id, code}
	return f.codes, f.err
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

// TestAccountSecondFactorProblems pins how each refusal of the service reads,
// and that malformed input is refused before it.
func TestAccountSecondFactorProblems(t *testing.T) {
	factors := &fakeSecondFactors{}
	deps := appKeyDeps(&fakeAppKeys{enabled: true})
	deps.SecondFactors = factors
	h := newTestHandler(t, deps)
	begin, confirm, remove := secondFactorRoutes[1], secondFactorRoutes[2], secondFactorRoutes[3]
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
		{"no password", begin.path, begin.body, auth.ErrPasswordLoginDisabled, TypeConflict, ""},
		{"nothing to remove", remove.path, remove.body, auth.ErrSecondFactorNotEnrolled, TypeConflict, ""},
		{"too many codes", remove.path, remove.body, &auth.SecondFactorThrottledError{RetryAfter: time.Minute}, TypeRateLimited, ""},
		{"too many passwords", remove.path, remove.body, &auth.SignInThrottledError{RetryAfter: time.Minute}, TypeRateLimited, ""},
		{"profile changed", remove.path, remove.body, auth.ErrActingProfileChanged, TypeProfileVerificationRequired, ""},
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
		{remove.path, `{"current_password":"pw","second_factor":{"method":"sms","code":"1"}}`},
		{remove.path, `{"current_password":"pw","second_factor":{"method":"totp"}}`},
		{remove.path, `{"current_password":"pw","second_factor":{"method":"totp","code":"` + strings.Repeat("1", 65) + `"}}`},
		{confirm.path, `{"enrollment_id":"","code":"1"}`},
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
		want    SecondFactorCapability
	}{
		{"not wired", nil, SecondFactorCapability{Capability: Capability{State: StateNotConfigured}, Methods: []string{}}},
		{"setup off", &fakeSecondFactors{}, SecondFactorCapability{Capability: Capability{State: StateAvailable}, SignIn: true, Methods: []string{"totp", "recovery_code"}}},
		{"setup on", &fakeSecondFactors{enrollment: true}, SecondFactorCapability{Capability: Capability{State: StateAvailable}, SignIn: true, Enrollment: true, Methods: []string{"totp", "recovery_code"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			deps := pilotDeps(nil, nil)
			deps.SecondFactors = tc.factors
			rec := do(t, newTestHandler(t, deps), http.MethodGet, "/api/v2/auth/second-factor/capability", "", nil)
			var got SecondFactorCapability
			if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || rec.Code != http.StatusOK {
				t.Fatalf("%d %s", rec.Code, rec.Body.String())
			}
			if got.State != tc.want.State || got.SignIn != tc.want.SignIn || got.Enrollment != tc.want.Enrollment || !slices.Equal(got.Methods, tc.want.Methods) {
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
