package chatgpt

import (
	"context"
	"crypto/rsa"
	"errors"
	"net/http"
	"net/url"
	"testing"
	"testing/synctest"
	"time"
)

func newRejectedIdentityFixture(t *testing.T, key *rsa.PrivateKey) *identityRetryFixture {
	t.Helper()
	f := newIdentityRetryFixture(t, key)
	c := stored(t, f.store)
	registered := account{ClientID: "issued-app", Subject: "saved-user", Email: "saved@example.test", AccessToken: "saved-access", RefreshToken: "saved-refresh", Scopes: planScope, ExpiresAt: time.Now().Add(time.Hour)}
	c.Accounts = append(c.Accounts, registered)
	c.Active = registered.ClientID
	save(t, f.store, c)
	login, err := f.service.StartLogin(t.Context(), registered.ClientID)
	if err != nil {
		t.Fatal(err)
	}
	pending := stored(t, f.store).Pending
	f.callback = login.CallbackURI + "?" + url.Values{"state": {pending.State}, "code": {"issued-code"}, "client_id": {registered.ClientID}}.Encode()
	f.claims.Nonce = pending.Nonce
	f.sign(t, key)
	f.service.http.Timeout = 0
	f.transport(t, nil)
	return f
}

func TestLoginRevokesDifferentReturningIdentity(t *testing.T) {
	key := testSigningKey(t)
	for _, test := range []struct {
		name                                     string
		cancelCaller, supersededDuringRevocation bool
	}{
		{name: "returning subject"},
		{name: "newer login starts during revocation", supersededDuringRevocation: true},
		{name: "browser request canceled", cancelCaller: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newRejectedIdentityFixture(t, key)
				before := stored(t, f.store)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				loginTransport := f.service.http.Transport
				var newer Login
				revocations := 0
				f.service.http.Transport = transportFunc(func(r *http.Request) (*http.Response, error) {
					switch r.URL.Path {
					case "/api/accounts/oauth/token":
						if test.cancelCaller {
							cancel()
						}
					case "/revoke":
						revocations++
						if err := r.ParseForm(); err != nil {
							t.Fatal(err)
						}
						if r.Form.Get("token") != f.tokens.RefreshToken || r.Form.Get(oauthClientID) != "issued-app" || r.Form.Get("token_type_hint") != oauthRefreshToken {
							t.Fatal("identity rejection revoked the saved grant instead of the newly issued grant")
						}
						deadline, ok := r.Context().Deadline()
						if !ok || time.Until(deadline) != time.Minute || r.Context().Err() != nil {
							t.Fatal("identity rejection did not retain an independent bounded revocation context")
						}
						// Reading the store here also requires provider work to happen
						// outside the credential/settings transaction.
						c := stored(t, f.store)
						if c.Active != before.Active || c.Accounts[0] != before.Accounts[0] || c.Accounts[1] != before.Accounts[1] {
							t.Fatal("identity rejection changed the saved account before revocation")
						}
						if test.supersededDuringRevocation {
							var err error
							newer, err = f.service.StartLogin(t.Context(), "")
							if err != nil {
								t.Fatal(err)
							}
						}
						return response(http.StatusOK, nil), nil
					}
					return loginTransport.RoundTrip(r)
				})
				_, completionErr := f.service.CompleteLoginWithSettings(ctx, f.callback)
				if !errors.Is(completionErr, ErrIdentity) {
					t.Fatalf("completion error=%v, want %v", completionErr, ErrIdentity)
				}
				if revocations != 1 {
					t.Fatalf("rejected renewable grant was not revoked: calls=%d", revocations)
				}
				c := stored(t, f.store)
				if c.Active != before.Active || len(c.Accounts) != 2 || c.Accounts[0] != before.Accounts[0] || c.Accounts[1] != before.Accounts[1] {
					t.Fatal("rejected identity changed a saved registration or its credentials")
				}
				if test.supersededDuringRevocation {
					if c.Pending == nil || c.Pending.State != newer.AttemptID || c.LoginID != newer.AttemptID || c.LoginResult != loginPending {
						t.Fatal("rejected grant cleanup replaced the newer login attempt")
					}
				} else if c.Pending != nil || c.LoginResult != loginFailed {
					t.Fatal("rejected callback was not consumed or failed outcome was not committed")
				}
				if len(f.calls["/api/accounts/oauth/token"]) != 1 || len(f.calls["/v1/models"]) != 0 {
					t.Fatal("identity rejection repeated the code exchange or queried models for a known mismatch")
				}
				if err := f.service.CompleteLogin(t.Context(), f.callback); !errors.Is(err, ErrInvalidLogin) || revocations != 1 {
					t.Fatalf("rejected callback was reusable: %v", err)
				}
			})
		})
	}
}
