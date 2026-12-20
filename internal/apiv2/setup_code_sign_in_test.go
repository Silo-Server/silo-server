package apiv2

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/auth"
)

// The capability alone tells an app which redeem to use: app_codes and
// enroll report Silo Sync enrollment, and setup_codes and setup_code_sign_in
// don't depend on it, nor on the app key switch. Demo mode turns setup codes
// off.
func TestAppKeyCapabilitySetupCodeSignIn(t *testing.T) {
	for _, tc := range []struct {
		name                       string
		existingOnly, enabled      bool
		demo                       bool
		appCodes, setup, setupSign bool
	}{
		{name: "sync enrollment on", enabled: true, appCodes: true, setup: true, setupSign: true},
		{name: "sync enrollment off", existingOnly: true, enabled: true, setup: true, setupSign: true},
		{name: "sync enrollment off, switch off", existingOnly: true, setup: true, setupSign: true},
		{name: "demo mode", enabled: true, demo: true, appCodes: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			deps := appKeyDeps(&fakeAppKeys{enabled: tc.enabled, existingOnly: tc.existingOnly})
			deps.DemoSettings = fakeSettings{demo: tc.demo}
			rec := do(t, NewHandler(deps), http.MethodGet, Prefix+"/auth/keys/capability", "", nil)
			var raw map[string]any
			if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil || rec.Code != http.StatusOK {
				t.Fatalf("status %d: %s", rec.Code, rec.Body)
			}
			flag := func(name string) bool { v, _ := raw[name].(bool); return v }
			if flag("app_codes") != tc.appCodes || flag("enroll") != tc.appCodes ||
				flag("setup_codes") != tc.setup || flag("setup_code_sign_in") != tc.setupSign {
				t.Fatalf("capability = %s", rec.Body)
			}
		})
	}
}

// An app trades a setup code for the token pair login answers, with Sync
// enrollment and the app key switch both off; the session records the
// device headers. Every refusal is 404 app_code_invalid, and demo mode
// closes the route before the service runs.
func TestSignInWithAppCode(t *testing.T) {
	keys := &fakeAppKeys{existingOnly: true, setupSignInView: handlers.TokenPairView{
		AccessToken: "access", RefreshToken: "refresh", ExpiresIn: 3600, User: handlers.UserView{ID: 7, Username: "alex"},
	}}
	h := NewHandler(appKeyDeps(keys))
	body := `{"code":"` + testAppCode + `"}`
	rec := do(t, h, http.MethodPost, Prefix+"/auth/app-codes/sign-in", body, map[string]string{
		"X-Silo-Device-Id": "8d2f6a4e-3c1b-4e5f-9a7d-0b1c2d3e4f50", "X-Silo-Device-Name": "Alex's iPhone", "X-Silo-Device-Platform": "ios",
		"User-Agent": "Silo/1.0 (iPhone)",
	})
	var pair TokenPair
	if err := json.Unmarshal(rec.Body.Bytes(), &pair); err != nil || rec.Code != http.StatusOK ||
		pair.AccessToken != "access" || pair.RefreshToken != "refresh" || pair.User.Username != "alex" {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	// The headers reach the service on the context the session is opened
	// under; the name the request carries is its User-Agent, the fallback a
	// password sign-in records.
	if keys.setupSignIn.Code != testAppCode || keys.setupSignIn.DeviceName != "Silo/1.0 (iPhone)" {
		t.Fatalf("service got %+v", keys.setupSignIn)
	}
	if want := (auth.ClientDevice{ID: "8d2f6a4e-3c1b-4e5f-9a7d-0b1c2d3e4f50", Name: "Alex's iPhone", Platform: "ios"}); keys.setupSignInDevice != want {
		t.Fatalf("device = %+v, want %+v", keys.setupSignInDevice, want)
	}

	keys.appCodeErr = auth.ErrAppCodeInvalid
	requireProblem(t, do(t, h, http.MethodPost, Prefix+"/auth/app-codes/sign-in", body, nil), TypeAppCodeInvalid)
	// A provider outage isn't a refusal: the app keeps the code.
	keys.appCodeErr = auth.ErrProviderUnavailable
	requireProblem(t, do(t, h, http.MethodPost, Prefix+"/auth/app-codes/sign-in", body, nil), TypeProviderUnavailable)

	// A demo server's visitors share one account: neither a setup code nor
	// its sign-in is served there, and the service never runs.
	demo := &fakeAppKeys{enabled: true}
	deps := appKeyDeps(demo)
	deps.DemoSettings = fakeSettings{demo: true}
	demoHandler := NewHandler(deps)
	requireProblem(t, do(t, demoHandler, http.MethodPost, Prefix+"/auth/app-codes/sign-in", body, nil), TypeCapabilityDisabled)
	requireProblem(t, do(t, demoHandler, http.MethodPost, Prefix+"/auth/app-codes", `{"purpose":"setup"}`, mainProfile(memberToken)), TypeCapabilityDisabled)
	if demo.calls != 0 {
		t.Fatalf("demo mode reached the service")
	}
}

// Without Sync enrollment a setup code is still issued and previewed, but an
// Open in Silo code is not, the preview answers only setup codes, and an
// administrator asking for a setup code is refused.
func TestSetupCodesWithoutSyncEnrollment(t *testing.T) {
	keys := &fakeAppKeys{existingOnly: true}
	h := NewHandler(appKeyDeps(keys))
	rec := do(t, h, http.MethodPost, Prefix+"/auth/app-codes", `{"purpose":"setup"}`, mainProfile(memberToken))
	var got AppCode
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || rec.Code != http.StatusOK || !got.LinkAllowed || got.ID == "" {
		t.Fatalf("setup code: %d %s", rec.Code, rec.Body)
	}
	requireProblem(t, do(t, h, http.MethodPost, Prefix+"/auth/app-codes", `{}`, mainProfile(memberToken)), TypeCapabilityDisabled)

	keys.appCodePreview = auth.AppCodePreview{AccountName: "alex", ExpiresAt: time.Now().Add(time.Minute)}
	if rec := do(t, h, http.MethodPost, Prefix+"/auth/app-codes/preview", `{"code":"`+testAppCode+`"}`, nil); rec.Code != http.StatusOK || !keys.previewFor.SetupOnly {
		t.Fatalf("preview: %d %s, setup only %v", rec.Code, rec.Body, keys.previewFor.SetupOnly)
	}
	syncOn := &fakeAppKeys{enabled: true, appCodePreview: keys.appCodePreview}
	if rec := do(t, NewHandler(appKeyDeps(syncOn)), http.MethodPost, Prefix+"/auth/app-codes/preview", `{"code":"`+testAppCode+`"}`, nil); rec.Code != http.StatusOK || syncOn.previewFor.SetupOnly {
		t.Fatalf("preview with Sync on: %d %s, setup only %v", rec.Code, rec.Body, syncOn.previewFor.SetupOnly)
	}

	// A server with setup_code_sign_in accepts redeem: never a 422.
	if rec := do(t, h, http.MethodPost, Prefix+"/auth/app-codes/preview", `{"code":"`+testAppCode+`","redeem":"session"}`, nil); rec.Code != http.StatusOK || !keys.previewFor.Session {
		t.Fatalf("session preview with Sync off: %d %s, %+v", rec.Code, rec.Body, keys.previewFor)
	}
	// redeem session previews for the session sign-in whatever Sync says.
	if rec := do(t, NewHandler(appKeyDeps(syncOn)), http.MethodPost, Prefix+"/auth/app-codes/preview", `{"code":"`+testAppCode+`","redeem":"session"}`, nil); rec.Code != http.StatusOK || !syncOn.previewFor.Session {
		t.Fatalf("session preview with Sync on: %d %s, %+v", rec.Code, rec.Body, syncOn.previewFor)
	}
	if rec := do(t, h, http.MethodPost, Prefix+"/auth/app-codes/preview", `{"code":"`+testAppCode+`","redeem":"app_key"}`, nil); rec.Code != http.StatusOK || keys.previewFor.Session || !keys.previewFor.SetupOnly {
		t.Fatalf("app-key preview with Sync off: %d %s, %+v", rec.Code, rec.Body, keys.previewFor)
	}
	requireProblem(t, do(t, h, http.MethodPost, Prefix+"/auth/app-codes/preview", `{"code":"`+testAppCode+`","redeem":"other"}`, nil), TypeValidationFailed)

	keys.appCodeErr = auth.ErrSetupCodeAdministrator
	requireProblem(t, do(t, h, http.MethodPost, Prefix+"/auth/app-codes", `{"purpose":"setup"}`, mainProfile(memberToken)), TypePermissionDenied)
}

// A code traded for a session names that session, which the panel ends with
// "Not you? Remove it".
func TestAppCodeStatusNamesTheSession(t *testing.T) {
	used := time.Now().Add(-time.Minute)
	keys := &fakeAppKeys{existingOnly: true, appCodeStatus: auth.AppCodeStatus{State: auth.AppCodeStateUsed, ExpiresAt: time.Now().Add(time.Minute), UsedAt: &used,
		Session: &auth.AppCodeSession{ID: "4b0f8f7e-9b7e-4f4f-9c55-1c8a3c1f2a10", DeviceName: "Alex's iPhone", Platform: "ios"}}}
	rec := do(t, NewHandler(appKeyDeps(keys)), http.MethodGet, Prefix+"/auth/app-codes/"+testAppCodeHandle, "", bearer(memberToken))
	var status AppCodeStatus
	if err := json.Unmarshal(rec.Body.Bytes(), &status); err != nil || rec.Code != http.StatusOK || status.Device != nil ||
		status.Session == nil || status.Session.ID != "4b0f8f7e-9b7e-4f4f-9c55-1c8a3c1f2a10" || status.Session.DeviceName != "Alex's iPhone" {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
}
