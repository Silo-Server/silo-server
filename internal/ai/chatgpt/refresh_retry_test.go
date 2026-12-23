package chatgpt

import (
	"io"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestRefreshRetriesTemporaryFailureWithinSameRequest(t *testing.T) {
	for _, test := range []struct {
		name           string
		status         int
		code           string
		transportError error
	}{
		{name: "network", transportError: io.ErrUnexpectedEOF},
		{name: "rate limit", status: http.StatusTooManyRequests},
		{name: "internal error", status: http.StatusInternalServerError},
		{name: "temporary OAuth 400", status: http.StatusBadRequest, code: "temporarily_unavailable"},
		{name: "OAuth server error", status: http.StatusBadRequest, code: "server_error"},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				store := &memoryStore{values: map[string]string{}}
				save(t, store, credentials{Active: "app", Accounts: []account{{ClientID: "app", Subject: "verified", Email: "verified@example.test", IDToken: "verified-login", AccessToken: "expired-access", RefreshToken: "old-refresh", Scopes: planScope, ExpiresAt: time.Now().Add(-time.Minute)}}})
				service := NewService(store)
				var requests []time.Time
				service.http.Transport = transportFunc(func(r *http.Request) (*http.Response, error) {
					requests = append(requests, time.Now())
					if err := r.ParseForm(); err != nil {
						t.Fatal(err)
					}
					if r.Form.Get("grant_type") != oauthRefreshToken || r.Form.Get(oauthClientID) != "app" || r.Form.Get(oauthRefreshToken) != "old-refresh" {
						t.Fatal("refresh retry changed its registration or renewable token")
					}
					if len(requests) == 1 {
						if test.transportError != nil {
							return nil, test.transportError
						}
						return response(test.status, map[string]string{"error": test.code}), nil
					}
					return response(http.StatusOK, tokenResponse{AccessToken: "renewed-access", RefreshToken: "rotated-refresh", IDToken: "unverified-refresh-identity", TokenType: "Bearer", ExpiresIn: 3600}), nil
				})
				token, err := service.BearerToken(t.Context())
				if err != nil || token != "renewed-access" || len(requests) != 2 {
					t.Fatalf("refresh did not recover in the same request: token=%q error=%v calls=%d", token, err, len(requests))
				}
				if wait := requests[1].Sub(requests[0]); wait < time.Second {
					t.Fatalf("refresh retry omitted backoff: %v", wait)
				}
				c := stored(t, store)
				a := c.Accounts[0]
				if c.Active != "app" || a.AccessToken != "renewed-access" || a.RefreshToken != "rotated-refresh" || a.Subject != "verified" || a.Email != "verified@example.test" || a.IDToken != "verified-login" || a.Scopes != planScope || a.NeedsLogin || time.Until(a.ExpiresAt) != time.Hour {
					t.Fatalf("refresh recovery changed identity or failed to persist its token bundle: %+v", a)
				}
			})
		})
	}
}

func TestRefreshRetriesSerializeRotatingTokenAcrossServices(t *testing.T) {
	store := &memoryStore{values: map[string]string{}}
	save(t, store, credentials{Active: "app", Accounts: []account{{ClientID: "app", Subject: "verified", IDToken: "verified-login", RefreshToken: "old-refresh", Scopes: planScope}}})
	var calls atomic.Int32
	transport := transportFunc(func(r *http.Request) (*http.Response, error) {
		if err := r.ParseForm(); err != nil {
			t.Error(err)
		}
		if r.Form.Get(oauthClientID) != "app" || r.Form.Get(oauthRefreshToken) != "old-refresh" {
			t.Error("concurrent refresh reused a rotated token or changed registration")
		}
		if calls.Add(1) == 1 {
			return response(http.StatusServiceUnavailable, nil), nil
		}
		return response(http.StatusOK, tokenResponse{AccessToken: "renewed-access", RefreshToken: "rotated-refresh", TokenType: "Bearer", ExpiresIn: 3600}), nil
	})
	var wg sync.WaitGroup
	for range 12 {
		wg.Go(func() {
			service := NewService(store)
			service.http.Transport = transport
			token, err := service.BearerToken(t.Context())
			if err != nil || token != "renewed-access" {
				t.Errorf("concurrent refresh failed: token=%q error=%v", token, err)
			}
		})
	}
	wg.Wait()
	if calls.Load() != 2 {
		t.Fatalf("concurrent refresh made %d exchanges; expected one failed attempt and one rotation", calls.Load())
	}
	a := stored(t, store).Accounts[0]
	if a.AccessToken != "renewed-access" || a.RefreshToken != "rotated-refresh" || a.IDToken != "verified-login" || a.NeedsLogin {
		t.Fatal("concurrent refresh failed to preserve the replacement token bundle")
	}
}
