package apiv2

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/Silo-Server/silo-server/internal/auth"
)

// addAccountPassword: who may call it and how each refusal reads. The
// account's own login session, as the verified main profile, reaches the
// service with the profile it checked; every other caller is refused before
// it, by the problem type an app acts on. Each service refusal maps to its
// own type. Regression guard: a refused caller setting the shared account's
// password, or a refusal an app cannot tell apart.
func TestAddAccountPassword(t *testing.T) {
	const path = "/api/v2/account/password/add"
	const body = `{"new_password":"margin fossil quench"}`
	locked := with(bearer(householdToken), "X-Profile-Id", "p-primary-locked")
	keys := &fakeAppKeys{}
	settings := &fakeSettings{}
	deps := appKeyDeps(keys)
	accounts := deps.Accounts.(fakeAccounts)
	deps.Accounts, deps.DemoSettings = &accounts, settings
	h := newTestHandler(t, deps)
	run := func(t *testing.T, credentialErr error, households bool, addErr error, demo bool, headers map[string]string, reqBody string) (*httptest.ResponseRecorder, []auth.ActingProfile) {
		t.Helper()
		*keys = fakeAppKeys{enabled: true, credentialErr: credentialErr}
		if households {
			keys.households = twoProfileAdminHouseholds{}
		}
		var added []auth.ActingProfile
		accounts.added, accounts.addErr = &added, addErr
		settings.demo = demo
		return do(t, h, http.MethodPost, path, reqBody, headers), added
	}

	t.Run("the main profile", func(t *testing.T) {
		rec, added := run(t, nil, false, nil, false, with(locked, "X-Profile-Token", "ptok"), body)
		if rec.Code != http.StatusNoContent || len(added) != 1 || added[0].ID != "p-primary-locked" {
			t.Fatalf("%d %s, service got %+v", rec.Code, rec.Body.String(), added)
		}
	})

	for _, tc := range []struct {
		name       string
		headers    map[string]string
		credential error
		households bool
		demo       bool
		body       string
		want       ProblemType
	}{
		{name: "an API key", headers: with(bearer(apiKeyToken), "X-Profile-Id", "p-primary"), want: TypePermissionDenied},
		{name: "an administrator acting as the account", headers: bearer(impersonatedToken), want: TypePermissionDenied},
		{name: "a remote-playback session", headers: bearer(remotePlaybackToken), want: TypePermissionDenied},
		{name: "a session another app or demo sign-in opened", headers: mainProfile(memberToken), credential: auth.ErrSessionNotAllowed, want: TypePermissionDenied},
		{name: "a caller who is not an administrator in demo mode", headers: mainProfile(memberToken), demo: true, want: TypePermissionDenied},
		{name: "another profile", headers: with(bearer(householdToken), "X-Profile-Id", "p-kid"), want: TypeMainProfileRequired},
		{name: "no profile named, not an administrator", headers: bearer(memberToken), want: TypeMainProfileRequired},
		{name: "no profile named, administrator with two profiles", headers: bearer(adminToken), households: true, want: TypeMainProfileRequired},
		{name: "the main profile, PIN unproved", headers: locked, want: TypeProfileVerificationRequired},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reqBody := body
			if tc.body != "" {
				reqBody = tc.body
			}
			rec, added := run(t, tc.credential, tc.households, nil, tc.demo, tc.headers, reqBody)
			requireProblem(t, rec, tc.want)
			if len(added) != 0 {
				t.Fatal("the service ran for a refused request")
			}
		})
	}

	for _, tc := range []struct {
		err  error
		want ProblemType
	}{
		{auth.ErrActingProfileChanged, TypeProfileVerificationRequired},
		{auth.ErrPasswordAlreadySet, TypeConflict},
		{auth.ErrRecentSignInRequired, TypeRecentSignInRequired},
		{auth.PasswordPolicy{}.Check("short"), TypeValidationFailed},
	} {
		t.Run(tc.err.Error(), func(t *testing.T) {
			rec, _ := run(t, nil, false, tc.err, false, mainProfile(memberToken), body)
			p := requireProblem(t, rec, tc.want)
			if tc.want == TypeValidationFailed && (len(p.Errors) != 1 || p.Errors[0].Location != "body.new_password") {
				t.Fatalf("errors = %+v", p.Errors)
			}
		})
	}
}

func TestChangePassword(t *testing.T) {
	deps := pilotDeps(nil, nil)
	var signOuts []bool
	accounts := deps.Accounts.(fakeAccounts)
	accounts.signOuts = &signOuts
	deps.Accounts = accounts
	h := newTestHandler(t, deps)
	const path = "/api/v2/account/password"
	primary := with(bearer(adminToken), "X-Profile-Id", "p-primary")
	rec := do(t, h, http.MethodPost, path, `{"current_password":"pw","new_password":"margin fossil quench"}`, primary)
	if rec.Code != 204 || rec.Body.Len() != 0 {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	// The admin with no profile declared keeps its authority, as on v1.
	if rec = do(t, h, http.MethodPost, path, `{"current_password":"pw","new_password":"margin fossil quench"}`, bearer(adminToken)); rec.Code != 204 {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	// sign_out_other_sessions reaches the service; omitted or false keeps
	// the other sessions, and null is not a value for it.
	for _, body := range []string{
		`{"current_password":"pw","new_password":"margin fossil quench","sign_out_other_sessions":true}`,
		`{"current_password":"pw","new_password":"margin fossil quench","sign_out_other_sessions":false}`,
	} {
		if rec = do(t, h, http.MethodPost, path, body, primary); rec.Code != 204 {
			t.Fatalf("%s: %d %s", body, rec.Code, rec.Body.String())
		}
	}
	if want := []bool{false, false, true, false}; !slices.Equal(signOuts, want) {
		t.Fatalf("signOutOtherSessions = %v, want %v", signOuts, want)
	}
	p := requireProblem(t, do(t, h, http.MethodPost, path, `{"current_password":"pw","new_password":"margin fossil quench","sign_out_other_sessions":null}`, primary), TypeValidationFailed)
	if len(p.Errors) != 1 || p.Errors[0].Location != "body.sign_out_other_sessions" || len(signOuts) != 4 {
		t.Fatalf("errors = %+v, calls = %v", p.Errors, signOuts)
	}
	// Not the primary profile: a member on its own profile, an admin on a
	// secondary profile, an API key, an impersonated session.
	body := `{"current_password":"pw","new_password":"margin fossil quench"}`
	for _, hdr := range []map[string]string{
		with(bearer(memberToken), "X-Profile-Id", "p-owner"), bearer(memberToken),
		with(bearer(adminToken), "X-Profile-Id", "p-owner"), with(bearer(apiKeyToken), "X-Profile-Id", "p-primary"), bearer(impersonatedToken),
	} {
		requireProblem(t, do(t, h, http.MethodPost, path, body, hdr), TypePermissionDenied)
	}
	// An account without local password sign-in is a conflict (v1: 409
	// password_login_disabled).
	requireProblem(t, do(t, h, http.MethodPost, path, `{"current_password":"pw","new_password":"oauth-only"}`, primary), TypeConflict)
	// Class denials: no credential, an expired session, a locked or unknown
	// declared profile.
	requireProblem(t, do(t, h, http.MethodPost, path, body, nil), TypeAuthenticationRequired)
	requireProblem(t, do(t, h, http.MethodPost, path, body, bearer(expiredToken)), TypeSessionExpired)
	requireProblem(t, do(t, h, http.MethodPost, path, body, with(bearer(adminToken), "X-Profile-Id", "p-primary-locked")), TypeProfileVerificationRequired)
	requireProblem(t, do(t, h, http.MethodPost, path, body, with(bearer(adminToken), "X-Profile-Id", "p-missing")), TypeNotFound)
}

// TestChangePasswordRateLimitBucket pins that changePassword, and
// addAccountPassword with it, spend v1's dedicated password_change budget in
// place of the generic authenticated limiter: a bucket limiter that refuses
// answers 429 rate_limited with the limiter's Retry-After, the generic
// limiter is not also charged, and the other authenticated operations keep
// running the generic limiter only.
func TestChangePasswordRateLimitBucket(t *testing.T) {
	for _, op := range []struct {
		path, body string
		// accepted are headers the operation accepts.
		accepted map[string]string
	}{
		{"/api/v2/account/password", `{"current_password":"pw","new_password":"margin fossil quench"}`, with(bearer(adminToken), "X-Profile-Id", "p-primary")},
	} {
		t.Run(op.path, func(t *testing.T) {
			deps := appKeyDeps(&fakeAppKeys{enabled: true})
			var buckets []string
			deps.BucketRateLimit = func(bucket string) func(http.Handler) http.Handler {
				return func(http.Handler) http.Handler {
					return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
						buckets = append(buckets, bucket)
						w.Header().Set("Retry-After", "12")
						w.Header().Set("Content-Type", "application/json")
						w.WriteHeader(http.StatusTooManyRequests)
						_, _ = w.Write([]byte(`{"error":"rate_limit_exceeded","message":"Too many requests.","retry_after":12}`))
					})
				}
			}
			generic := 0
			deps.RateLimit = func(next http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					generic++
					next.ServeHTTP(w, r)
				})
			}
			h := newTestHandler(t, deps)
			primary := with(bearer(adminToken), "X-Profile-Id", "p-primary")
			rec := do(t, h, http.MethodPost, op.path, op.body, primary)
			requireProblem(t, rec, TypeRateLimited)
			if rec.Header().Get("Retry-After") != "12" {
				t.Fatalf("Retry-After = %q", rec.Header().Get("Retry-After"))
			}
			if len(buckets) != 1 || buckets[0] != "password_change" {
				t.Fatalf("buckets = %v", buckets)
			}
			if generic != 0 {
				t.Fatalf("generic limiter charged %d times alongside the bucket", generic)
			}
			// The sibling authenticated operations are unaffected: generic
			// limiter only, no bucket.
			for _, path := range []string{"/api/v2/account/me", "/api/v2/account/password/capability"} {
				if rec := do(t, h, http.MethodGet, path, "", primary); rec.Code != http.StatusOK {
					t.Fatalf("%s: %d %s", path, rec.Code, rec.Body.String())
				}
			}
			if generic != 2 || len(buckets) != 1 {
				t.Fatalf("generic = %d, buckets = %v", generic, buckets)
			}
			// Without a wired bucket limiter the operation falls back to the
			// generic limiter rather than running unlimited.
			deps.BucketRateLimit = nil
			generic = 0
			if rec := do(t, newTestHandler(t, deps), http.MethodPost, op.path, op.body, op.accepted); rec.Code != http.StatusNoContent {
				t.Fatalf("fallback: %d %s", rec.Code, rec.Body.String())
			}
			if generic != 1 {
				t.Fatalf("fallback generic = %d", generic)
			}
		})
	}
}
