package apiv2

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/netaccess"
)

// A packaged TV app's page (file://, so Origin null) calls the API with its
// own bearer token: the preflight is answered before any credential is read,
// and every answer, a refusal or a recovered panic included, is readable.
func TestCrossOriginPagesReadEveryAnswer(t *testing.T) {
	h := newTestHandler(t, pilotDeps(nil, nil))
	page := map[string]string{"Origin": "null"}
	requireReadable := func(name string, rec *httptest.ResponseRecorder) {
		t.Helper()
		if rec.Header().Get("Access-Control-Allow-Origin") != "*" || rec.Header().Get("Access-Control-Allow-Credentials") != "" ||
			!strings.Contains(rec.Header().Get("Access-Control-Expose-Headers"), "Retry-After") {
			t.Fatalf("%s: %d %v", name, rec.Code, rec.Header())
		}
	}

	preflight := do(t, h, http.MethodOptions, Prefix+"/libraries", "", with(with(page,
		"Access-Control-Request-Method", "GET"), "Access-Control-Request-Headers", "authorization, x-profile-id, x-profile-token"))
	if preflight.Code != http.StatusNoContent || preflight.Header().Get("Access-Control-Allow-Origin") != "*" ||
		preflight.Header().Get("Access-Control-Allow-Headers") != "authorization, x-profile-id, x-profile-token" ||
		!strings.Contains(preflight.Header().Get("Access-Control-Allow-Methods"), http.MethodGet) ||
		preflight.Header().Get("Access-Control-Allow-Credentials") != "" {
		t.Fatalf("preflight: %d %v", preflight.Code, preflight.Header())
	}

	// A page must not tell the server where its request came from: the
	// browser refuses the request when a header it asked for is not granted.
	spoof := do(t, h, http.MethodOptions, Prefix+"/auth/login", "", with(with(page,
		"Access-Control-Request-Method", "POST"), "Access-Control-Request-Headers", "content-type, *, X-Forwarded-Host, x-forwarded-for, forwarded, x-real-ip, x-silo-ingress-token"))
	if got := spoof.Header().Get("Access-Control-Allow-Headers"); got != "content-type" {
		t.Fatalf("forwarding headers granted: %q", got)
	}

	ok := do(t, h, http.MethodGet, Prefix+"/account/password/capability", "", with(bearer(memberToken), "Origin", "null"))
	if ok.Code != http.StatusOK {
		t.Fatalf("account: %d %s", ok.Code, ok.Body.String())
	}
	requireReadable("account", ok)
	requireReadable("signed out", requireProblemResponse(t, do(t, h, http.MethodGet, Prefix+"/libraries", "", page), TypeAuthenticationRequired))
	requireReadable("unknown path", requireProblemResponse(t, do(t, h, http.MethodGet, Prefix+"/no-such-operation", "", page), TypeNotFound))
	requireReadable("panic", requireProblemResponse(t, do(t, sharedTransportHandler(), http.MethodGet, Prefix+"/probe/panic", "", page), TypeInternalError))

	// An OPTIONS that is not a preflight is routed like any other method.
	requireProblem(t, do(t, h, http.MethodOptions, Prefix+"/libraries", "", nil), TypeMethodNotAllowed)
	// A plugin answers for its own mount.
	if rec := do(t, h, http.MethodOptions, Prefix+"/plugin-content/plugins/7/page", "", with(page, "Access-Control-Request-Method", "GET")); rec.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Fatalf("plugin mount got CORS: %d %v", rec.Code, rec.Header())
	}
}

// Operations that act on what the request itself is, rather than on a
// credential it carries, grant no CORS: a browser sends a page's JSON request
// to them only from the server's own origin. A request whose Fetch Metadata
// names another site is refused before anything else runs; native clients
// send none.
func TestSameOriginOperationsRefuseOtherOrigins(t *testing.T) {
	setup := `{"username":"admin","email":"admin@example.test","password":"correct horse battery staple","create_default_profile":true}`
	link := `{"installation_id":"5","password":"right password"}`
	for _, tc := range []struct {
		name       string
		handler    func() http.Handler
		path, body string
		headers    map[string]string
		allowed    int
	}{
		{"setup", func() http.Handler { return newTestHandler(t, pilotDeps(nil, nil)) }, "/auth/setup", setup, nil, http.StatusCreated},
		{"network sign-in", func() http.Handler {
			return newTestHandler(t, networkSignInDeps(&fakeSessionService{networkPeer: true}))
		}, "/auth/network/5/sign-in", `{}`, nil, http.StatusOK},
		{"network link", func() http.Handler { return newTestHandler(t, externalSignInDeps(&fakeExternalSignIn{})) }, "/account/identities/link-network", link, bearer(memberToken), http.StatusCreated},
	} {
		t.Run(tc.name, func(t *testing.T) {
			preflight := do(t, tc.handler(), http.MethodOptions, Prefix+tc.path, "", map[string]string{
				"Origin": "null", "Access-Control-Request-Method": "POST", "Access-Control-Request-Headers": "content-type",
			})
			if preflight.Header().Get("Access-Control-Allow-Origin") != "" || preflight.Code < http.StatusBadRequest {
				t.Fatalf("preflight granted: %d %v", preflight.Code, preflight.Header())
			}
			crossSite := do(t, tc.handler(), http.MethodPost, Prefix+tc.path, tc.body, merge(tc.headers, map[string]string{"Sec-Fetch-Site": "cross-site", "Origin": "https://pages.example.test"}))
			requireProblem(t, crossSite, TypePermissionDenied)
			if crossSite.Header().Get("Access-Control-Allow-Origin") != "" {
				t.Fatalf("answer carries CORS: %v", crossSite.Header())
			}
			for _, origin := range []map[string]string{nil, {"Sec-Fetch-Site": "same-origin", "Origin": "http://example.com"}} {
				if rec := do(t, tc.handler(), http.MethodPost, Prefix+tc.path, tc.body, merge(tc.headers, origin)); rec.Code != tc.allowed {
					t.Fatalf("%v: %d %s, want %d", origin, rec.Code, rec.Body.String(), tc.allowed)
				}
			}
		})
	}
}

// A page on another origin learns nothing about the device that sent the
// request: the network provider and its owner's name stay off the list.
func TestListAuthProvidersHidesNetworkIdentityFromOtherOrigins(t *testing.T) {
	h := throughOverlay(newTestHandler(t, networkSignInDeps(&fakeSessionService{networkPeer: true})))
	for _, tc := range []struct {
		headers map[string]string
		listed  bool
	}{
		{nil, true},
		{map[string]string{"Sec-Fetch-Site": "same-origin"}, true},
		{map[string]string{"Sec-Fetch-Site": "cross-site", "Origin": "https://pages.example.test"}, false},
		{map[string]string{"Origin": "null"}, false},
	} {
		rec := do(t, h, http.MethodGet, Prefix+"/auth/providers", "", tc.headers)
		var out AuthProviderCollection
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &out) != nil {
			t.Fatal(rec.Code, rec.Body.String())
		}
		listed := false
		for _, p := range out.Items {
			listed = listed || p.Mode == auth.ProviderModeNetwork
		}
		if listed != tc.listed || (!tc.listed && strings.Contains(rec.Body.String(), "Laura")) {
			t.Fatalf("%v: network provider listed=%v, want %v: %s", tc.headers, listed, tc.listed, rec.Body.String())
		}
	}
}

// throughOverlay serves h as a network access provider's listener would: the
// request arrives on that provider's path, from one of its peers.
func throughOverlay(h http.Handler) http.Handler {
	path := netaccess.Path{Provider: "tailscale", InstallationID: 5, Peer: netip.MustParseAddr("100.64.0.7")}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.ServeHTTP(w, r.WithContext(netaccess.WithPath(r.Context(), path)))
	})
}

func merge(maps ...map[string]string) map[string]string {
	out := map[string]string{}
	for _, m := range maps {
		for k, v := range m {
			out[k] = v
		}
	}
	return out
}
