package apiv2

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/clientip"
)

// behindTrustedProxy runs h behind clientip.Middleware, as the API listener
// does, with httptest's default peer (192.0.2.1) as a trusted proxy.
func behindTrustedProxy(t *testing.T, h http.Handler) http.Handler {
	t.Helper()
	trusted, err := clientip.ParseCIDRs("192.0.2.1/32")
	if err != nil {
		t.Fatal(err)
	}
	return clientip.Middleware(clientip.NewResolver(trusted))(h)
}

// TestStartDeviceLoginForwardedOrigin: without a public URL the link names
// the origin the device used, and a client that is not a trusted proxy cannot
// choose its scheme or host with forwarded headers (#2917).
func TestStartDeviceLoginForwardedOrigin(t *testing.T) {
	h := behindTrustedProxy(t, newTestHandler(t, pilotDeps(nil, nil)))
	for _, tc := range []struct {
		name, proto, host, want string
	}{
		{"proto list", "https,http", "", "http://example.com/activate"},
		{"proto and host", "https", "silo.example.test", "http://example.com/activate"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost, "/api/v2/auth/device/start", strings.NewReader(`{}`))
			r.RemoteAddr = "198.51.100.7:1234" // not a trusted proxy
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set("X-Forwarded-Proto", tc.proto)
			if tc.host != "" {
				r.Header.Set("X-Forwarded-Host", tc.host)
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, r)
			if rec.Code != 201 || !contains(rec.Body.String(), `"verification_uri":"`+tc.want+`"`) {
				t.Fatalf("%d %s", rec.Code, rec.Body.String())
			}
		})
	}
}

// TestDecideDeviceLoginRateLimited pins that the three decisions, which take
// a user code, spend the lookup's device_lookup guessing budget in place of
// the generic authenticated limiter.
func TestDecideDeviceLoginRateLimited(t *testing.T) {
	deps := pilotDeps(nil, nil)
	var buckets []string
	deps.BucketRateLimit = func(bucket string) func(http.Handler) http.Handler {
		return func(http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				buckets = append(buckets, bucket)
				w.Header().Set("Retry-After", "30")
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte(`{"error":"rate_limit_exceeded","message":"Too many requests."}`))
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
	body := `{"code":"4821-7730"}`
	requireProblem(t, do(t, h, http.MethodPost, "/api/v2/auth/device/approve", body, bearer(memberToken)), TypeRateLimited)
	requireProblem(t, do(t, h, http.MethodPost, "/api/v2/auth/device/deny", body, bearer(memberToken)), TypeRateLimited)
	requireProblem(t, do(t, h, http.MethodPost, "/api/v2/auth/device/approve-handoff", body, with(bearer(memberToken), "X-Profile-Id", "p-owner")), TypeRateLimited)
	if len(buckets) != 3 || buckets[0] != "device_lookup" || buckets[1] != "device_lookup" || buckets[2] != "device_lookup" {
		t.Fatalf("buckets = %v", buckets)
	}
	if generic != 0 {
		t.Fatalf("generic limiter charged %d times alongside the bucket", generic)
	}
}

// TestQuickConnectLookupNeedsSession: a six-digit Quick Connect code is looked
// up only for the account's own signed-in session, which the public lookup
// reads without requiring: a missing, expired or API-key credential is 401 for
// every six-digit code, so a client refreshes instead of reading the code as
// unknown, and an impersonation session is 403. Decisions pass the deciding
// account, and the request is approved for a profile through approve-handoff.
func TestQuickConnectLookupNeedsSession(t *testing.T) {
	h := newTestHandler(t, pilotDeps(nil, nil))
	for _, hdr := range []map[string]string{nil, bearer(expiredToken), bearer(apiKeyToken)} {
		for _, code := range []string{"482177", "999999"} {
			requireProblem(t, do(t, h, http.MethodGet, "/api/v2/auth/device?code="+code, "", hdr), TypeAuthenticationRequired)
		}
	}
	requireProblem(t, do(t, h, http.MethodGet, "/api/v2/auth/device?code=482177", "", bearer(impersonatedToken)), TypePermissionDenied)
	rec := do(t, h, http.MethodGet, "/api/v2/auth/device?code=482177", "", bearer(memberToken))
	if rec.Code != 200 || !contains(rec.Body.String(), `"client_purpose":"jellyfin_quick_connect"`) {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	// An eight-digit code still needs nothing, and a bad token doesn't hurt it.
	if rec := do(t, h, http.MethodGet, "/api/v2/auth/device?code=4821-7730", "", bearer(expiredToken)); rec.Code != 200 {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	owner := with(bearer(memberToken), "X-Profile-Id", "p-owner")
	rec = do(t, h, http.MethodPost, "/api/v2/auth/device/approve-handoff", `{"code":"482177"}`, owner)
	if rec.Code != 200 || rec.Body.String() != `{"status":"approved"}`+"\n" {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	requireProblem(t, do(t, h, http.MethodPost, "/api/v2/auth/device/approve", `{"code":"482177"}`, bearer(memberToken)), TypeConflict)
	if rec := do(t, h, http.MethodPost, "/api/v2/auth/device/deny", `{"code":"482177"}`, bearer(memberToken)); rec.Code != 200 {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
}

// TestDeviceLoginSessionBinding: start accepts only a well-formed binding,
// the lookup shows a request's binding to the approver, and a bound request
// is polled only with its secret; anything else is 403
// device_binding_mismatch. The capability document advertises it.
func TestDeviceLoginSessionBinding(t *testing.T) {
	h := newTestHandler(t, pilotDeps(nil, nil))
	if rec := do(t, h, http.MethodGet, "/api/v2/auth/device/capability", "", nil); rec.Code != 200 || !contains(rec.Body.String(), `"session_binding":true`) {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	if rec := do(t, h, http.MethodPost, "/api/v2/auth/device/start", `{"binding":"`+fakeBinding+`"}`, nil); rec.Code != 201 {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	// An empty binding is malformed like any other, not a way to say
	// "unbound": only omitting the member starts an unbound request.
	for _, binding := range []string{"", fakeBinding[:42], fakeBinding + "=", fakeBinding[:42] + "+", strings.Repeat("A", 44)} {
		p := requireProblem(t, do(t, h, http.MethodPost, "/api/v2/auth/device/start", `{"binding":"`+binding+`"}`, nil), TypeValidationFailed)
		if len(p.Errors) != 1 || p.Errors[0].Location != "body.binding" {
			t.Fatalf("binding %q: errors = %+v", binding, p.Errors)
		}
	}

	rec := do(t, h, http.MethodGet, "/api/v2/auth/device?code=1357-2468", "", nil)
	if rec.Code != 200 || !contains(rec.Body.String(), `"binding":"`+fakeBinding+`"`) {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}

	for _, body := range []string{`{"device_code":"dev-bound"}`, `{"device_code":"dev-bound","binding_secret":"` + fakeBinding + `"}`} {
		p := requireProblem(t, do(t, h, http.MethodPost, "/api/v2/auth/device/poll", body, nil), TypeDeviceBindingMismatch)
		if p.Status != http.StatusForbidden {
			t.Fatalf("%s: status = %d", body, p.Status)
		}
	}
	// An oversized secret is refused before it is decoded or hashed.
	p := requireProblem(t, do(t, h, http.MethodPost, "/api/v2/auth/device/poll", `{"device_code":"dev-bound","binding_secret":"`+strings.Repeat("A", 65)+`"}`, nil), TypeValidationFailed)
	if len(p.Errors) != 1 || p.Errors[0].Location != "body.binding_secret" {
		t.Fatalf("oversized secret: errors = %+v", p.Errors)
	}
	rec = do(t, h, http.MethodPost, "/api/v2/auth/device/poll", `{"device_code":"dev-bound","binding_secret":"`+fakeBindingSecret+`"}`, nil)
	if rec.Code != 200 || !contains(rec.Body.String(), `"status":"approved"`) || !contains(rec.Body.String(), `"access_token":"acc"`) {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	// A secret sent for an unbound request is ignored.
	rec = do(t, h, http.MethodPost, "/api/v2/auth/device/poll", `{"device_code":"dev-pending","binding_secret":"`+fakeBindingSecret+`"}`, nil)
	if rec.Code != 200 || !contains(rec.Body.String(), `"status":"pending"`) {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
}

// TestDevicePreapprovalOperations: approving in advance, listing and
// revoking act for the account holder, so each refuses an API key, a session
// an administrator opened as the account, and a remote-playback handoff
// (the middleware stops the handoff before the operation; the operation
// refuses the others). A pre-approved request whose code spent its
// wrong-secret budget polls as 429 with Retry-After.
func TestDevicePreapprovalOperations(t *testing.T) {
	h := newTestHandler(t, pilotDeps(nil, nil))
	create := `{"device_name":"Living room TV","device_platform":"tvos","binding":"` + fakeBinding + `"}`
	ops := []struct{ method, path, body string }{
		{http.MethodPost, "/api/v2/auth/device/preapprove", create},
		{http.MethodGet, "/api/v2/auth/device/preapprovals", ""},
		{http.MethodDelete, "/api/v2/auth/device/preapprovals/" + fakePreapprovalID, ""},
	}
	for _, caller := range []struct {
		name string
		hdr  map[string]string
	}{
		{"api key", with(bearer(apiKeyToken), "X-Profile-Id", "p-primary")},
		{"admin acting as the account", bearer(impersonatedToken)},
		{"remote-playback session", bearer(remotePlaybackToken)},
	} {
		for _, op := range ops {
			t.Run(caller.name+" "+op.method+" "+op.path, func(t *testing.T) {
				requireProblem(t, do(t, h, op.method, op.path, op.body, caller.hdr), TypePermissionDenied)
			})
		}
	}
	// Approving in advance is lasting access to the shared account, so it
	// takes the household's main profile, verified when it has a PIN, as
	// enrolling a key does. Listing and revoking keep no profile rule.
	for _, caller := range []struct {
		name string
		hdr  map[string]string
		want ProblemType
	}{
		{"no profile named", bearer(memberToken), TypeMainProfileRequired},
		{"secondary profile", with(bearer(householdToken), "X-Profile-Id", "p-kid"), TypeMainProfileRequired},
		{"main profile with a PIN, unverified", with(bearer(householdToken), "X-Profile-Id", "p-primary-locked"), TypeProfileVerificationRequired},
	} {
		t.Run(caller.name, func(t *testing.T) {
			requireProblem(t, do(t, h, http.MethodPost, "/api/v2/auth/device/preapprove", create, caller.hdr), caller.want)
		})
	}
	// A session that may not approve in advance is told so whatever profile
	// it names, not sent to switch profile first.
	held := pilotDeps(nil, nil)
	devices := fixtureDevices()
	devices.manageErr = auth.ErrSessionNotAllowed
	held.Devices = devices
	requireProblem(t, do(t, newTestHandler(t, held), http.MethodPost, "/api/v2/auth/device/preapprove", create, with(bearer(householdToken), "X-Profile-Id", "p-kid")), TypePermissionDenied)
	// A demo server's visitors share one account: none leaves a 30-day
	// sign-in on it, and the capability says so.
	demoDeps := pilotDeps(nil, nil)
	demoDeps.DemoSettings = fakeSettings{demo: true}
	demo := newTestHandler(t, demoDeps)
	requireProblem(t, do(t, demo, http.MethodPost, "/api/v2/auth/device/preapprove", create, mainProfile(memberToken)), TypePermissionDenied)
	if rec := do(t, demo, http.MethodGet, "/api/v2/auth/device/capability", "", nil); rec.Code != http.StatusOK || !contains(rec.Body.String(), `"preapprove":false`) {
		t.Fatalf("demo capability: %d %s", rec.Code, rec.Body.String())
	}
	// The route hands the operation the profile it checked, and a profile
	// that changed before the operation locked the account is verified again.
	changed := `{"device_name":"` + fakePreapprovalChangedName + `","binding":"` + fakeBinding + `"}`
	requireProblem(t, do(t, h, http.MethodPost, "/api/v2/auth/device/preapprove", changed, mainProfile(memberToken)), TypeProfileVerificationRequired)
	// The account's own session as the main profile: created, listed, revoked.
	rec := do(t, h, http.MethodPost, "/api/v2/auth/device/preapprove", create, mainProfile(memberToken))
	if rec.Code != http.StatusCreated || !contains(rec.Body.String(), `"device_code":"dev-preapproved"`) {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	rec = do(t, h, http.MethodGet, "/api/v2/auth/device/preapprovals", "", bearer(memberToken))
	if rec.Code != http.StatusOK || contains(rec.Body.String(), "device_code") || !contains(rec.Body.String(), `"binding":"`+fakeBinding+`"`) {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	if rec := do(t, h, http.MethodDelete, "/api/v2/auth/device/preapprovals/"+fakePreapprovalID, "", bearer(memberToken)); rec.Code != http.StatusNoContent {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	// Over the per-account cap.
	requireProblem(t, do(t, h, http.MethodPost, "/api/v2/auth/device/preapprove",
		`{"device_name":"`+fakePreapprovalLimitName+`","binding":"`+fakeBinding+`"}`, mainProfile(memberToken)), TypeConflict)
	// No binding, no pre-approval.
	p := requireProblem(t, do(t, h, http.MethodPost, "/api/v2/auth/device/preapprove", `{"device_name":"TV"}`, mainProfile(memberToken)), TypeValidationFailed)
	if len(p.Errors) != 1 || p.Errors[0].Location != "body.binding" {
		t.Fatalf("errors = %+v", p.Errors)
	}
	rec = do(t, h, http.MethodPost, "/api/v2/auth/device/poll", `{"device_code":"dev-locked","binding_secret":"BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB"}`, nil)
	if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") == "" {
		t.Fatalf("%d %v %s", rec.Code, rec.Header(), rec.Body.String())
	}
}

func contains(s, sub string) bool { return strings.Contains(s, sub) }
