package apiv2

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/appkeys"
	"github.com/Silo-Server/silo-server/internal/auth"
)

// A setup code answers its handle and setup links; the scheme link never
// carries the code, and an administrator's account gets no links at all.
func TestCreateSetupAppCode(t *testing.T) {
	for _, tc := range []struct {
		name      string
		body      string
		admin     bool
		wantLinks bool
	}{
		{"open in silo", `{}`, false, false},
		{"setup", `{"purpose":"setup"}`, false, true},
		{"setup on an administrator's account", `{"purpose":"setup"}`, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			keys := &fakeAppKeys{enabled: true, adminAccount: tc.admin}
			h := NewHandler(appKeyDeps(keys))
			rec := do(t, h, http.MethodPost, Prefix+"/auth/app-codes", tc.body, mainProfile(memberToken))
			if rec.Code != http.StatusOK {
				t.Fatalf("status %d: %s", rec.Code, rec.Body)
			}
			var got AppCode
			if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			if got.ID != testAppCodeHandle {
				t.Errorf("id = %q", got.ID)
			}
			if got.LinkAllowed != tc.wantLinks || (got.Setup != nil) != tc.wantLinks {
				t.Fatalf("link_allowed = %v, setup = %+v", got.LinkAllowed, got.Setup)
			}
			if !tc.wantLinks {
				return
			}
			if strings.Contains(got.Setup.SchemeLink, testAppCode) || !strings.HasPrefix(got.Setup.SchemeLink, "silo://connect?server=") {
				t.Errorf("scheme link = %q", got.Setup.SchemeLink)
			}
		})
	}
	keys := &fakeAppKeys{enabled: true}
	rec := do(t, NewHandler(appKeyDeps(keys)), http.MethodPost, Prefix+"/auth/app-codes", `{"purpose":"other"}`, mainProfile(memberToken))
	requireProblem(t, rec, TypeValidationFailed)
	if keys.calls != 0 {
		t.Fatalf("an unknown purpose reached the service")
	}
}

func TestAppCodeStatusAndPreview(t *testing.T) {
	used := time.Now().Add(-time.Minute)
	keys := &fakeAppKeys{enabled: true,
		appCodeStatus: auth.AppCodeStatus{State: auth.AppCodeStateUsed, ExpiresAt: time.Now().Add(time.Minute), UsedAt: &used,
			Device: &auth.AppCodeDevice{ID: "0c5f1a52-7e0c-4f0e-9f43-2f1f6f0c7d11", Name: "Alex's iPhone", Platform: "ios"}},
		appCodePreview: auth.AppCodePreview{AccountName: "alex", ExpiresAt: time.Now().Add(5 * time.Minute)},
	}
	h := NewHandler(appKeyDeps(keys))
	rec := do(t, h, http.MethodGet, Prefix+"/auth/app-codes/"+testAppCodeHandle, "", map[string]string{"Authorization": "Bearer " + memberToken})
	var status AppCodeStatus
	if err := json.Unmarshal(rec.Body.Bytes(), &status); err != nil || rec.Code != 200 || status.State != "used" || status.UsedAt == nil ||
		status.Device == nil || status.Device.Name != "Alex's iPhone" {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	rec = do(t, h, http.MethodPost, Prefix+"/auth/app-codes/preview", `{"code":"`+testAppCode+`"}`, nil)
	var preview AppCodePreview
	if err := json.Unmarshal(rec.Body.Bytes(), &preview); err != nil || rec.Code != 200 || preview.AccountName != "alex" || preview.ExpiresIn < 290 {
		t.Fatalf("preview %d: %s", rec.Code, rec.Body)
	}
	keys.appCodeErr = auth.ErrAppCodeInvalid
	requireProblem(t, do(t, h, http.MethodPost, Prefix+"/auth/app-codes/preview", `{"code":"`+testAppCode+`"}`, nil), TypeAppCodeInvalid)
	requireProblem(t, do(t, h, http.MethodGet, Prefix+"/auth/app-codes/"+testAppCodeHandle, "", map[string]string{"Authorization": "Bearer " + memberToken}), TypeAppCodeInvalid)
}

// Every server address a phone could reach gets the Play link, private ones
// included (the sign-in spec, decided 21 Dec, replacing D2's default). Only
// an address that names the device it is used on gets none.
func TestSetupLinksForEveryReachableAddress(t *testing.T) {
	for addr, reachable := range map[string]bool{
		"https://media.example.com":           true,
		"https://media.example.com:8443/silo": true,
		"https://203.0.113.7":                 true,
		"http://192.168.1.20:8096":            true,
		"http://10.0.0.5":                     true,
		"http://100.101.102.103":              true,
		"http://[fd12:3456::1]:8096":          true,
		"http://[fe80::1]":                    true,
		"http://169.254.10.20":                true,
		"http://silo:8096":                    true,
		"http://silo.local:8096":              true,
		"https://box.tail1234.ts.net":         true,
		"https://silo.home.arpa":              true,
		"https://silo.lan":                    true,
		"https://silo.internal":               true,
		"http://127.0.0.1:8096":               false,
		"http://[::1]:8096":                   false,
		"http://0.0.0.0:8096":                 false,
		"http://[::]:8096":                    false,
		"http://[::ffff:127.0.0.1]:8096":      false,
		"http://localhost:8096":               false,
		"http://LOCALHOST.:8096":              false,
		"http://silo.localhost:8096":          false,
		"not a url":                           false,
	} {
		links := setupLinksFor(addr, testAppCode, true)
		if got := links.PlayStoreURL != ""; got != reachable {
			t.Errorf("%s: play link = %q, want one %v", addr, links.PlayStoreURL, reachable)
			continue
		}
		if !reachable {
			continue
		}
		u, err := url.Parse(links.PlayStoreURL)
		if err != nil || u.Query().Get("id") != androidPackage {
			t.Fatalf("%s: play url %q", addr, links.PlayStoreURL)
		}
		ref, err := url.ParseQuery(u.Query().Get("referrer"))
		if err != nil || ref.Get("v") != "1" || ref.Get("server") != addr || ref.Get("code") != testAppCode || len(u.Query().Get("referrer")) > 1024 {
			t.Errorf("%s: referrer = %v", addr, ref)
		}
		// The setup link carries the same canonical address and code in its
		// fragment.
		if canonical, err := appkeys.CanonicalServerAddress(addr); err == nil && canonical == addr {
			link, err := appkeys.ParseSetupLink(links.UniversalLink)
			if err != nil || link.Address != addr || link.AppCode != testAppCode {
				t.Errorf("%s: setup link %q = %+v, %v", addr, links.UniversalLink, link, err)
			}
		}
	}
}

// With auth.setup_links off a setup code travels in no link: no setup link
// and no Play link, only the code-free silo:// link.
func TestSetupLinksOff(t *testing.T) {
	links := setupLinksFor("https://media.example.com", testAppCode, false)
	if links.UniversalLink != "" || links.PlayStoreURL != "" || links.SchemeLink == "" || strings.Contains(links.SchemeLink, testAppCode) {
		t.Fatalf("links = %+v", links)
	}
}

// A server address long enough to push the referrer past its 1 KB limit gets
// no Play link; the code-free scheme link stays.
func TestSetupLinksOmitOversizedReferrer(t *testing.T) {
	long := "https://media.example.com/" + strings.Repeat("a", 1000)
	links := setupLinksFor(long, testAppCode, true)
	if links.PlayStoreURL != "" || links.SchemeLink == "" {
		t.Fatalf("links = %+v", links)
	}
}

// A server of the first release with setup codes accepts them but makes none:
// the capability says setup_code_sign_in but not setup_codes, and asking for
// a setup code is 409 capability_disabled, with nothing issued.
func TestSetupCodesAcceptedButNotIssued(t *testing.T) {
	keys := &fakeAppKeys{existingOnly: true, setupCodesNotIssued: true}
	handler := NewHandler(appKeyDeps(keys))
	rec := do(t, handler, http.MethodGet, Prefix+"/auth/keys/capability", "", nil)
	var caps AppKeyCapability
	if err := json.Unmarshal(rec.Body.Bytes(), &caps); err != nil || caps.SetupCodes || !caps.SetupCodeSignIn {
		t.Fatalf("capability: %s; want setup_code_sign_in without setup_codes", rec.Body)
	}
	rec = do(t, handler, http.MethodPost, Prefix+"/auth/app-codes", `{"purpose":"setup"}`, mainProfile(memberToken))
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "capability_disabled") {
		t.Fatalf("createAppCode for a setup code: %d %s; want 409 capability_disabled", rec.Code, rec.Body)
	}
	if keys.calls != 0 {
		t.Errorf("issued %d codes; want none", keys.calls)
	}
}

// A failed auth.setup_links read answers an error before any code exists, so
// no live code is left behind an error.
func TestCreateSetupCodeIssuesNothingWhenTheSettingCantBeRead(t *testing.T) {
	keys := &fakeAppKeys{existingOnly: true, setupLinksErr: errors.New("settings store down")}
	rec := do(t, NewHandler(appKeyDeps(keys)), http.MethodPost, Prefix+"/auth/app-codes", `{"purpose":"setup"}`, mainProfile(memberToken))
	if rec.Code < 500 || keys.calls != 0 {
		t.Fatalf("status %d, issue calls %d: want a 5xx and no code issued", rec.Code, keys.calls)
	}
}

// createAppCode answers a setup code's links from the auth.setup_links
// setting: on, the setup link holds this server and code; off, there is no
// setup link and no Play link.
func TestCreateSetupCodeFollowsTheSetupLinksSetting(t *testing.T) {
	for _, off := range []bool{false, true} {
		keys := &fakeAppKeys{existingOnly: true, setupLinksOff: off}
		rec := do(t, NewHandler(appKeyDeps(keys)), http.MethodPost, Prefix+"/auth/app-codes", `{"purpose":"setup"}`, mainProfile(memberToken))
		var got AppCode
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || rec.Code != http.StatusOK || got.Setup == nil {
			t.Fatalf("setup links off %v: %d %s", off, rec.Code, rec.Body)
		}
		if off {
			if got.Setup.UniversalLink != "" || got.Setup.PlayStoreURL != "" {
				t.Errorf("setup links off: setup = %+v, want no links that carry the code", got.Setup)
			}
			continue
		}
		link, err := appkeys.ParseSetupLink(got.Setup.UniversalLink)
		if err != nil || link.Address != got.ServerAddress || link.AppCode != got.Code {
			t.Errorf("setup link %q = %+v, %v; want %s and the code", got.Setup.UniversalLink, link, err, got.ServerAddress)
		}
	}
}
