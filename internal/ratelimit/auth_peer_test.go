package ratelimit

import (
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	apimw "github.com/Silo-Server/silo-server/internal/api/middleware"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/clientip"
	"github.com/Silo-Server/silo-server/internal/netaccess"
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

// One reverse proxy carries every user's sign-in. Each user keeps a full
// per-client login budget while the proxy's total stays within its own.
func TestAuthEndpointHandlerKeepsPerClientBudgetsBehindOneProxy(t *testing.T) {
	mw := newAuthLimitMiddleware(t)
	login := loginThroughResolver(t, mw)
	proxy := randomPrivatePeer()
	clientNet := randomClientNet()
	ep := mw.cfg.AuthEndpoints["login"]

	for c := range authPeerBudgetMultiplier - 1 {
		client := fmt.Sprintf("%s.0.%d", clientNet, 10+c)
		for i := range ep.Burst {
			if code := login(proxy, client); code == http.StatusTooManyRequests {
				t.Fatalf("client %s attempt %d behind the proxy got 429", client, i+1)
			}
		}
	}
}

func TestAuthEndpointHandlerSpendsPeerBudgetOnlyForForwardedClients(t *testing.T) {
	tests := []struct {
		name    string
		peer    string
		client  string
		overlay bool
		want    []string
	}{
		{
			name:   "direct connection",
			peer:   "203.0.113.10:40000",
			client: "203.0.113.10",
			want:   []string{"ip:203.0.113.10", "authip:203.0.113.10:login"},
		},
		{
			name:   "direct IPv6 connection counts by its /64",
			peer:   "[2001:db8::10]:40000",
			client: "2001:db8::10",
			want:   []string{"ip:2001:db8::/64", "authip:2001:db8::/64:login"},
		},
		{
			name:   "direct connection with an unparsable peer",
			peer:   "[fe80::1%en0]:40000",
			client: "0.0.0.0",
			want:   []string{"ip:0.0.0.0", "authip:0.0.0.0:login"},
		},
		{
			name:   "forwarded by a proxy",
			peer:   "172.17.0.1:40000",
			client: "203.0.113.10",
			want:   []string{"ip:203.0.113.10", "authip:203.0.113.10:login", "authpeer:172.17.0.1:login"},
		},
		{
			name:    "forwarded by network access ingress",
			peer:    "127.0.0.1:40000",
			client:  "100.64.0.7",
			overlay: true,
			want:    []string{"ip:100.64.0.7", "authip:100.64.0.7:login"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			perKey := &recordingLimiter{}
			global := &recordingLimiter{}
			mw := NewMiddleware(perKey, global, nil, true)
			mw.cfg = DefaultConfig()
			handler := mw.AuthEndpointHandler("login")(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusNoContent)
			}))
			req := httptest.NewRequest(http.MethodPost, "/auth/login", nil)
			ctx := clientip.SetContext(req.Context(), tt.client)
			ctx = clientip.SetPeerContext(ctx, tt.peer)
			if tt.overlay {
				ctx = netaccess.WithPath(ctx, netaccess.Path{Provider: "tailscale", InstallationID: 1})
			}
			rec := httptest.NewRecorder()

			handler.ServeHTTP(rec, req.WithContext(ctx))

			if rec.Code != http.StatusNoContent {
				t.Fatalf("response = %d, want 204", rec.Code)
			}
			if !slices.Equal(perKey.keys, tt.want) {
				t.Fatalf("per-key limiter keys = %#v, want %#v", perKey.keys, tt.want)
			}
		})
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
	cases := []struct {
		name         string
		forwardedFor func() string
	}{
		{name: "direct client", forwardedFor: func() string { return "" }},
		{name: "rotating forwarded clients", forwardedFor: func() string {
			return fmt.Sprintf("%s.%d.%d", randomClientNet(), rand.IntN(256), 1+rand.IntN(254))
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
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
			if tc.forwardedFor() == "" {
				peer = fmt.Sprintf("%s.%d.%d", randomClientNet(), rand.IntN(256), 1+rand.IntN(254))
			}
			send := func(known bool) int {
				req := httptest.NewRequest(http.MethodPost, "/api/v2/autoscan/webhooks/t", nil)
				req.RemoteAddr = peer + ":40000"
				if xff := tc.forwardedFor(); xff != "" {
					req.Header.Set("X-Forwarded-For", xff)
				}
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
		})
	}
}

func TestAuthEndpointHandlerAdmissionDoesNotLiftAddressBudget(t *testing.T) {
	mw := newAuthLimitMiddleware(t)
	mw.cfg.IPReqPerSecond, mw.cfg.IPReqPerMinute, mw.cfg.IPBurst = 0.001, 0.06, 1
	mw.AdmitOverEndpointBudget("autoscan_webhook", func(*http.Request) bool { return true })
	handler := mw.AuthEndpointHandler("autoscan_webhook")(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusAccepted)
	}))
	ip := fmt.Sprintf("%s.%d.%d", randomClientNet(), rand.IntN(256), 1+rand.IntN(254))
	codes := []int{}
	for range 2 {
		req := httptest.NewRequest(http.MethodPost, "/api/v2/autoscan/webhooks/t", nil)
		req = req.WithContext(clientip.SetContext(req.Context(), ip))
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		codes = append(codes, rec.Code)
	}
	if !slices.Equal(codes, []int{http.StatusAccepted, http.StatusTooManyRequests}) {
		t.Fatalf("codes = %v, want the per-address budget to refuse the second request", codes)
	}
}

// Admission is for public callers. An authenticated request over the
// endpoint budget is refused without running the check, which may read a
// body that the route behind authentication reads from another copy of the
// request.
func TestAuthEndpointHandlerNeverAdmitsAuthenticatedRequests(t *testing.T) {
	mw := newAuthLimitMiddleware(t)
	checked := 0
	mw.AdmitOverEndpointBudget("autoscan_webhook", func(*http.Request) bool { checked++; return true })
	handler := mw.AuthEndpointHandler("autoscan_webhook")(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusAccepted)
	}))
	ip := fmt.Sprintf("%s.%d.%d", randomClientNet(), rand.IntN(256), 1+rand.IntN(254))
	send := func(signedIn bool) int {
		req := httptest.NewRequest(http.MethodPost, "/api/v2/autoscan/webhooks/t", nil)
		ctx := clientip.SetContext(req.Context(), ip)
		if signedIn {
			ctx = apimw.SetClaims(ctx, &auth.Claims{UserID: 7})
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req.WithContext(ctx))
		return rec.Code
	}
	// Spend the budget until a public request needs the check to get in.
	for checked == 0 {
		if code := send(false); code != http.StatusAccepted {
			t.Fatalf("public request: status %d, want accepted or admitted", code)
		}
	}
	if code := send(true); code != http.StatusTooManyRequests || checked != 1 {
		t.Fatalf("signed-in request over the budget: status %d after %d checks, want 429 without a check", code, checked)
	}
	if code := send(false); code != http.StatusAccepted || checked != 2 {
		t.Fatalf("public request over the budget: status %d after %d checks, want admitted", code, checked)
	}
}

// Checking a request over the endpoint budget costs a lookup. Each client's
// checks spend a budget ten times the endpoint's, so one prober cannot use up
// the checks of the real senders it shares a reverse proxy with. A forwarded
// request's check also spends a cap on the connection's own address, a
// hundred times the endpoint's, so a sender rotating forwarding headers
// still gets a bounded number of lookups. With one request a minute that is
// ten checks per client and a hundred per connection.
func TestAuthEndpointHandlerBoundsAdmissionChecks(t *testing.T) {
	newHandler := func(t *testing.T) (http.Handler, *int) {
		t.Helper()
		mw := newAuthLimitMiddleware(t)
		mw.cfg.AuthEndpoints = map[string]AuthEndpointConfig{"autoscan_webhook": {RequestsPerMinute: 1, Burst: 2}}
		checks := 0
		mw.AdmitOverEndpointBudget("autoscan_webhook", func(r *http.Request) bool {
			checks++
			return r.Header.Get("X-Known") == "yes"
		})
		trusted, err := clientip.ParseCIDRs(clientip.DefaultTrustedProxies)
		if err != nil {
			t.Fatal(err)
		}
		return clientip.Middleware(clientip.NewResolver(trusted))(
			mw.AuthEndpointHandler("autoscan_webhook")(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("X-Known") == "yes" {
					w.WriteHeader(http.StatusAccepted)
					return
				}
				w.WriteHeader(http.StatusNotFound)
			}))), &checks
	}
	send := func(h http.Handler, peer, client string, known bool) int {
		req := httptest.NewRequest(http.MethodPost, "/api/v2/autoscan/webhooks/t", nil)
		req.RemoteAddr = peer + ":40000"
		req.Header.Set("X-Forwarded-For", client)
		if known {
			req.Header.Set("X-Known", "yes")
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}

	t.Run("one prober behind a proxy leaves the other clients' checks", func(t *testing.T) {
		h, checks := newHandler(t)
		peer, clients := randomPrivatePeer(), randomClientNet()
		prober, sender := clients+".1.1", clients+".2.2"
		for range 50 {
			send(h, peer, prober, false)
		}
		if *checks != 10 {
			t.Fatalf("prober's admission checks = %d, want 10", *checks)
		}
		for range 3 {
			send(h, peer, sender, true) // spend the sender's own endpoint budget
		}
		if code := send(h, peer, sender, true); code != http.StatusAccepted {
			t.Fatalf("real delivery behind the same proxy = %d, want 202", code)
		}
	})

	t.Run("rotating forwarded clients are capped per connection", func(t *testing.T) {
		h, checks := newHandler(t)
		peer, clients := randomPrivatePeer(), randomClientNet()
		for i := range 300 {
			send(h, peer, fmt.Sprintf("%s.%d.%d", clients, i/250, 1+i%250), false)
		}
		if *checks != 100 {
			t.Fatalf("admission checks = %d, want 100 from one connection", *checks)
		}
	})
}
