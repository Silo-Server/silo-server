package proxyauth_test

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/nodecontrol"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/proxyauth"
	"github.com/Silo-Server/silo-server/internal/proxyauth/proxyauthtest"
)

func fixtureAuthority() (proxyauth.Authority, *proxyauthtest.Grants) {
	grants := proxyauthtest.NewGrants("/media/movie.mp4")
	return proxyauth.Authority{
		Secret: func() string { return proxyauthtest.Secret },
		Grants: grants, Logins: proxyauthtest.Logins{}, Deny: proxyauthtest.NewDeny(),
	}, grants
}

func newCore() (*proxyauth.Core, *proxyauthtest.Grants) {
	authority, grants := fixtureAuthority()
	return &proxyauth.Core{
		Authority:   authority,
		RelayProofs: proxyauth.NewRelayProofs(func() string { return proxyauthtest.Secret }),
	}, grants
}

func authorize(t *testing.T, core *proxyauth.Core, proxyID int, session, token string) *nodecontrol.ProxyAuthorizeResponse {
	t.Helper()
	answer, err := core.AuthorizeProxyGrant(context.Background(), proxyID, nodecontrol.ProxyAuthorizeRequest{PlaybackSessionID: session, AccessToken: token})
	if err != nil {
		t.Fatalf("authorize %s: %v", session, err)
	}
	return answer
}

// The core answers the whole decision table the way a database proxy
// answers it itself; a refusal carries the status, code and Retry-After the
// proxy hands its viewer, and nothing of the grant.
func TestProxyAuthorizeMatchesDatabaseDecisionTable(t *testing.T) {
	core, _ := newCore()
	for _, tc := range proxyauthtest.Cases() {
		t.Run(tc.Name, func(t *testing.T) {
			answer := authorize(t, core, proxyauthtest.ProxyID, tc.Session, tc.Token(t))
			if tc.Status == http.StatusOK {
				if !answer.Allow || answer.Grant == nil || answer.Refusal != nil {
					t.Fatalf("answer = %+v, want an allowed grant", answer)
				}
				return
			}
			if answer.Allow || answer.Grant != nil || answer.Refusal == nil {
				t.Fatalf("answer = %+v, want a refusal", answer)
			}
			r := answer.Refusal
			if r.Status != tc.Status || r.Code != tc.Code || r.RetryAfter != tc.RetryAfter {
				t.Fatalf("refusal = %+v, want %d %s retry %d", r, tc.Status, tc.Code, tc.RetryAfter)
			}
		})
	}
}

// An allowed answer names the login, the token's expiry, a digest of this
// version of the grant, a relay proof scoped to the calling proxy and the
// session, and the two-second cache.
func TestProxyAuthorizeAnswersWhatTheProxyServesAndCachesFrom(t *testing.T) {
	core, grants := newCore()
	before := time.Now()
	answer := authorize(t, core, proxyauthtest.ProxyID, proxyauthtest.SessionAllowed, proxyauthtest.AccessToken(t, proxyauthtest.UserID, proxyauthtest.LoginValid))
	if answer.UserID != proxyauthtest.UserID || answer.LoginSessionID != proxyauthtest.LoginValid {
		t.Fatalf("login = %d %q", answer.UserID, answer.LoginSessionID)
	}
	if answer.Grant.InputPath != "/media/movie.mp4" || answer.Grant.SessionID != proxyauthtest.SessionAllowed {
		t.Fatalf("grant = %+v", answer.Grant)
	}
	if answer.CacheMillis != proxyauth.DefaultGrantCacheMillis {
		t.Fatalf("cache_ms = %d, want %d", answer.CacheMillis, proxyauth.DefaultGrantCacheMillis)
	}
	if expires := time.Unix(answer.ExpiresAt, 0); expires.Before(before.Add(59*time.Minute)) || expires.After(before.Add(61*time.Minute)) {
		t.Fatalf("expires_at = %v, want the token's hour", expires)
	}
	card := grants.Cards[proxyauthtest.SessionAllowed]
	digest, err := proxyauth.GrantDigest(&card)
	if err != nil || answer.Digest != digest || digest == "" {
		t.Fatalf("digest = %q, want %q (%v)", answer.Digest, digest, err)
	}
	card.InputPath = "/media/replanned.mp4"
	if replaced, _ := proxyauth.GrantDigest(&card); replaced == digest {
		t.Fatal("a replaced grant has the same digest")
	}
	proofs := proxyauth.NewRelayProofs(func() string { return proxyauthtest.Secret })
	claims, err := proofs.Verify(answer.RelayProof, proxyauthtest.ProxyID, proxyauthtest.SessionAllowed)
	if err != nil {
		t.Fatalf("relay proof: %v", err)
	}
	if claims.TransportID != proxyauthtest.SessionAllowed || claims.LoginSessionID != proxyauthtest.LoginValid || claims.UserID != proxyauthtest.UserID || claims.ExpiresAt != answer.ExpiresAt {
		t.Fatalf("relay proof claims = %+v", claims)
	}
	if _, err := proofs.Verify(answer.RelayProof, proxyauthtest.OtherProxyID, proxyauthtest.SessionAllowed); !errors.Is(err, proxyauth.ErrRelayProofScope) {
		t.Fatalf("relay proof for another proxy: %v, want a scope error", err)
	}
	if _, err := proofs.Verify(answer.RelayProof, proxyauthtest.ProxyID, proxyauthtest.SessionDenied); !errors.Is(err, proxyauth.ErrRelayProofScope) {
		t.Fatalf("relay proof for another session: %v, want a scope error", err)
	}
}

// The core does not hand one proxy the grant of a session planned through
// another, nor a grant that names no route, even though the proxy would
// check its egress again.
func TestProxyAuthorizeRejectsWrongProxyAndUnboundGrant(t *testing.T) {
	core, _ := newCore()
	token := proxyauthtest.AccessToken(t, proxyauthtest.UserID, proxyauthtest.LoginValid)
	for _, tc := range []struct {
		name    string
		proxyID int
		session string
		status  int
		code    string
	}{
		{"the planned proxy", proxyauthtest.ProxyID, proxyauthtest.SessionAllowed, http.StatusOK, ""},
		{"a sibling proxy", proxyauthtest.OtherProxyID, proxyauthtest.SessionAllowed, http.StatusServiceUnavailable, proxyauth.CodeRoutingUnsatisfied},
		{"a grant naming the sibling", proxyauthtest.ProxyID, proxyauthtest.SessionOtherProxy, http.StatusServiceUnavailable, proxyauth.CodeRoutingUnsatisfied},
		{"an incompletely bound grant", proxyauthtest.ProxyID, proxyauthtest.SessionUnbound, http.StatusConflict, proxyauth.CodeRouteUnbound},
		{"a grant naming no route", proxyauthtest.ProxyID, proxyauthtest.SessionLegacy, http.StatusConflict, proxyauth.CodeRouteUnbound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			answer := authorize(t, core, tc.proxyID, tc.session, token)
			if tc.status == http.StatusOK {
				if !answer.Allow {
					t.Fatalf("refused: %+v", answer.Refusal)
				}
				return
			}
			if answer.Allow || answer.Grant != nil || answer.Refusal.Status != tc.status || answer.Refusal.Code != tc.code {
				t.Fatalf("answer = %+v (refusal %+v), want %d %s", answer, answer.Refusal, tc.status, tc.code)
			}
		})
	}
	api := proxyauthtest.Card("api", "/x")
	api.RoutingEgress = "api"
	if r := proxyauth.BoundToProxy(&api, proxyauthtest.ProxyID); r == nil || r.Status != http.StatusServiceUnavailable {
		t.Fatalf("API-egress grant: %+v, want 503", r)
	}
}

// cache_ms is the configured value, 0 strict, and never longer than the
// access token has left as the core's clock sees it.
func TestProxyAuthorizeCacheMillisFollowsConfigAndTokenExpiry(t *testing.T) {
	token := proxyauthtest.AccessToken(t, proxyauthtest.UserID, proxyauthtest.LoginValid)
	claims, err := auth.NewJWTService(proxyauthtest.Secret, 0, 0).ValidateToken(token)
	if err != nil {
		t.Fatal(err)
	}
	expires := claims.ExpiresAt.Time
	for _, tc := range []struct {
		name       string
		configured func() int
		now        time.Time
		want       int
	}{
		{"default", nil, expires.Add(-time.Minute), 2000},
		{"configured", func() int { return 500 }, expires.Add(-time.Minute), 500},
		{"strict", func() int { return 0 }, expires.Add(-time.Minute), 0},
		{"token about to expire", nil, expires.Add(-1500 * time.Millisecond), 1500},
	} {
		t.Run(tc.name, func(t *testing.T) {
			core, _ := newCore()
			core.CacheMillis = tc.configured
			core.Now = func() time.Time { return tc.now }
			answer := authorize(t, core, proxyauthtest.ProxyID, proxyauthtest.SessionAllowed, token)
			if answer.CacheMillis != tc.want {
				t.Fatalf("cache_ms = %d, want %d", answer.CacheMillis, tc.want)
			}
		})
	}
}

// A core without the secret decides nothing for anyone; one without its
// stores cannot decide and says so retryably.
func TestDecideWithoutSecretOrStores(t *testing.T) {
	authority, _ := fixtureAuthority()
	token := proxyauthtest.AccessToken(t, proxyauthtest.UserID, proxyauthtest.LoginValid)
	authority.Secret = func() string { return "" }
	if _, r := proxyauth.Decide(context.Background(), authority, proxyauth.Request{PlaybackSessionID: proxyauthtest.SessionAllowed, AccessToken: token}); r == nil || r.Status != http.StatusUnauthorized {
		t.Fatalf("no secret: %+v, want 401", r)
	}
	authority, _ = fixtureAuthority()
	authority.Grants = nil
	if _, r := proxyauth.Decide(context.Background(), authority, proxyauth.Request{PlaybackSessionID: proxyauthtest.SessionAllowed, AccessToken: token}); r == nil || r.Status != http.StatusServiceUnavailable {
		t.Fatalf("no grant store: %+v, want 503", r)
	}
}

// A delivery proof minter (WP6) is called for the calling proxy and the
// session, and a failing one fails the decision rather than drop the proof.
func TestProxyAuthorizeCarriesTheDeliveryProof(t *testing.T) {
	core, _ := newCore()
	var gotProxy int
	var gotSession string
	core.DeliveryProof = func(proxyID int, session string, _ time.Time) (string, error) {
		gotProxy, gotSession = proxyID, session
		return "delivery-proof", nil
	}
	token := proxyauthtest.AccessToken(t, proxyauthtest.UserID, proxyauthtest.LoginValid)
	answer := authorize(t, core, proxyauthtest.ProxyID, proxyauthtest.SessionAllowed, token)
	if answer.DeliveryProof != "delivery-proof" || gotProxy != proxyauthtest.ProxyID || gotSession != proxyauthtest.SessionAllowed {
		t.Fatalf("delivery proof %q for %d %q", answer.DeliveryProof, gotProxy, gotSession)
	}
	core.DeliveryProof = func(int, string, time.Time) (string, error) { return "", errors.New("no key") }
	if _, err := core.AuthorizeProxyGrant(context.Background(), proxyauthtest.ProxyID, nodecontrol.ProxyAuthorizeRequest{PlaybackSessionID: proxyauthtest.SessionAllowed, AccessToken: token}); err == nil {
		t.Fatal("a failed delivery proof answered a decision")
	}
}

// A delivery proof lasts as long as the playback session can (L4), not as
// long as the access token that authorized it: a direct play is one request
// that runs past the token's expiry, and its delivery records would be
// dropped from that point on. It is the lifetime a token-route proof has.
func TestDeliveryProofOutlivesTheAccessToken(t *testing.T) {
	core, _ := newCore()
	now := time.Now()
	core.Now = func() time.Time { return now }
	var expires time.Time
	core.DeliveryProof = func(_ int, _ string, at time.Time) (string, error) {
		expires = at
		return "delivery-proof", nil
	}
	token := proxyauthtest.AccessToken(t, proxyauthtest.UserID, proxyauthtest.LoginValid)
	answer := authorize(t, core, proxyauthtest.ProxyID, proxyauthtest.SessionAllowed, token)
	if tokenExpires := time.Unix(answer.ExpiresAt, 0); !expires.After(tokenExpires) {
		t.Fatalf("delivery proof expires %v, with the access token (%v)", expires, tokenExpires)
	}
	if want := now.Add(playback.MaxTokenTTL); !expires.Equal(want) {
		t.Fatalf("delivery proof expires %v, want the session lifetime %v", expires, want)
	}
}

func TestRelayProofRefusesTamperingExpiryAndARotatedSecret(t *testing.T) {
	secret := "secret-1"
	now := time.Unix(1_800_000_000, 0)
	proofs := proxyauth.NewRelayProofs(func() string { return secret })
	proxyauth.SetRelayProofClockForTest(proofs, func() time.Time { return now })
	proof, err := proofs.Mint(proxyauth.RelayProofClaims{ProxyID: 3, PlaybackSessionID: "play", UserID: 7, LoginSessionID: "login", ExpiresAt: now.Add(time.Minute).Unix()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := proofs.Verify(proof, 3, "play"); err != nil {
		t.Fatalf("valid proof: %v", err)
	}
	if _, err := proofs.Verify(proof[:len(proof)-2]+"AA", 3, "play"); !errors.Is(err, proxyauth.ErrRelayProofInvalid) {
		t.Fatalf("tampered proof: %v", err)
	}
	if _, err := proofs.Verify("eyJ"+proof, 3, "play"); !errors.Is(err, proxyauth.ErrRelayProofInvalid) {
		t.Fatalf("not a proof: %v", err)
	}
	now = now.Add(time.Minute)
	if _, err := proofs.Verify(proof, 3, "play"); !errors.Is(err, proxyauth.ErrRelayProofExpired) {
		t.Fatalf("expired proof: %v", err)
	}
	now = now.Add(-time.Minute)
	secret = "secret-2"
	if _, err := proofs.Verify(proof, 3, "play"); !errors.Is(err, proxyauth.ErrRelayProofInvalid) {
		t.Fatalf("proof under a rotated secret: %v", err)
	}
	if _, err := proofs.Mint(proxyauth.RelayProofClaims{PlaybackSessionID: "play", ExpiresAt: 1}); err == nil {
		t.Fatal("minted a proof for no proxy")
	}
}
