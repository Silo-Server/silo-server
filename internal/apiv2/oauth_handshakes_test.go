package apiv2

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/models"
)

type handshakePlugin struct {
	init      *pluginv1.InitAuthorizeRequest
	inits     int
	exchange  *pluginv1.ExchangeCodeRequest
	exchanges int
}

func (f *handshakePlugin) InitAuthorize(_ context.Context, in *pluginv1.InitAuthorizeRequest) (*pluginv1.InitAuthorizeResponse, error) {
	f.init = in
	f.inits++
	return &pluginv1.InitAuthorizeResponse{AuthorizeUrl: "https://provider.example/authorize"}, nil
}
func (f *handshakePlugin) ExchangeCode(_ context.Context, in *pluginv1.ExchangeCodeRequest) (*pluginv1.AuthenticateResponse, error) {
	f.exchange = in
	f.exchanges++
	return &pluginv1.AuthenticateResponse{ExternalSubject: "subject"}, nil
}

type handshakeCompleter struct {
	in    auth.OAuthLoginInput
	calls int
}

func (f *handshakeCompleter) ProviderAnswerFence(context.Context) (int64, error) { return 0, nil }

func (f *handshakeCompleter) ResolveOAuthLogin(_ context.Context, in auth.OAuthLoginInput) (*models.User, int64, error) {
	f.in = in
	f.calls++
	return &models.User{ID: 1}, 0, nil
}

func (f *handshakeCompleter) OpenOAuthSession(_ context.Context, _ auth.OAuthSessionDB, c auth.OAuthCompletion) (*auth.TokenPair, error) {
	return &auth.TokenPair{AccessToken: "synthetic-access", RefreshToken: "synthetic-refresh", ExpiresIn: 60, SessionID: "s1", User: &models.User{ID: c.UserID}}, nil
}

func (f *handshakeCompleter) LinkOAuthIdentity(_ context.Context, in auth.OAuthLoginInput) (*models.User, error) {
	panic("unused")
}

type handshakeRig struct {
	h            http.Handler
	deps         Dependencies
	store        *countingOAuthStore
	plugin       *handshakePlugin
	completer    *handshakeCompleter
	callbackMode string
}

func newHandshakeRig(t *testing.T) *handshakeRig {
	t.Helper()
	return newHandshakeRigOnURL(t, "https://silo.example")
}

func newHandshakeRigOnURL(t *testing.T, publicURL string) *handshakeRig {
	t.Helper()
	rig := &handshakeRig{store: &countingOAuthStore{InMemoryOAuthStore: auth.NewInMemoryOAuthStore()}, plugin: new(handshakePlugin), completer: new(handshakeCompleter)}
	svc := auth.NewOAuthHandler(auth.OAuthHandlerDeps{
		Store: rig.store, StateSecret: []byte("synthetic-state-secret"), HostBaseURL: publicURL,
		ResolveClient: func(_ context.Context, id int) (auth.OAuthClient, string, string, error) {
			if id != 3 {
				return nil, "", "", context.Canceled
			}
			return rig.plugin, "fixture", rig.callbackMode, nil
		},
		LoginCompleter: rig.completer,
		ServerID:       func(context.Context) (string, error) { return fixtureServerID, nil },
		RevokeSession:  func(context.Context, string) error { return nil },
	})
	deps := pilotDeps(nil, nil)
	deps.OAuth = svc
	deps.Accounts = fakeAccounts{users: map[int]handlers.UserView{1: {ID: 1, Username: "laura", Email: "laura@example.test", Role: "user", PolicyPermissions: []string{}}}}
	rig.deps = deps
	rig.h = newTestHandler(t, deps)
	return rig
}

// countingOAuthStore counts the flow rows a start inserts.
type countingOAuthStore struct {
	*auth.InMemoryOAuthStore
	inserts int
}

func (s *countingOAuthStore) Insert(ctx context.Context, sess auth.OAuthSession) error {
	s.inserts++
	return s.InMemoryOAuthStore.Insert(ctx, sess)
}

func (rig *handshakeRig) serve(method, target string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, nil)
	req.RemoteAddr = "192.0.2.1:1234"
	req.Header.Set("User-Agent", "Synthetic browser")
	for _, c := range cookies {
		req.AddCookie(&http.Cookie{Name: c.Name, Value: c.Value})
	}
	rec := httptest.NewRecorder()
	rig.h.ServeHTTP(rec, req)
	return rec
}

func binderCookie(t *testing.T, rec *httptest.ResponseRecorder) *http.Cookie {
	t.Helper()
	for _, c := range rec.Result().Cookies() {
		if strings.HasPrefix(c.Name, "silo_oauth_") && c.MaxAge > 0 {
			return c
		}
	}
	t.Fatalf("no binding cookie: %v", rec.Header())
	return nil
}

func TestOAuthBrowserHandshakeV2(t *testing.T) {
	rig := newHandshakeRig(t)
	rec := rig.serve("POST", "https://silo.example"+Prefix+"/auth/oauth/3/init?next=%2Fme")
	if rec.Code != 302 || rec.Header().Get("Location") != "https://provider.example/authorize" || rig.plugin.init.GetRedirectUri() != "https://silo.example/api/v2/auth/oauth/3/callback" {
		t.Fatal(rec.Code, rec.Body.String(), rig.plugin.init)
	}
	cookie := binderCookie(t, rec)
	if cookie.Path != "/api/v2/auth/oauth/3/callback" || !cookie.HttpOnly || !cookie.Secure || cookie.SameSite != http.SameSiteLaxMode {
		t.Fatalf("cookie = %+v", cookie)
	}
	callback := "https://silo.example" + Prefix + "/auth/oauth/3/callback?state=" + url.QueryEscape(rig.plugin.init.GetState()) + "&code=provider-code"

	// Another browser, holding no binding cookie, cannot finish the flow.
	other := newHandshakeRig(t)
	other.serve("POST", "https://silo.example"+Prefix+"/auth/oauth/3/init")
	rec = other.serve("GET", "https://silo.example"+Prefix+"/auth/oauth/3/callback?state="+url.QueryEscape(other.plugin.init.GetState())+"&code=provider-code")
	if rec.Code != 302 || rec.Header().Get("Location") != "/login?error=oauth_failed&reason=state_invalid" || other.completer.calls != 0 {
		t.Fatal(rec.Code, rec.Header(), other.completer.calls)
	}

	rec = rig.serve("GET", callback, cookie)
	location, err := url.Parse(rec.Header().Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	if rec.Code != 302 || location.Path != "/login/oauth-complete" || strings.Contains(location.String(), "synthetic-access") || rig.completer.calls != 1 || rig.completer.in.IP != "192.0.2.1" || rig.plugin.exchange.GetRedirectUri() != rig.plugin.init.GetRedirectUri() {
		t.Fatal(rec.Code, location, rig.completer, rig.plugin.exchange)
	}
	for _, header := range []string{"Cache-Control", "Referrer-Policy"} {
		if rec.Header().Get(header) == "" {
			t.Fatal("missing privacy header")
		}
	}
	code := location.Query().Get("code")
	if code == "" {
		t.Fatal("missing completion code")
	}
	var browser *http.Cookie
	for _, c := range rec.Result().Cookies() {
		if c.Name == auth.OAuthCompletionCookieName && c.Path == Prefix+"/auth/oauth/complete" {
			browser = c
		}
	}
	if browser == nil || !browser.HttpOnly || !browser.Secure || browser.SameSite != http.SameSiteLaxMode {
		t.Fatalf("completion cookie = %+v", browser)
	}
	inBrowser := map[string]string{"Cookie": browser.Name + "=" + browser.Value}
	body, _ := json.Marshal(map[string]string{"code": code, "code_verifier": fixtureNativeVerifier})
	requireProblem(t, do(t, rig.h, http.MethodPost, Prefix+"/auth/oauth/complete", string(body), inBrowser), TypeInvalidGrant)
	// Login CSRF: another browser given the code cannot redeem it.
	body, _ = json.Marshal(map[string]string{"code": code})
	requireProblem(t, do(t, rig.h, http.MethodPost, Prefix+"/auth/oauth/complete", string(body), nil), TypeInvalidGrant)
	rec = do(t, rig.h, http.MethodPost, Prefix+"/auth/oauth/complete", string(body), inBrowser)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"next":"/me"`) || !strings.Contains(rec.Body.String(), "synthetic-access") || !strings.Contains(rec.Body.String(), `"username":"laura"`) {
		t.Fatal(rec.Code, rec.Body.String())
	}
	requireProblem(t, do(t, rig.h, "POST", Prefix+"/auth/oauth/complete", string(body), inBrowser), TypeInvalidToken)
	rec = rig.serve("GET", callback, cookie)
	if rec.Code != 302 || !strings.Contains(rec.Header().Get("Location"), "session_expired") || rig.completer.calls != 1 || rig.plugin.exchanges != 1 {
		t.Fatal(rec.Code, rec.Header(), rig.completer.calls, rig.plugin.exchanges)
	}
}
