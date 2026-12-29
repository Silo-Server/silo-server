package abs

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// A socket's auth event accepts what the HTTP routes accept and refuses the
// rest with SocketAuthority's auth_failed messages.
func TestAuthenticateSocket(t *testing.T) {
	c := newABSRouterClient(t)
	ctx := context.Background()

	p, err := c.h.AuthenticateSocket(ctx, c.token)
	if err != nil {
		t.Fatalf("AuthenticateSocket(access token): %v", err)
	}
	if p.UserID != "1" || p.ProfileID != "p1" || p.Admin || !slices.Equal(p.Libraries, []string{"7"}) || p.Public.ID != "1" || p.Public.Type != "user" {
		t.Fatalf("principal = %+v; want profile p1 of account 1, a user who may open library 7", p)
	}

	secret := []byte("test-secret-32-bytes-aaaaaaaaaaaaa")
	expired, err := issueJWT(secret, Claims{Type: tokenTypeAccess, UserID: "1", ProfileID: "p1", JTI: "old",
		RegisteredClaims: jwt.RegisteredClaims{ExpiresAt: jwt.NewNumericDate(time.Now().Add(-time.Minute))}})
	if err != nil {
		t.Fatal(err)
	}
	claims, err := ParseToken(secret, c.token)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, token, want string
		before            func()
	}{
		{name: "garbage", token: "not-a-token", want: "Invalid token"},
		{name: "empty", token: "", want: "Invalid token"},
		{name: "expired", token: expired, want: "Token expired"},
		{name: "api key without key support", token: "sa_unknown", want: "Invalid API key"},
		// The profile check bearerAuth applies on HTTP: a PIN set or changed
		// since sign-in refuses the token.
		{name: "profile no longer verified", token: c.token, want: "Invalid token", before: func() {
			c.h.deps.ProfileVerifier = &pinVerifier{revision: 99}
		}},
		{name: "revoked", token: c.token, want: "Invalid token", before: func() {
			c.h.deps.ProfileVerifier = nil
			_ = c.tokens.RevokeTokenByJTI(ctx, claims.JTI)
		}},
	} {
		if tc.before != nil {
			tc.before()
		}
		_, err := c.h.AuthenticateSocket(ctx, tc.token)
		var refused *SocketAuthError
		if !errors.As(err, &refused) || refused.Message != tc.want {
			t.Errorf("%s: err = %v; want auth_failed %q", tc.name, err, tc.want)
		}
	}
}

// RecheckSocket keeps a sign-in whose access token has expired since, as
// SocketAuthority checks expiry only at sign-in, and refuses one whose
// profile no longer verifies or whose token was revoked.
func TestRecheckSocket(t *testing.T) {
	c := newABSRouterClient(t)
	ctx := context.Background()
	p, err := c.h.AuthenticateSocket(ctx, c.token)
	if err != nil {
		t.Fatalf("AuthenticateSocket: %v", err)
	}
	claims, err := ParseToken([]byte("test-secret-32-bytes-aaaaaaaaaaaaa"), c.token)
	if err != nil {
		t.Fatal(err)
	}
	c.tokens.mu.Lock()
	row := c.tokens.tokens[claims.JTI]
	row.ExpiresAt = time.Now().Add(-time.Minute)
	c.tokens.tokens[claims.JTI] = row
	c.tokens.mu.Unlock()
	if q, err := c.h.RecheckSocket(ctx, p); err != nil || q.UserID != "1" || q.ProfileID != "p1" || !slices.Equal(q.Libraries, []string{"7"}) {
		t.Fatalf("recheck of an expired token = %+v, %v; want profile p1 still signed in", q, err)
	}

	refused := func(name string) {
		t.Helper()
		var authErr *SocketAuthError
		if _, err := c.h.RecheckSocket(ctx, p); !errors.As(err, &authErr) || authErr.Message != "Invalid token" {
			t.Fatalf("%s: recheck err = %v; want auth_failed \"Invalid token\"", name, err)
		}
	}
	c.h.deps.ProfileVerifier = &pinVerifier{revision: 99}
	refused("profile no longer verified")
	c.h.deps.ProfileVerifier = nil
	_ = c.tokens.RevokeTokenByJTI(ctx, claims.JTI)
	refused("revoked")
}

// A payload built per recipient reflects what that user may see: the user
// object, and an item only when the user sees the book.
func TestSocketPayloadPerRecipient(t *testing.T) {
	c := newABSRouterClient(t)
	ctx := context.Background()
	p, err := c.h.AuthenticateSocket(ctx, c.token)
	if err != nil {
		t.Fatal(err)
	}
	to := principalAudience("1", "p1")

	user, ok := c.h.SocketPayload(ctx, p, SocketMessage{Event: socketUserUpdated, To: to})
	if u, isUser := user.(absUser); !ok || !isUser || u.ID != "1" {
		t.Fatalf("user_updated payload = %#v, %v; want the user object", user, ok)
	}
	if _, ok := c.h.SocketPayload(ctx, p, SocketMessage{Event: socketUserUpdated, To: to, ContentIDs: []string{"a-movie"}}); ok {
		t.Fatal("a native change to an item that is no book the user sees sent user_updated")
	}
	if _, ok := c.h.SocketPayload(ctx, p, SocketMessage{Event: socketUserUpdated, To: to, ContentIDs: []string{"a-movie", "book"}}); !ok {
		t.Fatal("a native change to a book the user sees sent nothing")
	}

	item, ok := c.h.SocketPayload(ctx, p, SocketMessage{Event: SocketItemUpdated, ContentIDs: []string{"book"}})
	if li, isItem := item.(LibraryItem); !ok || !isItem || li.ID != "book" || li.LibraryID != "7" {
		t.Fatalf("item_updated payload = %#v, %v; want the expanded book", item, ok)
	}
	if _, ok := c.h.SocketPayload(ctx, p, SocketMessage{Event: SocketItemUpdated, ContentIDs: []string{"hidden"}}); ok {
		t.Fatal("item_updated for a book the user cannot see sent a payload")
	}
}
