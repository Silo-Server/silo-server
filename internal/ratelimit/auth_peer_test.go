package ratelimit

import (
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/Silo-Server/silo-server/internal/clientip"
)

// newAuthLimitMiddleware returns middleware whose auth budgets run on the
// in-memory limiter.
func newAuthLimitMiddleware(t *testing.T) *Middleware {
	t.Helper()
	perKey := NewMemoryLimiter()
	t.Cleanup(perKey.Close)
	mw := NewMiddleware(perKey, NewMemoryLimiter(), nil, true)
	t.Cleanup(mw.global.Close)
	mw.cfg = DefaultConfig()
	return mw
}

// loginThroughResolver sends POST /auth/login through the real client IP
// middleware with the default trusted proxy list, from the given transport
// peer and X-Forwarded-For value, and returns the status.
func loginThroughResolver(t *testing.T, mw *Middleware) func(peer, forwardedFor string) int {
	t.Helper()
	trusted, err := clientip.ParseCIDRs(clientip.DefaultTrustedProxies)
	if err != nil {
		t.Fatal(err)
	}
	handler := clientip.Middleware(clientip.NewResolver(trusted))(
		mw.AuthEndpointHandler("login")(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
		})))
	return func(peer, forwardedFor string) int {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", nil)
		req.RemoteAddr = peer + ":40000"
		if forwardedFor != "" {
			req.Header.Set("X-Forwarded-For", forwardedFor)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec.Code
	}
}

// randomPrivatePeer returns a trusted proxy address. Random addresses keep
// Redis counters, which outlive a run by up to two minutes, apart between runs.
func randomPrivatePeer() string {
	return fmt.Sprintf("10.%d.%d.%d", rand.IntN(256), rand.IntN(256), 1+rand.IntN(254))
}

// randomClientNet returns the first two octets of a random public /16 to draw
// client addresses from.
func randomClientNet() string {
	return fmt.Sprintf("%d.%d", 100+rand.IntN(26), rand.IntN(256))
}

// A client whose connection comes from a private address is a trusted proxy by
// default, so it can name a different client in X-Forwarded-For on every
// request. Each name gets a fresh per-client login budget; the peer's shared
// budget must still stop the run.
func TestAuthEndpointHandlerCapsForwardedForRotationPerPeer(t *testing.T) {
	mw := newAuthLimitMiddleware(t)
	login := loginThroughResolver(t, mw)
	peer := randomPrivatePeer()
	clients := randomClientNet()

	allowed := 0
	const attempts = 600
	for i := range attempts {
		if login(peer, fmt.Sprintf("%s.%d.%d", clients, i/250, 1+i%250)) != http.StatusTooManyRequests {
			allowed++
		}
	}

	t.Logf("rotating X-Forwarded-For from one peer: %d of %d login attempts allowed", allowed, attempts)
	ep := mw.cfg.AuthEndpoints["login"]
	// Redis counts in fixed minute windows, so a run that straddles a
	// boundary may see two windows of the peer's per-minute budget.
	if limit := 2 * authPeerBudgetMultiplier * ep.RequestsPerMinute; allowed < ep.Burst || float64(allowed) > limit {
		t.Fatalf("allowed = %d, want between %d and %g", allowed, ep.Burst, limit)
	}
}

// The listener reports a link-local proxy with its zone. A trusted one must
// still spend the budget its forwarded clients share.
func TestAuthEndpointHandlerCapsZonedLinkLocalPeer(t *testing.T) {
	trusted, err := clientip.ParseCIDRs("fe80::/10")
	if err != nil {
		t.Fatal(err)
	}
	perKey := &recordingLimiter{}
	mw := NewMiddleware(perKey, &recordingLimiter{}, nil, true)
	mw.cfg = DefaultConfig()
	handler := clientip.Middleware(clientip.NewResolver(trusted))(
		mw.AuthEndpointHandler("login")(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})))
	req := httptest.NewRequest(http.MethodPost, "/auth/login", nil)
	req.RemoteAddr = "[fe80::1%eth0]:40000"
	req.Header.Set("X-Forwarded-For", "203.0.113.10")

	handler.ServeHTTP(httptest.NewRecorder(), req)

	want := []string{"ip:203.0.113.10", "authip:203.0.113.10:login", "authpeer:fe80::1:login"}
	if !slices.Equal(perKey.keys, want) {
		t.Fatalf("per-key limiter keys = %#v, want %#v", perKey.keys, want)
	}
}

// A client over its own budget must not spend the budget it shares with the
// other clients behind its proxy, and a request the peer budget rejects must
// not spend the global one.
func TestAuthEndpointHandlerRejectionsDoNotSpendWiderBudgets(t *testing.T) {
	tests := []struct {
		denied string
		want   []string
	}{
		{denied: "ip:203.0.113.10", want: []string{"ip:203.0.113.10"}},
		{denied: "authip:203.0.113.10:login", want: []string{"ip:203.0.113.10", "authip:203.0.113.10:login"}},
		{denied: "authpeer:172.17.0.1:login", want: []string{"ip:203.0.113.10", "authip:203.0.113.10:login", "authpeer:172.17.0.1:login"}},
	}
	for _, tt := range tests {
		t.Run(tt.denied, func(t *testing.T) {
			perKey := &recordingLimiter{denied: map[string]bool{tt.denied: true}}
			global := &recordingLimiter{}
			mw := NewMiddleware(perKey, global, nil, true)
			mw.cfg = DefaultConfig()
			handler := mw.AuthEndpointHandler("login")(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
				t.Fatal("next handler called for rejected request")
			}))
			req := httptest.NewRequest(http.MethodPost, "/auth/login", nil)
			ctx := clientip.SetContext(req.Context(), "203.0.113.10")
			ctx = clientip.SetPeerContext(ctx, "172.17.0.1:40000")
			rec := httptest.NewRecorder()

			handler.ServeHTTP(rec, req.WithContext(ctx))

			if rec.Code != http.StatusTooManyRequests {
				t.Fatalf("response = %d, want 429", rec.Code)
			}
			if rec.Header().Get("Retry-After") == "" {
				t.Fatal("429 without Retry-After")
			}
			if !slices.Equal(perKey.keys, tt.want) {
				t.Fatalf("per-key limiter keys = %#v, want %#v", perKey.keys, tt.want)
			}
			if len(global.keys) != 0 {
				t.Fatalf("global limiter keys = %#v, want no consumed budget", global.keys)
			}
		})
	}
}

// Autoscan deliveries carry a source token that the per-endpoint budget
// cannot see. Once that budget (or the forwarded peer's share of it) is spent,
// a request the endpoint's admission check accepts is still served, and every
// other request is refused as before. The per-address request budget applies
// to both.
func TestAuthEndpointHandlerAdmitsRecognizedRequestsOverEndpointBudget(t *testing.T) {
	mw := newAuthLimitMiddleware(t)
	mw.cfg.AuthEndpoints = map[string]AuthEndpointConfig{"autoscan_webhook": {RequestsPerMinute: 1, Burst: 2}}
	mw.cfg.IPReqPerSecond, mw.cfg.IPReqPerMinute, mw.cfg.IPBurst = 1000, 6000, 1000
	admitted := 0
	mw.AdmitOverEndpointBudget("autoscan_webhook", func(r *http.Request) bool {
		admitted++
		return r.Header.Get("X-Known") == "yes"
	})
	trusted, err := clientip.ParseCIDRs(clientip.DefaultTrustedProxies)
	if err != nil {
		t.Fatal(err)
	}
	handler := clientip.Middleware(clientip.NewResolver(trusted))(
		mw.AuthEndpointHandler("autoscan_webhook")(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusAccepted)
		})))
	peer := randomPrivatePeer()
	send := func(known bool) int {
		req := httptest.NewRequest(http.MethodPost, "/api/v2/autoscan/webhooks/t", nil)
		req.RemoteAddr = peer + ":40000"
		req.Header.Set("X-Forwarded-For", fmt.Sprintf("%s.%d.%d", randomClientNet(), rand.IntN(256), 1+rand.IntN(254)))
		if known {
			req.Header.Set("X-Known", "yes")
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec.Code
	}

	// Spend the budget with unknown requests until one is refused.
	refused := false
	for range 30 {
		if send(false) == http.StatusTooManyRequests {
			refused = true
			break
		}
	}
	if !refused {
		t.Fatal("unknown requests were never refused")
	}
	if admitted != 1 {
		t.Fatalf("admission check ran %d times before the budget was spent, want only for the refused request", admitted)
	}
	for i := range 5 {
		if code := send(true); code != http.StatusAccepted {
			t.Fatalf("recognized request %d over the endpoint budget = %d, want 202", i, code)
		}
	}
	if code := send(false); code != http.StatusTooManyRequests {
		t.Fatalf("unknown request after recognized ones = %d, want 429", code)
	}
}
