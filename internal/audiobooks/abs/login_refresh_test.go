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

// noopMediaStore satisfies the MediaStore interface with empty returns.
// abs.New panics on a nil MediaStore, so handler tests that don't exercise
// catalog reads pass this to satisfy the contract.
type noopMediaStore struct{}

func (noopMediaStore) GetAudiobookByID(context.Context, string, catalog.AccessFilter) (*models.MediaItem, error) {
	return nil, nil
}
func (noopMediaStore) GetAudiobooksByIDs(context.Context, []string, catalog.AccessFilter) (map[string]*models.MediaItem, error) {
	return map[string]*models.MediaItem{}, nil
}
func (noopMediaStore) ListAudiobooks(context.Context, int64, int, int, catalog.AccessFilter, ItemsQuery) ([]*models.MediaItem, int, error) {
	return nil, 0, nil
}
func (noopMediaStore) GetMediaFiles(context.Context, string, catalog.AccessFilter) ([]*models.MediaFile, error) {
	return nil, nil
}
func (noopMediaStore) ListAudiobookLibraries(context.Context, catalog.AccessFilter) ([]AudiobookLibrary, error) {
	return nil, nil
}
func (noopMediaStore) StreamAudiobooks(context.Context, int64, catalog.AccessFilter, ItemsQuery, func(int) error, func([]*models.MediaItem) error) error {
	return nil
}
func (noopMediaStore) ListAudiobooksCollapsed(context.Context, int64, int, int, catalog.AccessFilter, ItemsQuery) ([]CollapsedAudiobook, int, error) {
	return nil, 0, nil
}
func (noopMediaStore) SearchAudiobooks(context.Context, int64, string, int, catalog.AccessFilter) ([]*models.MediaItem, error) {
	return nil, nil
}
func (noopMediaStore) LibraryFilterData(context.Context, int64, catalog.AccessFilter) (FilterData, error) {
	return FilterData{}, nil
}
func (noopMediaStore) ListLibraryNarrators(context.Context, int64, catalog.AccessFilter) ([]NarratorSummary, error) {
	return nil, nil
}
func (noopMediaStore) LibraryStats(context.Context, int64, catalog.AccessFilter) (LibraryStats, error) {
	return LibraryStats{}, nil
}

func (noopMediaStore) LibraryTotals(context.Context, int64, catalog.AccessFilter) (LibraryTotals, error) {
	return LibraryTotals{}, nil
}
func (noopMediaStore) ListContinueSeriesShelf(context.Context, int64, string, string, int, catalog.AccessFilter) ([]ContinueSeriesEntry, int, error) {
	return nil, 0, nil
}
func (noopMediaStore) ListRecentSeriesShelf(context.Context, int64, int, catalog.AccessFilter) ([]RecentSeries, int, error) {
	return nil, 0, nil
}
func (noopMediaStore) ListDiscoverShelf(context.Context, int64, string, string, int, catalog.AccessFilter) ([]*models.MediaItem, int, error) {
	return nil, 0, nil
}
func (noopMediaStore) ListNewestAuthorsShelf(context.Context, int64, int, catalog.AccessFilter) ([]ShelfAuthor, int, error) {
	return nil, 0, nil
}
func (noopMediaStore) ListLibraryAuthors(context.Context, int64, int, int, string, bool, catalog.AccessFilter) ([]AuthorSummary, int, error) {
	return nil, 0, nil
}
func (noopMediaStore) ListLibrarySeries(context.Context, int64, int, int, catalog.AccessFilter) ([]SeriesSummary, int, error) {
	return nil, 0, nil
}
func (noopMediaStore) GetAuthorByID(context.Context, string, catalog.AccessFilter) (Author, error) {
	return Author{}, ErrNotFound
}
func (noopMediaStore) SearchLibraryAuthors(context.Context, int64, string, int, catalog.AccessFilter) ([]AuthorSummary, error) {
	return nil, nil
}
func (noopMediaStore) SearchLibrarySeries(context.Context, int64, string, int, catalog.AccessFilter) ([]SeriesSummary, error) {
	return nil, nil
}
func (noopMediaStore) AudiobookPosterPath(context.Context, string) (string, error) {
	return "", ErrNotFound
}
func (noopMediaStore) AuthorPhotoPath(context.Context, string) (string, error) {
	return "", ErrNotFound
}
func (noopMediaStore) GetSeriesByName(context.Context, string, catalog.AccessFilter) (Series, error) {
	return Series{}, ErrNotFound
}
func (noopMediaStore) ListLibrarySeriesPage(context.Context, int64, SeriesQuery, catalog.AccessFilter) ([]SeriesSummary, int, error) {
	return nil, 0, nil
}
func (noopMediaStore) SearchLibraryNarrators(context.Context, int64, string, int, catalog.AccessFilter) ([]NameCount, error) {
	return nil, nil
}
func (noopMediaStore) SearchLibraryGenres(context.Context, int64, string, int, catalog.AccessFilter) ([]NameCount, error) {
	return nil, nil
}
func (noopMediaStore) GetMediaFilesForAudiobooks(context.Context, []string, catalog.AccessFilter) (map[string][]*models.MediaFile, error) {
	return nil, nil
}
func (noopMediaStore) AudiobooksInLibrary(context.Context, int64, []string, catalog.AccessFilter) (map[string]bool, error) {
	return map[string]bool{}, nil
}
func (noopMediaStore) FinishedAudiobooks(context.Context, string, string, []string) (map[string]bool, error) {
	return map[string]bool{}, nil
}

// memTokenStore is an in-memory TokenStore for handleRefresh tests.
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
func (m *memTokenStore) RevokeTokenByJTI(_ context.Context, jti string) error {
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
func (m *memTokenStore) RevokeTokensForPrincipal(_ context.Context, userID, profileID string) error {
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

// staticConfig satisfies ConfigProvider with fixed values.
type staticConfig struct{ secret []byte }

func (s *staticConfig) JWTSecret(_ context.Context) ([]byte, error) { return s.secret, nil }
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

// POST /api/authorize answers the login payload without tokens, as real
// ABS MiscController.authorize, for the bearer's principal.
func TestHandleABSAuthorize_EnvelopeWithoutTokens(t *testing.T) {
	h, _, _ := newRefreshTestHandler(t)
	h.deps.AccountResolver = func(_ context.Context, userID, profileID string) (Account, error) {
		if userID != "15" || profileID != "profile-1" {
			t.Errorf("account resolved for %s/%s", userID, profileID)
		}
		return Account{Username: "sara"}, nil
	}

	req := httptest.NewRequest(http.MethodPost, "/api/authorize", nil)
	req = req.WithContext(context.WithValue(req.Context(), ctxKey{}, ctxAuth{
		UserID:    "15",
		ProfileID: "profile-1",
		Token:     "access.jwt",
	}))
	rec := httptest.NewRecorder()
	h.handleABSAuthorize(rec, req)

	user := refreshedUser(t, rec)
	if user["username"] != "sara" || user["id"] != "15" {
		t.Errorf("user = %v/%v, want sara/15", user["username"], user["id"])
	}
	for _, key := range []string{"accessToken", "refreshToken"} {
		if _, ok := user[key]; ok {
			t.Errorf("authorize user carries %q, which real ABS does not", key)
		}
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
