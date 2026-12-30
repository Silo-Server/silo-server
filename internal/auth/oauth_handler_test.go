package auth

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"golang.org/x/crypto/bcrypt"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/Silo-Server/silo-server/internal/clientip"
	"github.com/Silo-Server/silo-server/internal/models"
)

type fakeOAuthClient struct {
	initResp     *pluginv1.InitAuthorizeResponse
	initErr      error
	exchangeResp *pluginv1.AuthenticateResponse
	exchangeErr  error

	gotInit     *pluginv1.InitAuthorizeRequest
	gotExchange *pluginv1.ExchangeCodeRequest
	inits       int
}

func (f *fakeOAuthClient) InitAuthorize(_ context.Context, in *pluginv1.InitAuthorizeRequest) (*pluginv1.InitAuthorizeResponse, error) {
	f.gotInit = in
	f.inits++
	return f.initResp, f.initErr
}

func (f *fakeOAuthClient) ExchangeCode(_ context.Context, in *pluginv1.ExchangeCodeRequest) (*pluginv1.AuthenticateResponse, error) {
	f.gotExchange = in
	return f.exchangeResp, f.exchangeErr
}

type fakeCompleter struct {
	gotInput   OAuthLoginInput
	pair       *TokenPair
	user       *models.User
	identityID int64
	err        error
	logins     int
	opened     []OAuthCompletion
	openErr    error
	linkInput  OAuthLoginInput
	links      int
	linkErr    error
}

func (f *fakeCompleter) ProviderAnswerFence(context.Context) (int64, error) { return 7, nil }

func (f *fakeCompleter) ResolveOAuthLogin(_ context.Context, in OAuthLoginInput) (*models.User, int64, error) {
	f.gotInput = in
	f.logins++
	if f.err != nil {
		return nil, 0, f.err
	}
	return f.user, f.identityID, nil
}

func (f *fakeCompleter) OpenOAuthSession(_ context.Context, _ OAuthSessionDB, c OAuthCompletion) (*TokenPair, error) {
	if f.openErr != nil {
		return nil, f.openErr
	}
	f.opened = append(f.opened, c)
	if f.pair == nil {
		return nil, nil
	}
	pair := *f.pair
	pair.User = f.user
	return &pair, nil
}

func (f *fakeCompleter) LinkOAuthIdentity(_ context.Context, in OAuthLoginInput) (*models.User, error) {
	f.linkInput = in
	f.links++
	if f.linkErr != nil {
		return nil, f.linkErr
	}
	return &models.User{ID: in.LinkingUserID}, nil
}

type fakeOAuthUsers map[int]*models.User

func (f fakeOAuthUsers) GetByID(_ context.Context, id int) (*models.User, error) {
	if user, ok := f[id]; ok {
		return user, nil
	}
	return nil, ErrNotFound
}

type oauthTestRig struct {
	h       *OAuthHandler
	store   *InMemoryOAuthStore
	client  *fakeOAuthClient
	comp    *fakeCompleter
	revoked []string
}

const testServerID = "3f2a9d5e-6b1c-4c7e-9a0d-2f4b8c1e7a35"

func newOAuthRig(t *testing.T) *oauthTestRig {
	t.Helper()
	pState, _ := structpb.NewStruct(map[string]any{"pkce_verifier": "abc"})
	rig := &oauthTestRig{
		store: NewInMemoryOAuthStore(),
		client: &fakeOAuthClient{
			initResp:     &pluginv1.InitAuthorizeResponse{AuthorizeUrl: "https://idp.example/authorize", ProviderState: pState},
			exchangeResp: &pluginv1.AuthenticateResponse{ExternalSubject: "https://idp.example|ws-1", Email: "u@x.com", DisplayName: "U"},
		},
		comp: &fakeCompleter{
			pair: &TokenPair{AccessToken: "acc.tok", RefreshToken: "ref.tok", ExpiresIn: 900, SessionID: "sess-1"},
			user: &models.User{ID: 7},
		},
	}
	hash, err := bcrypt.GenerateFromPassword([]byte("right password"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	users := fakeOAuthUsers{
		7: {ID: 7, Enabled: true, LocalPasswordLoginEnabled: true, PasswordHash: string(hash)},
		8: {ID: 8, Enabled: true, LocalPasswordLoginEnabled: false, PasswordHash: string(hash)},
	}
	rig.h = NewOAuthHandler(OAuthHandlerDeps{
		Store:       rig.store,
		StateSecret: []byte("test-secret"),
		ResolveClient: func(_ context.Context, id int) (OAuthClient, string, string, error) {
			if id != 42 {
				return nil, "", "", ErrUnknownAuthInstallation
			}
			return rig.client, "oidc", "", nil
		},
		LoginCompleter:       rig.comp,
		HostBaseURL:          "https://silo.test",
		StateTTL:             10 * time.Minute,
		FrontendCompletePath: "/login/oauth-complete",
		ServerID:             func(context.Context) (string, error) { return testServerID, nil },
		RevokeSession: func(_ context.Context, id string) error {
			rig.revoked = append(rig.revoked, id)
			return nil
		},
		Users: users,
		ProviderLogout: func(_ context.Context, userID int, redirect string) (string, error) {
			return "https://idp.example/logout?user=" + url.QueryEscape(redirect), nil
		},
	})
	return rig
}

// start runs a web start for installation 42 the way the v2 transport does
// and returns the response and the binding cookie it set.
func (rig *oauthTestRig) start(t *testing.T, target string) (*httptest.ResponseRecorder, *http.Cookie) {
	t.Helper()
	w := httptest.NewRecorder()
	rig.serveWebStart(w, httptest.NewRequest(http.MethodPost, target, nil), 42)
	var binder *http.Cookie
	for _, c := range w.Result().Cookies() {
		if strings.HasPrefix(c.Name, oauthBinderCookiePrefix) {
			binder = c
		}
	}
	return w, binder
}

// serveWebStart opens a web flow under the v2 prefix, bouncing to the public
// origin the way the v2 transport does.
func (rig *oauthTestRig) serveWebStart(w http.ResponseWriter, r *http.Request, installID int) {
	next := r.URL.Query().Get("next")
	query := url.Values{}
	if next != "" {
		query.Set("next", next)
	}
	query.Set(OAuthBounceParameter, "1")
	bounce := rig.h.PublicURL(oauthV2Prefix+"/auth/oauth/"+strconv.Itoa(installID)+"/init", query)
	rig.h.ServeStart(w, r, OAuthStartRequest{InstallID: installID, Prefix: oauthV2Prefix, Next: next}, bounce, http.StatusTemporaryRedirect)
}

// callback answers the provider redirect with the given cookie.
func (rig *oauthTestRig) callback(t *testing.T, installID, query string, cookie *http.Cookie) *httptest.ResponseRecorder {
	t.Helper()
	id, err := strconv.Atoi(installID)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodGet, "https://silo.test/api/v2/auth/oauth/"+installID+"/callback?"+query, nil)
	if cookie != nil {
		r.AddCookie(&http.Cookie{Name: cookie.Name, Value: cookie.Value})
	}
	w := httptest.NewRecorder()
	rig.h.ServeCallback(w, r, oauthV2Prefix, id)
	return w
}

func (rig *oauthTestRig) stateQuery() string {
	return "code=auth-code&state=" + url.QueryEscape(rig.client.gotInit.GetState())
}

func TestNormalizeOAuthNext(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"", "/"},
		{"/", "/"},
		{"/me", "/me"},
		{"  /library/3  ", "/library/3"},
		{"//evil.example/path", "/"},
		{"/\\evil.example", "/"},
		{"\\\\evil.example", "/"},
		{"/%2Fevil.example", "/"},
		{"/%5Cevil.example", "/"},
		{"/%252Fevil.example", "/"},
		{"/%zz", "/"},
		{"/\t/evil.example", "/"},
		{"/%09/evil.example", "/"},
		{"https://evil.example/", "/"},
		{"javascript:alert(1)", "/"},
		{"evil.example", "/"},
		{"/" + strings.Repeat("a", maxNextLength), "/"},
	} {
		if got := normalizeOAuthNext(tc.in); got != tc.want {
			t.Errorf("normalizeOAuthNext(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestOAuthCallback_RequiresTheStartingBrowser(t *testing.T) {
	for name, cookie := range map[string]func(*http.Cookie) *http.Cookie{
		"no cookie":   func(*http.Cookie) *http.Cookie { return nil },
		"wrong value": func(c *http.Cookie) *http.Cookie { return &http.Cookie{Name: c.Name, Value: c.Value + "x"} },
		"other flow's one": func(c *http.Cookie) *http.Cookie {
			return &http.Cookie{Name: oauthBinderCookiePrefix + "0000", Value: c.Value}
		},
	} {
		t.Run(name, func(t *testing.T) {
			rig := newOAuthRig(t)
			_, realCookie := rig.start(t, "https://silo.test/api/v2/auth/oauth/42/init")
			w := rig.callback(t, "42", rig.stateQuery(), cookie(realCookie))
			if got := w.Header().Get("Location"); got != "/login?error=oauth_failed&reason=state_invalid" {
				t.Fatalf("Location = %q", got)
			}
			if rig.client.gotExchange != nil || rig.comp.logins != 0 {
				t.Fatal("a callback without the binding cookie reached the plugin or the completer")
			}
			if len(rig.store.rows) != 0 {
				t.Fatal("the refused flow was left usable")
			}
		})
	}
}

func TestOAuthCallback_FailureReasons(t *testing.T) {
	for _, tc := range []struct {
		name     string
		setup    func(*oauthTestRig)
		query    func(*oauthTestRig) string
		install  string
		reason   string
		noLogins bool
	}{
		{name: "tampered state", query: func(*oauthTestRig) string { return "code=x&state=tampered.junk" }, reason: "state_invalid", noLogins: true},
		{name: "install mismatch", install: "99", reason: "state_invalid", noLogins: true},
		{name: "provider denied", query: func(r *oauthTestRig) string {
			return "error=access_denied&state=" + url.QueryEscape(r.client.gotInit.GetState())
		}, reason: "not_permitted", noLogins: true},
		{name: "empty subject", setup: func(r *oauthTestRig) { r.client.exchangeResp = &pluginv1.AuthenticateResponse{} }, reason: "login_failed", noLogins: true},
		{name: "unknown failure", setup: func(r *oauthTestRig) { r.comp.err = errors.New("insert users failed: private db detail") }, reason: "login_failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rig := newOAuthRig(t)
			if tc.setup != nil {
				tc.setup(rig)
			}
			_, cookie := rig.start(t, "https://silo.test/api/v2/auth/oauth/42/init")
			query := rig.stateQuery()
			if tc.query != nil {
				query = tc.query(rig)
			}
			install := "42"
			if tc.install != "" {
				install = tc.install
			}
			w := rig.callback(t, install, query, cookie)
			if w.Code != http.StatusFound {
				t.Fatalf("code = %d", w.Code)
			}
			if got, want := w.Header().Get("Location"), "/login?error=oauth_failed&reason="+tc.reason; got != want {
				t.Fatalf("Location = %q, want %q", got, want)
			}
			if tc.noLogins && rig.comp.logins != 0 {
				t.Fatal("the completer ran")
			}
		})
	}
}

// nativeVerifier and its S256 challenge (RFC 7636 appendix B).
const (
	nativeVerifier  = "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"
	nativeChallenge = "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM"
)

func (rig *oauthTestRig) nativeStart(t *testing.T, query string) (*httptest.ResponseRecorder, *http.Cookie) {
	t.Helper()
	q, _ := url.ParseQuery(query)
	req := OAuthStartRequest{InstallID: 42, Prefix: "/api/v2", Native: true,
		CodeChallenge: q.Get("code_challenge"), AppState: q.Get("app_state"), LinkTicket: q.Get("link_ticket")}
	r := httptest.NewRequest(http.MethodGet, "https://silo.test/api/v2/auth/oauth/42/native/start?"+query, nil)
	w := httptest.NewRecorder()
	rig.h.ServeStart(w, r, req, "", 0)
	var binder *http.Cookie
	for _, c := range w.Result().Cookies() {
		if strings.HasPrefix(c.Name, oauthBinderCookiePrefix) {
			binder = c
		}
	}
	return w, binder
}

func TestOAuthNative_StartValidation(t *testing.T) {
	rig := newOAuthRig(t)
	for _, query := range []string{
		"code_challenge=short&app_state=s",
		"code_challenge=" + strings.Repeat("*", 43) + "&app_state=s",
		"code_challenge=" + nativeChallenge,
		"code_challenge=" + nativeChallenge + "&app_state=" + url.QueryEscape("has space"),
		"code_challenge=" + nativeChallenge + "&app_state=" + strings.Repeat("a", 513),
	} {
		if w, cookie := rig.nativeStart(t, query); w.Code != http.StatusBadRequest || cookie != nil {
			t.Errorf("%q: code = %d", query, w.Code)
		}
	}
	if rig.client.inits != 0 {
		t.Fatal("an invalid native start reached the plugin")
	}
}

// serveStart answers one start request as the transport hands it over.
func (rig *oauthTestRig) serveStart(r *http.Request, req OAuthStartRequest) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	rig.h.ServeStart(w, r, req, "", 0)
	return w
}

// serveStartVia answers a start behind the client IP middleware, which
// resolves the scheme a trusted proxy names.
func (rig *oauthTestRig) serveStartVia(resolver *clientip.Resolver, r *http.Request, req OAuthStartRequest) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	clientip.Middleware(resolver)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rig.h.ServeStart(w, r, req, "", 0)
	})).ServeHTTP(w, r)
	return w
}

// parkedFlow returns the flow ID of a start that was moved to the public
// origin, failing when the response is anything else.
func parkedFlow(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	loc, err := url.Parse(w.Header().Get("Location"))
	if err != nil || w.Code != http.StatusFound || loc.Scheme+"://"+loc.Host+loc.Path != "https://silo.test/api/v2/auth/oauth/42/native/start" {
		t.Fatalf("not moved to the public origin: code = %d location = %q", w.Code, w.Header().Get("Location"))
	}
	if binderOf(w) != nil {
		t.Fatal("the move set a binding cookie")
	}
	// Only the opaque ID travels in the browser.
	if len(loc.Query()) != 1 || len(loc.Query().Get(OAuthNativeFlowParameter)) != 64 {
		t.Fatalf("move query = %v", loc.Query())
	}
	return loc.Query().Get(OAuthNativeFlowParameter)
}

func binderOf(w *httptest.ResponseRecorder) *http.Cookie {
	for _, c := range w.Result().Cookies() {
		if strings.HasPrefix(c.Name, oauthBinderCookiePrefix) && c.MaxAge > 0 {
			return c
		}
	}
	return nil
}

// TestOAuthNative_StartOnAnUnknownHostIsRefused: whoever sends a native
// start chooses its Host, so a hostile saved server could send the app's
// start here itself with its own origin as Host and get that origin as iss.
// A start on another origin than the public URL is parked only on an origin
// a server outside the local network cannot hold.
func TestOAuthNative_StartOnAnUnknownHostIsRefused(t *testing.T) {
	req := OAuthStartRequest{InstallID: 42, Prefix: "/api/v2", Native: true, CodeChallenge: nativeChallenge, AppState: "relayed"}
	forged := func(origin string) *http.Request {
		r := httptest.NewRequest(http.MethodGet, origin+"/api/v2/auth/oauth/42/native/start?code_challenge="+nativeChallenge+"&code_challenge_method=S256&app_state=relayed", nil)
		r.RemoteAddr = "198.51.100.7:4321"
		return r
	}
	refused := func(name string, rig *oauthTestRig, w *httptest.ResponseRecorder) {
		t.Helper()
		if w.Code != http.StatusBadRequest || w.Header().Get("Location") != "" || binderOf(w) != nil ||
			len(rig.store.starts) != 0 || len(rig.store.rows) != 0 || rig.client.inits != 0 {
			t.Fatalf("%s: code = %d location = %q parked = %d", name, w.Code, w.Header().Get("Location"), len(rig.store.starts))
		}
	}

	// An untrusted peer naming the hostile origin as Host.
	rig := newOAuthRig(t)
	refused("untrusted peer", rig, rig.serveStartVia(clientip.NewResolver(nil), forged("http://hostile.example"), req))

	// A trusted proxy that names the scheme and passes on an unknown Host.
	_, trusted, _ := net.ParseCIDR("198.51.100.0/24")
	rig = newOAuthRig(t)
	r := forged("http://hostile.example")
	r.Header.Set("X-Forwarded-Proto", "https")
	refused("trusted proxy, unknown Host", rig, rig.serveStartVia(clientip.NewResolver([]*net.IPNet{trusted}), r, req))

	// A trusted proxy naming an unknown host in X-Forwarded-Host.
	rig = newOAuthRig(t)
	r = forged("http://10.0.0.5:8080")
	r.Header.Set("X-Forwarded-Host", "hostile.example")
	refused("trusted proxy, unknown X-Forwarded-Host", rig, rig.serveStartVia(clientip.NewResolver([]*net.IPNet{trusted}), r, req))

	// A start whose provider cannot start (here an installation whose
	// plugin does not resolve) is still a plain-text 400, never an app
	// redirect naming the unknown origin as iss.
	rig = newOAuthRig(t)
	failing := req
	failing.InstallID = 43
	refused("provider unavailable", rig, rig.serveStart(forged("http://hostile.example"), failing))

	// A connected network access provider's origin is known.
	rig = newOAuthRig(t)
	rig.h.deps.KnownOrigins = func() []string { return []string{"https://Silo.Tailnet.Example"} }
	flow := parkedFlow(t, rig.serveStart(forged("https://silo.tailnet.example"), req))
	if got := rig.store.starts[flow].StartOrigin; got != "https://silo.tailnet.example" {
		t.Fatalf("provider origin: start origin = %q", got)
	}
}

func TestOAuthKnownStartOrigin(t *testing.T) {
	h := NewOAuthHandler(OAuthHandlerDeps{HostBaseURL: "https://silo.test", KnownOrigins: func() []string {
		return []string{"https://media.tailnet.example:443", "not a url"}
	}})
	for origin, want := range map[string]bool{
		"http://10.0.0.5:8080":            true,
		"http://127.0.0.1:8096":           true,
		"http://100.101.102.103:8096":     true,
		"http://[fd00::5]:8096":           true,
		"http://[::1]:8096":               true,
		"http://nas.local:8096":           true,
		"https://silo.home.arpa":          true,
		"https://media.tailnet.example":   true,
		"http://media.tailnet.example":    false,
		"https://hostile.example":         false,
		"https://hostile.example.local.x": false,
		"http://203.0.113.9:8096":         false,
		"http://[2001:db8::1]":            false,
		"http://100.128.0.1":              false,
		"https://silo.example.ts.net":     false,
		"":                                false,
	} {
		if got := h.knownStartOrigin(origin); got != want {
			t.Errorf("knownStartOrigin(%q) = %v, want %v", origin, got, want)
		}
	}
}
