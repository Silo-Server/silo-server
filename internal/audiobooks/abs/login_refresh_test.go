package abs

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
)

// noopMediaStore satisfies the MediaStore interface for handler tests that
// don't exercise catalog reads; abs.New panics on a nil MediaStore. A read no
// fake overrides panics on the nil interface.
type noopMediaStore struct{ MediaStore }

func (noopMediaStore) ListAudiobookLibraries(context.Context, catalog.AccessFilter) ([]AudiobookLibrary, error) {
	return nil, nil
}

func (noopMediaStore) GetMediaFilesForAudiobooks(context.Context, []string, catalog.AccessFilter) (map[string][]*models.MediaFile, error) {
	return nil, nil
}

func (noopMediaStore) HiddenEbooks(context.Context, []string, catalog.AccessFilter) (map[string]bool, error) {
	return nil, nil
}

// memTokenStore is an in-memory TokenStore. Its revocations fail on a canceled
// context, as a database call does.
type memTokenStore struct {
	mu     sync.Mutex
	tokens map[string]ABSToken
}

func newMemTokenStore() *memTokenStore { return &memTokenStore{tokens: map[string]ABSToken{}} }

func (m *memTokenStore) InsertToken(_ context.Context, tok ABSToken) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.tokens[tok.JTI] = tok
	return nil
}
func (m *memTokenStore) GetTokenByJTI(_ context.Context, jti string) (ABSToken, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.tokens[jti]
	if !ok {
		return ABSToken{}, ErrNotFound
	}
	return t, nil
}
func (m *memTokenStore) RevokeTokenByJTI(ctx context.Context, jti string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.tokens[jti]
	if !ok {
		return nil
	}
	now := time.Now()
	t.RevokedAt = &now
	m.tokens[jti] = t
	return nil
}

// IssueTokens checks a presented JTI, revoking it under Rotate, and stores
// the tokens in one step. A login session is only required, not checked.
func (m *memTokenStore) IssueTokens(_ context.Context, from TokenSource, tokens ...ABSToken) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if from.JTI == "" && from.LoginSessionID == "" {
		return errors.New("tokens issued with no source credential")
	}
	if from.JTI != "" {
		t, ok := m.tokens[from.JTI]
		if !ok || t.RevokedAt != nil {
			return ErrNotFound
		}
		if from.Rotate {
			now := time.Now()
			t.RevokedAt = &now
			for _, tok := range tokens {
				if tok.Type == tokenTypeRefresh {
					t.ReplacedBy = tok.JTI
				}
			}
			m.tokens[from.JTI] = t
		}
	}
	for _, tok := range tokens {
		m.tokens[tok.JTI] = tok
	}
	return nil
}
func (m *memTokenStore) RevokeTokensForPrincipal(ctx context.Context, userID, profileID string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	for jti, tok := range m.tokens {
		if tok.UserID == userID && tok.ProfileID == profileID && tok.RevokedAt == nil {
			tok.RevokedAt = &now
			m.tokens[jti] = tok
		}
	}
	return nil
}
func (m *memTokenStore) TouchToken(_ context.Context, _ string) error { return nil }

// staticConfig satisfies ConfigProvider with fixed values. Reading the secret
// fails on a canceled context, as a settings read does.
type staticConfig struct{ secret []byte }

func (s *staticConfig) JWTSecret(ctx context.Context) ([]byte, error) { return s.secret, ctx.Err() }
func (s *staticConfig) AccessTTL(_ context.Context) (time.Duration, error) {
	return 24 * time.Hour, nil
}
func (s *staticConfig) RefreshTTL(_ context.Context) (time.Duration, error) {
	return 30 * 24 * time.Hour, nil
}
func (s *staticConfig) StandaloneLoginEnabled(_ context.Context) (bool, error) { return true, nil }

func newRefreshTestHandler(t *testing.T) (*Handler, *memTokenStore, *staticConfig) {
	t.Helper()
	store := newMemTokenStore()
	cfg := &staticConfig{secret: []byte("test-secret-32-bytes-aaaaaaaaaaaaa")}
	h := New(Dependencies{
		Config:     cfg,
		TokenStore: store,
		MediaStore: noopMediaStore{},
	})
	return h, store, cfg
}

func mintAndPersistRefresh(t *testing.T, store *memTokenStore, cfg *staticConfig, userID string) (string, string) {
	t.Helper()
	jti := "test-refresh-jti-" + userID
	refresh, err := IssueRefreshToken(cfg.secret, userID, "", nil, jti, 30*24*time.Hour)
	if err != nil {
		t.Fatalf("mint refresh: %v", err)
	}
	if err := store.InsertToken(context.Background(), ABSToken{
		ID: jti, UserID: userID, JTI: jti, ExpiresAt: time.Now().Add(30 * 24 * time.Hour),
	}); err != nil {
		t.Fatalf("insert: %v", err)
	}
	return refresh, jti
}

// refreshRequest posts a refresh token to /auth/refresh in the
// x-refresh-token header.
func refreshRequest(h *Handler, refresh string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/auth/refresh", nil)
	req.Header.Set("x-refresh-token", refresh)
	rec := httptest.NewRecorder()
	h.handleRefresh(rec, req)
	return rec
}

// refreshedUser decodes a refresh answer and returns its user object.
func refreshedUser(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	var env map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("decode: %v", err)
	}
	user, ok := env["user"].(map[string]any)
	if !ok {
		t.Fatalf("user object missing: %s", rec.Body.String())
	}
	return user
}

// refreshJTI returns the JTI of the refresh token a refresh answered with.
func refreshJTI(t *testing.T, cfg *staticConfig, user map[string]any) string {
	t.Helper()
	raw, _ := user["refreshToken"].(string)
	claims, err := ParseToken(cfg.secret, raw)
	if err != nil {
		t.Fatalf("parse returned refresh token: %v", err)
	}
	return claims.JTI
}

// A refresh answers like real ABS: user.accessToken and user.refreshToken,
// no top-level tokens, the presented token revoked, and the new one also set
// as the cookie. Refusals are 401 {"error": ...}.
func TestHandleRefresh_ABSEnvelopeAndRefusals(t *testing.T) {
	h, store, cfg := newRefreshTestHandler(t)
	refresh, oldJTI := mintAndPersistRefresh(t, store, cfg, "42")

	rec := refreshRequest(h, refresh)
	user := refreshedUser(t, rec)
	if user["accessToken"] == nil || user["refreshToken"] == nil {
		t.Errorf("user tokens = %v / %v, want both", user["accessToken"], user["refreshToken"])
	}
	var env map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &env)
	for _, key := range []string{"accessToken", "refreshToken", "libraries"} {
		if _, ok := env[key]; ok {
			t.Errorf("envelope carries top-level %q, which real ABS does not", key)
		}
	}
	if !strings.Contains(rec.Header().Get("Set-Cookie"), "refresh_token=") {
		t.Errorf("refresh did not set the refresh_token cookie")
	}
	if old, _ := store.GetTokenByJTI(context.Background(), oldJTI); old.RevokedAt == nil {
		t.Errorf("old refresh JTI %s was not revoked", oldJTI)
	}

	access, _ := IssueAccessToken(cfg.secret, "9", "", nil, "an-access-jti", time.Hour)
	for _, tc := range []struct {
		name string
		req  func() *http.Request
		want string
	}{
		{"no token", func() *http.Request {
			// Real ABS reads only the cookie and the header, never the body.
			return httptest.NewRequest(http.MethodPost, "/auth/refresh", strings.NewReader(`{"refreshToken":"`+refresh+`"}`))
		}, "No refresh token provided"},
		{"access token", func() *http.Request {
			req := httptest.NewRequest(http.MethodPost, "/auth/refresh", nil)
			req.Header.Set("x-refresh-token", access)
			return req
		}, "Invalid token type"},
		{"bad signature", func() *http.Request {
			req := httptest.NewRequest(http.MethodPost, "/auth/refresh", nil)
			req.AddCookie(&http.Cookie{Name: "refresh_token", Value: "garbage"})
			return req
		}, "Invalid refresh token"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			h.handleRefresh(rec, tc.req())
			if rec.Code != http.StatusUnauthorized || strings.TrimSpace(rec.Body.String()) != `{"error":"`+tc.want+`"}` {
				t.Errorf("got %d %s, want 401 {\"error\":%q}", rec.Code, rec.Body.String(), tc.want)
			}
		})
	}
}

// Within the grace period a rotated refresh token answers with the token it
// was exchanged for and mints no new refresh token, so a client whose
// refreshes race stays signed in; after the window, or once a sign-out has
// revoked the current token, it is refused.
func TestHandleRefresh_RotatedTokenGracePeriod(t *testing.T) {
	for _, tc := range []struct {
		name   string
		before func(t *testing.T, store *memTokenStore, oldJTI, newJTI string)
		wantOK bool
	}{
		{"within the window", func(*testing.T, *memTokenStore, string, string) {}, true},
		{"after the window", func(t *testing.T, store *memTokenStore, oldJTI, _ string) {
			store.mu.Lock()
			defer store.mu.Unlock()
			old := store.tokens[oldJTI]
			rotated := time.Now().Add(-refreshGracePeriod - time.Minute)
			old.RevokedAt = &rotated
			store.tokens[oldJTI] = old
		}, false},
		{"after a sign-out", func(t *testing.T, store *memTokenStore, _, newJTI string) {
			if err := store.RevokeTokenByJTI(context.Background(), newJTI); err != nil {
				t.Fatal(err)
			}
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, store, cfg := newRefreshTestHandler(t)
			refresh, oldJTI := mintAndPersistRefresh(t, store, cfg, "42")
			newJTI := refreshJTI(t, cfg, refreshedUser(t, refreshRequest(h, refresh)))
			tc.before(t, store, oldJTI, newJTI)
			before := len(store.tokens)

			rec := refreshRequest(h, refresh)
			if !tc.wantOK {
				if rec.Code != http.StatusUnauthorized {
					t.Fatalf("reuse status = %d, want 401; body=%s", rec.Code, rec.Body.String())
				}
				return
			}
			if got := refreshJTI(t, cfg, refreshedUser(t, rec)); got != newJTI {
				t.Fatalf("reuse answered refresh JTI %s, want the current %s", got, newJTI)
			}
			if current, _ := store.GetTokenByJTI(context.Background(), newJTI); current.RevokedAt != nil {
				t.Fatal("reuse revoked the current refresh token")
			}
			if added := len(store.tokens) - before; added != 1 {
				t.Fatalf("reuse stored %d tokens, want only a new access token", added)
			}
		})
	}
}

// fakeAPIKeys accepts one key as a principal and refuses the rest.
type fakeAPIKeys struct {
	key       string
	principal Principal
}

func (f fakeAPIKeys) AuthenticateAPIKey(_ context.Context, key string) (Principal, error) {
	if key != f.key {
		return Principal{}, ErrAPIKeyRefused
	}
	return f.principal, nil
}

// AudioBooth's "API Key" sign-in validates the key as the bearer of
// POST /api/authorize. The key signs in as the principal it maps to; any
// other key gets real ABS's bare 401.
func TestAPIKeyBearerAuthorizes(t *testing.T) {
	h, _, _ := newRefreshTestHandler(t)
	h.deps.APIKeys = fakeAPIKeys{key: "sa_good", principal: Principal{UserID: "7", ProfileID: "primary"}}
	h.deps.AccountResolver = func(_ context.Context, userID, profileID string) (Account, error) {
		return Account{Username: userID + "/" + profileID}, nil
	}
	router := chi.NewRouter()
	h.Mount(router)

	for _, tc := range []struct {
		key      string
		wantCode int
	}{
		{"sa_good", http.StatusOK},
		{"sa_scoped_or_unknown", http.StatusUnauthorized},
	} {
		t.Run(tc.key, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/api/authorize", nil)
			req.Header.Set("Authorization", "Bearer "+tc.key)
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			if rec.Code != tc.wantCode {
				t.Fatalf("status = %d, want %d; body=%s", rec.Code, tc.wantCode, rec.Body.String())
			}
			if tc.wantCode != http.StatusOK {
				if rec.Body.String() != "Unauthorized" {
					t.Errorf("body = %q, want Unauthorized", rec.Body.String())
				}
				return
			}
			if user := refreshedUser(t, rec); user["username"] != "7/primary" {
				t.Errorf("username = %v, want the key's principal 7/primary", user["username"])
			}
		})
	}
}
