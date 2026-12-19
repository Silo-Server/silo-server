package abs

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/clientip"
	"github.com/Silo-Server/silo-server/internal/netaccess"
)

func newLoginRateLimitTestRouter(t *testing.T) (http.Handler, *Handler, *LoginLimiter, string) {
	t.Helper()
	trusted, err := clientip.ParseCIDRs(clientip.DefaultTrustedProxies)
	if err != nil {
		t.Fatalf("parse trusted proxies: %v", err)
	}
	secret := []byte("test-secret-32-bytes-aaaaaaaaaaaaa")
	tokens := newMemTokenStore()
	tok, err := IssueAccessToken(secret, "1", "p1", nil, "jti-rl", time.Hour)
	if err != nil {
		t.Fatalf("mint token: %v", err)
	}
	if err := tokens.InsertToken(context.Background(), ABSToken{
		ID:        "jti-rl",
		UserID:    "1",
		ProfileID: "p1",
		Type:      tokenTypeAccess,
		JTI:       "jti-rl",
		ExpiresAt: time.Now().Add(time.Hour),
	}); err != nil {
		t.Fatalf("insert token: %v", err)
	}
	limiter := NewLoginLimiter()
	t.Cleanup(limiter.Stop)
	h := New(Dependencies{
		Config:        &staticConfig{secret: secret},
		TokenStore:    tokens,
		MediaStore:    noopMediaStore{},
		CredValidator: refusingValidator{err: auth.ErrInvalidCredentials},
		LoginLimiter:  limiter,
	})
	r := chi.NewRouter()
	r.Use(clientip.Middleware(clientip.NewResolver(trusted)))
	h.Mount(r)
	return r, h, limiter, tok
}

func sendABSAuthRequest(handler http.Handler, method, path, body, peer, forwardedFor, bearer string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.RemoteAddr = peer
	if forwardedFor != "" {
		req.Header.Set("X-Forwarded-For", forwardedFor)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

// Behind a trusted proxy, each resolved client gets its own authentication
// bucket. One client exhausting its burst and continuing to hammer /login must
// not lock out another client behind the same proxy on /login, /auth/refresh,
// or /api/me/password. Public IPv6 clients behind a proxy still count by /64.
func TestLoginLimiterTrustedProxyIsolatesClients(t *testing.T) {
	router, _, _, bearer := newLoginRateLimitTestRouter(t)
	const proxy = "172.17.0.1:40000"
	const creds = `{"username":"alice","password":"wrong"}`

	// Client A spends its full burst and then hammers well past the peer cap.
	for i := range loginLimitBurst {
		rec := sendABSAuthRequest(router, http.MethodPost, "/login", creds, proxy, "203.0.113.10", "")
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("client A attempt %d = %d, want 401", i+1, rec.Code)
		}
	}
	for i := range loginLimitBurst * 15 {
		rec := sendABSAuthRequest(router, http.MethodPost, "/login", creds, proxy, "203.0.113.10", "")
		if rec.Code != http.StatusTooManyRequests {
			t.Fatalf("client A over-limit attempt %d = %d, want 429", i+1, rec.Code)
		}
	}

	// Client B behind the same trusted proxy still has its own budget across
	// /login, /auth/refresh, and /api/me/password.
	if rec := sendABSAuthRequest(router, http.MethodPost, "/login", creds, proxy, "203.0.113.11", ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("client B /login behind same proxy = %d, want 401", rec.Code)
	}
	if rec := sendABSAuthRequest(router, http.MethodPost, "/auth/refresh", "", proxy, "203.0.113.11", ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("client B /auth/refresh behind same proxy = %d, want 401", rec.Code)
	}
	if rec := sendABSAuthRequest(router, http.MethodPatch, "/api/me/password", `{"password":"old","newPassword":"new"}`, proxy, "203.0.113.11", bearer); rec.Code == http.StatusTooManyRequests {
		t.Fatalf("client B /api/me/password behind same proxy = 429, want non-429")
	}
	for i := 3; i < loginLimitBurst; i++ {
		if rec := sendABSAuthRequest(router, http.MethodPost, "/login", creds, proxy, "203.0.113.11", ""); rec.Code != http.StatusUnauthorized {
			t.Fatalf("client B attempt %d = %d, want 401", i+1, rec.Code)
		}
	}
	if rec := sendABSAuthRequest(router, http.MethodPost, "/login", creds, proxy, "203.0.113.11", ""); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("client B attempt past its burst = %d, want 429", rec.Code)
	}

	// IPv6 clients in the same /64 behind the proxy share one per-client bucket,
	// while a client in another /64 behind the same proxy keeps its own.
	for i := range loginLimitBurst {
		addr := fmt.Sprintf("2001:db8:1::%x", i+1)
		if rec := sendABSAuthRequest(router, http.MethodPost, "/login", creds, proxy, addr, ""); rec.Code != http.StatusUnauthorized {
			t.Fatalf("ipv6 client %s = %d, want 401", addr, rec.Code)
		}
	}
	if rec := sendABSAuthRequest(router, http.MethodPost, "/login", creds, proxy, "2001:db8:1::ff", ""); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("same IPv6 /64 past burst = %d, want 429", rec.Code)
	}
	if rec := sendABSAuthRequest(router, http.MethodPost, "/login", creds, proxy, "2001:db8:2::1", ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("distinct IPv6 /64 behind same proxy = %d, want 401", rec.Code)
	}
}

// An untrusted peer spoofing X-Forwarded-For or X-Real-IP still hits one
// per-client bucket (both with and without clientip.Middleware).
func TestLoginLimiterUntrustedPeerIgnoresSpoofedForwardedFor(t *testing.T) {
	router, h, _, _ := newLoginRateLimitTestRouter(t)
	const creds = `{"username":"alice","password":"wrong"}`

	t.Run("with clientip middleware", func(t *testing.T) {
		allowed := 0
		for i := range loginLimitBurst + 5 {
			req := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(creds))
			req.RemoteAddr = "198.51.100.50:40000"
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Forwarded-For", fmt.Sprintf("203.0.113.%d", i+1))
			req.Header.Set("X-Real-IP", fmt.Sprintf("203.0.113.%d", i+100))
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			if rec.Code != http.StatusTooManyRequests {
				allowed++
			}
		}
		if allowed != loginLimitBurst {
			t.Fatalf("untrusted peer allowed %d attempts, want %d", allowed, loginLimitBurst)
		}
	})

	t.Run("without clientip middleware", func(t *testing.T) {
		allowed := 0
		for i := range loginLimitBurst + 5 {
			req := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(creds))
			req.RemoteAddr = "198.51.100.51:40000"
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Forwarded-For", fmt.Sprintf("203.0.113.%d", i+1))
			rec := httptest.NewRecorder()
			h.handleLogin(rec, req)
			if rec.Code != http.StatusTooManyRequests {
				allowed++
			}
		}
		if allowed != loginLimitBurst {
			t.Fatalf("direct handler allowed %d attempts, want %d", allowed, loginLimitBurst)
		}
	})
}

// Rotating X-Forwarded-For behind a trusted proxy still hits the looser shared
// transport-peer cap and cannot allocate unbounded client buckets. A separate
// trusted proxy keeps its own peer budget.
func TestLoginLimiterTrustedProxyCapsForwardedForRotation(t *testing.T) {
	router, _, limiter, _ := newLoginRateLimitTestRouter(t)
	const (
		proxy1   = "172.17.0.1:40000"
		proxy2   = "172.17.0.2:40000"
		creds    = `{"username":"alice","password":"wrong"}`
		peerCap  = 10 * loginLimitBurst
		attempts = peerCap + 30
	)

	allowed := 0
	lastLimited := false
	lastRetryAfter := ""
	for i := range attempts {
		client := fmt.Sprintf("203.0.113.%d", i+1)
		rec := sendABSAuthRequest(router, http.MethodPost, "/login", creds, proxy1, client, "")
		if rec.Code == http.StatusTooManyRequests {
			lastLimited = true
			lastRetryAfter = rec.Header().Get("Retry-After")
		} else {
			allowed++
			lastLimited = false
		}
	}
	if allowed < peerCap || allowed > peerCap+5 {
		t.Fatalf("rotating X-Forwarded-For behind trusted proxy allowed %d of %d attempts, want ~%d", allowed, attempts, peerCap)
	}
	if !lastLimited || lastRetryAfter == "" {
		t.Fatalf("final rotated attempt limited=%v retry-after=%q, want 429 with Retry-After", lastLimited, lastRetryAfter)
	}

	limiter.mu.Lock()
	bucketCount := len(limiter.buckets)
	limiter.mu.Unlock()
	if bucketCount > allowed+1 {
		t.Fatalf("limiter stored %d buckets after %d allowed attempts, want at most %d", bucketCount, allowed, allowed+1)
	}

	if rec := sendABSAuthRequest(router, http.MethodPost, "/login", creds, proxy2, "198.51.100.1", ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("second trusted proxy = %d, want 401", rec.Code)
	}
}

// Requests arriving through a network access ingress carry a non-default
// access path and skip the loopback transport-peer cap, while each forwarded
// client keeps its own per-client burst.
func TestLoginLimiterNetworkAccessIngressSkipsLoopbackPeerCap(t *testing.T) {
	router, _, _, _ := newLoginRateLimitTestRouter(t)
	const (
		creds   = `{"username":"alice","password":"wrong"}`
		clients = 10*loginLimitBurst + 5
	)
	overlayRouter := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := netaccess.WithPath(r.Context(), netaccess.Path{Provider: "tailscale", InstallationID: 1})
		router.ServeHTTP(w, r.WithContext(ctx))
	})

	for i := range clients {
		client := fmt.Sprintf("100.64.%d.%d", i/250, 1+i%250)
		if rec := sendABSAuthRequest(overlayRouter, http.MethodPost, "/login", creds, "127.0.0.1:40000", client, ""); rec.Code != http.StatusUnauthorized {
			t.Fatalf("overlay client %s = %d, want 401", client, rec.Code)
		}
	}
	// One overlay client is still bound by its own per-client burst.
	for i := 1; i < loginLimitBurst; i++ {
		if rec := sendABSAuthRequest(overlayRouter, http.MethodPost, "/login", creds, "127.0.0.1:40000", "100.64.0.1", ""); rec.Code != http.StatusUnauthorized {
			t.Fatalf("overlay client 100.64.0.1 attempt %d = %d, want 401", i+1, rec.Code)
		}
	}
	if rec := sendABSAuthRequest(overlayRouter, http.MethodPost, "/login", creds, "127.0.0.1:40000", "100.64.0.1", ""); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("overlay client 100.64.0.1 past burst = %d, want 429", rec.Code)
	}
}
