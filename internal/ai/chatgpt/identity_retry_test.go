package chatgpt

import (
	"crypto/rsa"
	"encoding/base64"
	"errors"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

type identityRetryFixture struct {
	service  *Service
	store    *memoryStore
	callback string
	prior    account
	claims   identityClaims
	tokens   tokenResponse
	keys     any
	calls    map[string][]time.Time
}

func newIdentityRetryFixture(t *testing.T, key *rsa.PrivateKey) *identityRetryFixture {
	t.Helper()
	f := &identityRetryFixture{
		store: &memoryStore{values: map[string]string{"ai.auth_mode": "chatgpt", "ai.chat_model": "gpt-4o-mini"}},
		prior: account{ClientID: "prior", Subject: "prior-user", AccessToken: "prior-access", RefreshToken: "prior-refresh", Scopes: planScope, ExpiresAt: time.Now().Add(time.Hour)},
		calls: make(map[string][]time.Time),
	}
	save(t, f.store, credentials{Active: f.prior.ClientID, Accounts: []account{f.prior}})
	f.prior = stored(t, f.store).Accounts[0]
	f.service = NewService(f.store)
	login, err := f.service.StartLogin(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	pending := stored(t, f.store).Pending
	f.callback = login.CallbackURI + "?" + url.Values{"state": {pending.State}, "code": {"issued-code"}, "client_id": {"issued-app"}}.Encode()
	f.claims = identityClaims{RegisteredClaims: jwt.RegisteredClaims{Issuer: issuer, Subject: "issued-user", Audience: jwt.ClaimStrings{"issued-app"}, ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour))}, Nonce: pending.Nonce, Email: "issued@example.test"}
	f.tokens = tokenResponse{AccessToken: "issued-access", RefreshToken: "issued-refresh", TokenType: "Bearer", ExpiresIn: 3600, Scope: planScope}
	f.sign(t, key)
	f.keys = map[string]any{"keys": []map[string]string{{"kty": "RSA", "kid": "test-key", "n": base64.RawURLEncoding.EncodeToString(key.N.Bytes()), "e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.E)).Bytes())}}}
	return f
}

func (f *identityRetryFixture) sign(t *testing.T, key *rsa.PrivateKey) {
	t.Helper()
	f.tokens.IDToken = signIDToken(t, key, f.claims)
}

func (f *identityRetryFixture) transport(t *testing.T, metadata func(*http.Request, int) (*http.Response, error)) {
	t.Helper()
	f.service.http.Transport = transportFunc(func(r *http.Request) (*http.Response, error) {
		path := r.URL.Path
		f.calls[path] = append(f.calls[path], time.Now())
		if path == "/.well-known/openid-configuration" || path == "/keys" {
			if r.Method != http.MethodGet || r.Header.Get("Authorization") != "" || r.URL.RawQuery != "" {
				t.Fatal("identity metadata request carried credentials or used a different method")
			}
			if metadata != nil {
				resp, err := metadata(r, len(f.calls[path]))
				if resp != nil || err != nil {
					return resp, err
				}
			}
		}
		switch path {
		case "/api/accounts/oauth/token":
			if err := r.ParseForm(); err != nil {
				t.Fatal(err)
			}
			if r.Method != http.MethodPost || r.Form.Get("grant_type") != oauthAuthorizationCode || r.Form.Get(oauthClientID) != "issued-app" || r.Form.Get(oauthCode) != "issued-code" {
				t.Fatal("identity recovery changed the issued grant")
			}
			return response(http.StatusOK, f.tokens), nil
		case "/.well-known/openid-configuration":
			return response(http.StatusOK, discovery{JWKSURI: issuer + "/keys", RevocationEndpoint: issuer + "/revoke"}), nil
		case "/keys":
			return response(http.StatusOK, f.keys), nil
		case "/v1/models":
			if r.Header.Get("Authorization") != "Bearer issued-access" {
				t.Fatal("activation did not use the verified grant")
			}
			return response(http.StatusOK, map[string]any{"models": []map[string]string{{"slug": "gpt-4o-mini", "visibility": "list"}}}), nil
		default:
			t.Fatalf("unexpected provider path %s", path)
			return nil, errors.New("unexpected provider path")
		}
	})
}

func TestLoginIdentityRejectsTerminalVerificationWithoutRetry(t *testing.T) {
	key := testSigningKey(t)
	for _, failure := range []string{"malformed discovery", "empty discovery", "untrusted endpoint", "malformed keys", "invalid key", "invalid nonce", "audience", "expired", "signature"} {
		t.Run(failure, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newIdentityRetryFixture(t, key)
				switch failure {
				case "invalid nonce":
					f.claims.Nonce = "different"
				case "audience":
					f.claims.Audience = jwt.ClaimStrings{"different-app"}
				case "expired":
					f.claims.ExpiresAt = jwt.NewNumericDate(time.Now().Add(-time.Minute))
				case "invalid key":
					f.keys = map[string]any{"keys": []map[string]string{{"kty": "RSA", "kid": "test-key", "n": "bad", "e": "bad"}}}
				}
				f.sign(t, key)
				if failure == "signature" {
					parts := strings.Split(f.tokens.IDToken, ".")
					parts[2] = base64.RawURLEncoding.EncodeToString(make([]byte, 256))
					f.tokens.IDToken = strings.Join(parts, ".")
				}
				f.transport(t, func(r *http.Request, _ int) (*http.Response, error) {
					if (r.URL.Path == "/.well-known/openid-configuration" && (failure == "malformed discovery" || failure == "empty discovery")) || (r.URL.Path == "/keys" && failure == "malformed keys") {
						resp := response(http.StatusOK, nil)
						body := "{]"
						if failure == "empty discovery" {
							body = ""
						}
						resp.Body = io.NopCloser(strings.NewReader(body))
						return resp, nil
					}
					if r.URL.Path == "/.well-known/openid-configuration" && failure == "untrusted endpoint" {
						return response(http.StatusOK, discovery{JWKSURI: "https://untrusted.example.test/keys", RevocationEndpoint: issuer + "/revoke"}), nil
					}
					return nil, nil
				})
				start := time.Now()
				if err := f.service.CompleteLogin(t.Context(), f.callback); err == nil {
					t.Fatal("invalid metadata or identity was accepted")
				}
				c := stored(t, f.store)
				if time.Since(start) != 0 || len(f.calls["/.well-known/openid-configuration"]) != 1 || len(f.calls["/keys"]) > 1 || len(f.calls["/api/accounts/oauth/token"]) != 1 || len(f.calls["/v1/models"]) != 0 || c.Active != f.prior.ClientID || len(c.Accounts) != 1 || c.Accounts[0] != f.prior || c.LoginResult != loginFailed {
					t.Fatal("terminal verification retried or changed saved accounts")
				}
			})
		})
	}
}
