package ratelimit

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Silo-Server/silo-server/internal/auth"

	apimw "github.com/Silo-Server/silo-server/internal/api/middleware"
)

func TestSessionQuotaMiddleware(t *testing.T) {
	user := &auth.Claims{UserID: 5, Role: "user", SessionID: "s1", TokenType: auth.TokenTypeAccess}
	with := func(edit func(*auth.Claims)) *auth.Claims {
		c := *user
		edit(&c)
		return &c
	}
	admin := 1
	tests := []struct {
		name   string
		mode   string
		claims *auth.Claims
		path   string
		want   []int
	}{
		{"enforce refuses a session over its quota", SessionQuotaEnforce, user, "/api/v2/catalog/items/x", []int{204, 204, 429}},
		{"log serves a session over its quota", SessionQuotaLog, user, "/api/v2/catalog/items/x", []int{204, 204, 204}},
		{"media transfer is not counted", SessionQuotaEnforce, user, "/api/v2/stream/x", []int{204, 204, 204}},
		{"admins are not counted", SessionQuotaEnforce, with(func(c *auth.Claims) { c.Role = "admin" }), "/api/v2/catalog/items/x", []int{204, 204, 204}},
		{"impersonating admins are not counted", SessionQuotaEnforce, with(func(c *auth.Claims) { c.ImpersonatorUserID = &admin }), "/api/v2/catalog/items/x", []int{204, 204, 204}},
		{"API keys keep their own tiers", SessionQuotaEnforce, with(func(c *auth.Claims) { c.TokenType = auth.TokenTypeAPIKey; c.APIKeyID = 9 }), "/api/v2/catalog/items/x", []int{204, 204, 204}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mw := NewMiddleware(&recordingLimiter{}, &recordingLimiter{}, nil, true)
			mw.cfg = DefaultConfig()
			mw.cfg.Session = SessionQuotaConfig{Mode: tt.mode, RequestsPerHour: 1, Burst: 2}
			handler := mw.Handler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
			for i, want := range tt.want {
				req := httptest.NewRequest(http.MethodGet, tt.path, nil)
				rec := httptest.NewRecorder()
				handler.ServeHTTP(rec, req.WithContext(apimw.SetClaims(req.Context(), tt.claims)))
				if rec.Code != want {
					t.Fatalf("request %d = %d, want %d", i, rec.Code, want)
				}
				if want == http.StatusTooManyRequests && rec.Header().Get("Retry-After") == "" {
					t.Fatal("refused request has no Retry-After")
				}
			}
		})
	}

	// Sessions of one account have separate buckets.
	mw := NewMiddleware(&recordingLimiter{}, &recordingLimiter{}, nil, true)
	mw.cfg = DefaultConfig()
	mw.cfg.Session = SessionQuotaConfig{Mode: SessionQuotaEnforce, RequestsPerHour: 1, Burst: 1}
	handler := mw.Handler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	for _, session := range []string{"a", "b"} {
		req := httptest.NewRequest(http.MethodGet, "/api/v2/catalog", nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req.WithContext(apimw.SetClaims(req.Context(), with(func(c *auth.Claims) { c.SessionID = session }))))
		if rec.Code != http.StatusNoContent {
			t.Fatalf("first request of session %s = %d, want 204", session, rec.Code)
		}
	}
}
