package ratelimit

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	apimw "github.com/Silo-Server/silo-server/internal/api/middleware"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/clientip"
	"github.com/Silo-Server/silo-server/internal/models"
)

func accountRequest(account int, tokenType, ip string) *http.Request {
	r := httptest.NewRequest(http.MethodGet, "/api/v2/account/me", nil)
	ctx := clientip.SetContext(r.Context(), ip)
	return r.WithContext(apimw.SetClaims(ctx, &auth.Claims{UserID: account, TokenType: tokenType, APIKeyID: 7}))
}

func TestAccountAllowanceSharesCredentialsAndSeparatesHouseholds(t *testing.T) {
	perKey, global := NewMemoryLimiter(), NewMemoryLimiter()
	t.Cleanup(perKey.Close)
	t.Cleanup(global.Close)
	mw := NewMiddleware(perKey, global, nil, true)
	mw.cfg = DefaultConfig()
	mw.cfg.IPReqPerSecond, mw.cfg.IPReqPerMinute, mw.cfg.IPBurst = .001, 1, 1
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) })
	// Each request uses a fresh address, so only the account budget, sized at
	// accountBudgetMultiplier one-request addresses, can refuse it.
	accounts := append(slices.Repeat([]int{42}, accountBudgetMultiplier+2), slices.Repeat([]int{43}, accountBudgetMultiplier+1)...)
	spent := map[int]int{}
	for i, account := range accounts {
		r := accountRequest(account, auth.TokenTypeAccess, fmt.Sprintf("203.0.113.%d", i+1))
		claims := apimw.GetClaims(r.Context())
		claims.SessionID = fmt.Sprintf("session-%d", i)
		claims.ProfileID = fmt.Sprintf("profile-%d", i)
		if i == 0 {
			claims.SessionPurpose = models.SessionPurposeRemotePlayback
		}
		r.Header.Set("X-Device-Id", fmt.Sprintf("device-%d", i))
		if i%2 != 0 {
			claims.TokenType, claims.APIKeyID = auth.TokenTypeAPIKey, int64(i+1)
		}
		wrap := mw.Handler
		if i == 2 {
			wrap = mw.AuthEndpointHandler("device_lookup")
		}
		rec := httptest.NewRecorder()
		wrap(next).ServeHTTP(rec, r)
		spent[account]++
		want := 204
		if spent[account] > accountBudgetMultiplier {
			want = 429
		}
		if rec.Code != want {
			t.Fatalf("request %d (account %d): status = %d, want %d", i, account, rec.Code, want)
		}
	}
}
