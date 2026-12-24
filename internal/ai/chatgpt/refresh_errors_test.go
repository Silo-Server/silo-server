package chatgpt

import (
	"errors"
	"fmt"
	"net/http"
	"testing"
)

func TestRefreshTerminalOAuthErrorsRequireSignIn(t *testing.T) {
	for _, code := range []string{oauthInvalidGrant, "invalid_refresh_token", "token_expired", "refresh_token_expired", "refresh_token_invalidated", "refresh_token_reused"} {
		for _, status := range []int{http.StatusUnauthorized} {
			t.Run(fmt.Sprintf("%s/%d", code, status), func(t *testing.T) {
				store := &memoryStore{values: map[string]string{}}
				save(t, store, credentials{Active: "app", Accounts: []account{{ClientID: "app", Subject: "verified", IDToken: "validated-hint", RefreshToken: "old-refresh", Scopes: planScope}}})
				service := NewService(store)
				calls := 0
				service.http.Transport = transportFunc(func(r *http.Request) (*http.Response, error) {
					calls++
					_ = r.ParseForm()
					if r.Form.Get("grant_type") != oauthRefreshToken {
						t.Fatal("expected refresh grant")
					}
					return response(status, map[string]string{"error": code}), nil
				})
				_, err := service.BearerToken(t.Context())
				if !errors.Is(err, ErrSignInRequired) || errors.Is(err, errInvalidAuthorizationGrant) {
					t.Fatalf("terminal refresh classification: %v", err)
				}
				c := stored(t, store)
				if !c.Accounts[0].NeedsLogin || c.Accounts[0].ClientID != "app" || c.Accounts[0].Subject != "verified" || c.Accounts[0].IDToken != "validated-hint" || c.Active != "app" {
					t.Fatal("terminal error lost registration or failed to require sign-in")
				}
				if _, err := service.BearerToken(t.Context()); !errors.Is(err, ErrSignInRequired) || calls != 1 {
					t.Fatal("terminal refresh attempted unusable credentials again")
				}
			})
		}
	}
}
