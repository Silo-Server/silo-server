package abs

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/catalog"
)

// Only these two inert seams are used: no auth handler or token store is wired.
type envelopeScopeResolver struct {
	AccessResolver
	resolve func(context.Context, string, string) (catalog.AccessFilter, error)
}

func (s envelopeScopeResolver) ResolveABSAccess(ctx context.Context, userID, profileID string) (catalog.AccessFilter, error) {
	return s.resolve(ctx, userID, profileID)
}

type envelopeLibraryStore struct {
	MediaStore
	list func(context.Context, catalog.AccessFilter) ([]AudiobookLibrary, error)
}

func (s envelopeLibraryStore) ListAudiobookLibraries(ctx context.Context, filter catalog.AccessFilter) ([]AudiobookLibrary, error) {
	return s.list(ctx, filter)
}

func TestLoginEnvelopeScope_ExplicitPrincipalAndFilter(t *testing.T) {
	for _, tc := range []struct {
		name      string
		profileID string
		filter    catalog.AccessFilter
		libraries []AudiobookLibrary
	}{
		{name: "unrestricted", profileID: "reader", libraries: []AudiobookLibrary{{ID: 71, Name: "Books"}}},
		{name: "empty allowlist", profileID: "reader", filter: catalog.AccessFilter{AllowedLibraryIDs: []int{}}},
		{name: "subset", profileID: "reader", filter: catalog.AccessFilter{AllowedLibraryIDs: []int{71}}, libraries: []AudiobookLibrary{{ID: 71, Name: "Books"}}},
		{name: "disabled library", profileID: "reader", filter: catalog.AccessFilter{DisabledLibraryIDs: []int{73}}, libraries: []AudiobookLibrary{{ID: 71, Name: "Books"}}},
		{name: "resolved policy scope", profileID: "reader", filter: catalog.AccessFilter{AllowedLibraryIDs: []int{71, 73}, DisabledLibraryIDs: []int{73}}, libraries: []AudiobookLibrary{{ID: 71, Name: "Books"}}},
		{name: "account scope", filter: catalog.AccessFilter{AllowedLibraryIDs: []int{71}}, libraries: []AudiobookLibrary{{ID: 71, Name: "Books"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			principal := ctxAuth{UserID: "42", ProfileID: tc.profileID}
			// Even ambient context naming another principal cannot choose the scope.
			ctx := context.WithValue(t.Context(), ctxKey{}, ctxAuth{UserID: "99", ProfileID: "other"})
			resolveCalls, listCalls := 0, 0
			h := &Handler{deps: Dependencies{
				AccessResolver: envelopeScopeResolver{resolve: func(gotCtx context.Context, userID, profileID string) (catalog.AccessFilter, error) {
					resolveCalls++
					if gotCtx != ctx || userID != principal.UserID || profileID != principal.ProfileID {
						t.Fatal("resolver did not receive the explicit principal and context")
					}
					return tc.filter, nil
				}},
				MediaStore: envelopeLibraryStore{list: func(gotCtx context.Context, filter catalog.AccessFilter) ([]AudiobookLibrary, error) {
					listCalls++
					if gotCtx != ctx || !reflect.DeepEqual(filter, tc.filter) {
						t.Fatalf("library scope changed: got %#v, want %#v", filter, tc.filter)
					}
					return tc.libraries, nil
				}},
			}}
			env := h.loginEnvelope(ctx, principal, "Reader", nil)
			if resolveCalls != 1 || listCalls != 1 {
				t.Fatalf("resolve/list calls = %d/%d, want 1/1", resolveCalls, listCalls)
			}
			assertEnvelopeLibraryMetadata(t, env, tc.libraries, tc.filter.AllowedLibraryIDs == nil)
			if user := envelopeUser(t, env); user.ID != principal.UserID || user.Username != "Reader" {
				t.Fatalf("envelope principal = %+v", user)
			}
		})
	}
}

func TestLoginEnvelopeScope_ErrorsOmitMetadata(t *testing.T) {
	for _, tc := range []struct {
		name       string
		resolveErr error
		listErr    error
		wantLists  int
	}{
		{name: "resolution failure", resolveErr: errors.New("scope unavailable")},
		{name: "partial listing failure", listErr: errors.New("listing unavailable"), wantLists: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			listCalls := 0
			h := &Handler{deps: Dependencies{
				AccessResolver: envelopeScopeResolver{resolve: func(context.Context, string, string) (catalog.AccessFilter, error) {
					return catalog.AccessFilter{AllowedLibraryIDs: []int{71}}, tc.resolveErr
				}},
				MediaStore: envelopeLibraryStore{list: func(context.Context, catalog.AccessFilter) ([]AudiobookLibrary, error) {
					listCalls++
					return []AudiobookLibrary{{ID: 71, Name: "Partial"}}, tc.listErr
				}},
			}}
			env := h.loginEnvelope(t.Context(), ctxAuth{UserID: "42", ProfileID: "reader"}, "Reader", nil)
			if listCalls != tc.wantLists {
				t.Fatalf("library calls = %d, want %d", listCalls, tc.wantLists)
			}
			assertEnvelopeLibraryMetadata(t, env, nil, false)
		})
	}
}

func TestLoginEnvelopeScope_LegacyResolverFallback(t *testing.T) {
	listed := false
	h := &Handler{deps: Dependencies{MediaStore: envelopeLibraryStore{list: func(_ context.Context, filter catalog.AccessFilter) ([]AudiobookLibrary, error) {
		listed = true
		want := catalog.AccessFilter{UserID: 42, ProfileID: "reader"}
		if !reflect.DeepEqual(filter, want) {
			t.Fatalf("legacy scope = %#v, want %#v", filter, want)
		}
		return nil, nil
	}}}}
	env := h.loginEnvelope(t.Context(), ctxAuth{UserID: "42", ProfileID: "reader"}, "", nil)
	if !listed {
		t.Fatal("legacy resolver fallback did not list libraries")
	}
	assertEnvelopeLibraryMetadata(t, env, nil, true)
}

// assertEnvelopeLibraryMetadata checks the library facts the envelope
// derives from the principal's scope: the default library, and the user's
// librariesAccessible and accessAllLibraries.
func assertEnvelopeLibraryMetadata(t *testing.T, env map[string]any, libraries []AudiobookLibrary, allLibraries bool) {
	t.Helper()
	var defaultID any
	want := []string{}
	for i, library := range libraries {
		if i == 0 {
			defaultID = audiobookLibraryID(library)
		}
		if !allLibraries {
			want = append(want, audiobookLibraryID(library))
		}
	}
	if env["userDefaultLibraryId"] != defaultID {
		t.Fatalf("userDefaultLibraryId = %v, want %v", env["userDefaultLibraryId"], defaultID)
	}
	user := envelopeUser(t, env)
	if !reflect.DeepEqual(user.LibrariesAccessible, want) {
		t.Fatalf("librariesAccessible = %#v, want %#v", user.LibrariesAccessible, want)
	}
	if user.Permissions.AccessAllLibraries != allLibraries {
		t.Fatalf("accessAllLibraries = %v, want %v", user.Permissions.AccessAllLibraries, allLibraries)
	}
}

// envelopeUser returns a login envelope's user object as clients decode it.
func envelopeUser(t *testing.T, env map[string]any) absUser {
	t.Helper()
	b, err := json.Marshal(env["user"])
	if err != nil {
		t.Fatalf("encode user: %v", err)
	}
	var user absUser
	if err := json.Unmarshal(b, &user); err != nil {
		t.Fatalf("decode user: %v", err)
	}
	return user
}

// profileScopedHandler wires the token handlers to a resolver that gives the
// "kid" profile library 72 only, over a store holding libraries 71 and 72.
func profileScopedHandler(t *testing.T) (*Handler, *memTokenStore, *staticConfig) {
	t.Helper()
	h, store, cfg := newRefreshTestHandler(t)
	h.deps.AccessResolver = envelopeScopeResolver{resolve: func(_ context.Context, userID, profileID string) (catalog.AccessFilter, error) {
		if userID == "42" && profileID == "kid" {
			return catalog.AccessFilter{AllowedLibraryIDs: []int{72}}, nil
		}
		return catalog.AccessFilter{}, nil
	}}
	h.deps.MediaStore = envelopeLibraryStore{list: func(_ context.Context, filter catalog.AccessFilter) ([]AudiobookLibrary, error) {
		var out []AudiobookLibrary
		for _, lib := range []AudiobookLibrary{{ID: 71, Name: "Books"}, {ID: 72, Name: "Kids"}} {
			if filter.AllowedLibraryIDs == nil || slices.Contains(filter.AllowedLibraryIDs, int(lib.ID)) {
				out = append(out, lib)
			}
		}
		return out, nil
	}}
	return h, store, cfg
}

// The token routes run outside bearerAuth, so the envelope has to take the
// profile from the credentials the handler just checked.
func TestTokenHandlers_ScopeLibrariesToAuthenticatedProfile(t *testing.T) {
	want := []AudiobookLibrary{{ID: 72, Name: "Kids"}}

	t.Run("login", func(t *testing.T) {
		h, _, _ := profileScopedHandler(t)
		rec := httptest.NewRecorder()
		h.completeLogin(rec, httptest.NewRequest(http.MethodPost, "/login", nil), Principal{UserID: "42", ProfileID: "kid", DisplayName: "Kid", LoginSessionID: "login-kid"})
		assertResponseLibraries(t, rec, want)
	})

	t.Run("refresh", func(t *testing.T) {
		h, store, cfg := profileScopedHandler(t)
		refresh, err := IssueRefreshToken(cfg.secret, "42", "kid", nil, "kid-refresh", time.Hour)
		if err != nil {
			t.Fatalf("mint refresh: %v", err)
		}
		if err := store.InsertToken(t.Context(), ABSToken{ID: "kid-refresh", UserID: "42", ProfileID: "kid", Type: "refresh", JTI: "kid-refresh", ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
			t.Fatalf("insert: %v", err)
		}
		req := httptest.NewRequest(http.MethodPost, "/auth/refresh", nil)
		req.Header.Set("x-refresh-token", refresh)
		rec := httptest.NewRecorder()
		h.handleRefresh(rec, req)
		assertResponseLibraries(t, rec, want)
	})

	t.Run("authorize", func(t *testing.T) {
		h, _, _ := profileScopedHandler(t)
		req := httptest.NewRequest(http.MethodPost, "/api/authorize", nil)
		req = req.WithContext(context.WithValue(req.Context(), ctxKey{}, ctxAuth{UserID: "42", ProfileID: "kid", Token: "access.jwt"}))
		rec := httptest.NewRecorder()
		h.handleABSAuthorize(rec, req)
		assertResponseLibraries(t, rec, want)
	})
}

func assertResponseLibraries(t *testing.T, rec *httptest.ResponseRecorder, want []AudiobookLibrary) {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var env struct {
		User struct {
			LibrariesAccessible []string `json:"librariesAccessible"`
		} `json:"user"`
		UserDefaultLibraryID string `json:"userDefaultLibraryId"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("decode: %v", err)
	}
	ids := []string{}
	for _, lib := range want {
		ids = append(ids, audiobookLibraryID(lib))
	}
	if !slices.Equal(env.User.LibrariesAccessible, ids) {
		t.Fatalf("librariesAccessible = %v, want %v", env.User.LibrariesAccessible, ids)
	}
	if env.UserDefaultLibraryID != audiobookLibraryID(want[0]) {
		t.Fatalf("userDefaultLibraryId = %q, want %q", env.UserDefaultLibraryID, audiobookLibraryID(want[0]))
	}
}

// absUserKeys is real ABS User.toOldJSONForBrowser's key set.
var absUserKeys = []string{
	"bookmarks", "createdAt", "email", "hasOpenIDLink", "id", "isActive", "isLocked", "itemTagsSelected",
	"lastSeen", "librariesAccessible", "mediaProgress", "permissions", "seriesHideFromContinueListening",
	"token", "type", "username",
}

// /login answers real ABS's payload: exactly its top-level and user keys,
// user.accessToken always, and the refresh token in user.refreshToken only
// with "x-return-tokens: true", otherwise null and in the refresh_token
// cookie.
func TestLoginEnvelope_ABSKeysAndRefreshTokenDelivery(t *testing.T) {
	for _, tc := range []struct {
		name       string
		returnBody bool
	}{
		{"x-return-tokens", true},
		{"cookie", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, _, _ := newRefreshTestHandler(t)
			req := httptest.NewRequest(http.MethodPost, "/login", nil)
			if tc.returnBody {
				req.Header.Set("x-return-tokens", "true")
			}
			rec := httptest.NewRecorder()
			h.completeLogin(rec, req, Principal{UserID: "42", ProfileID: "p", DisplayName: "Reader", LoginSessionID: "login-1"})
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d; body=%s", rec.Code, rec.Body.String())
			}
			var env map[string]json.RawMessage
			if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
				t.Fatalf("decode: %v", err)
			}
			if got := slices.Sorted(maps.Keys(env)); !slices.Equal(got, []string{"Source", "ereaderDevices", "serverSettings", "user", "userDefaultLibraryId"}) {
				t.Errorf("envelope keys = %v", got)
			}
			var user map[string]any
			if err := json.Unmarshal(env["user"], &user); err != nil {
				t.Fatalf("decode user: %v", err)
			}
			wantKeys := slices.Sorted(slices.Values(append(slices.Clone(absUserKeys), "accessToken", "refreshToken")))
			if got := slices.Sorted(maps.Keys(user)); !slices.Equal(got, wantKeys) {
				t.Errorf("user keys = %v, want %v", got, wantKeys)
			}
			if _, ok := user["accessToken"].(string); !ok {
				t.Errorf("user.accessToken = %v, want a token", user["accessToken"])
			}
			_, inBody := user["refreshToken"].(string)
			inCookie := strings.Contains(rec.Header().Get("Set-Cookie"), "refresh_token=")
			if inBody != tc.returnBody || inCookie == tc.returnBody {
				t.Errorf("refresh token in body = %v, in cookie = %v; want body %v", inBody, inCookie, tc.returnBody)
			}
		})
	}
}

// The user object reports the account's Silo role and policy: the Owner is
// ABS's root user, another acting admin an admin, and a household member of
// an admin account a user; delete and upload stay off for everyone; explicit
// content follows the profile's maturity limits. An account that cannot be
// read falls back to the least-privileged user.
func TestUserObject_TypeAndPermissions(t *testing.T) {
	created := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	for _, tc := range []struct {
		name        string
		account     Account
		accountErr  error
		filter      catalog.AccessFilter
		wantType    string
		wantName    string
		wantEmail   any
		wantAdmin   bool
		wantExplict bool
	}{
		{"owner", Account{Username: "owner", Email: "o@example.com", Owner: true, ActingAdmin: true, CreatedAt: created}, nil, catalog.AccessFilter{}, "root", "owner", "o@example.com", true, true},
		{"admin", Account{Username: "admin", ActingAdmin: true, CreatedAt: created}, nil, catalog.AccessFilter{}, "admin", "admin", nil, true, true},
		{"household member of the owner", Account{Username: "kid", Owner: true, CreatedAt: created}, nil,
			catalog.AccessFilter{MaturityLimits: access.MaturityLimits{MaxContentRating: "PG"}}, "user", "kid", nil, false, false},
		{"profile that only hides custom tags", Account{Username: "teen", Owner: true, CreatedAt: created}, nil,
			catalog.AccessFilter{MaturityLimits: access.MaturityLimits{}.WithExcludedTags([]string{"Gore"})}, "user", "teen", nil, false, true},
		{"account unreadable", Account{}, errors.New("db down"), catalog.AccessFilter{}, "user", "7", nil, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := New(Dependencies{
				MediaStore:      noopMediaStore{},
				AccessResolver:  envelopeScopeResolver{resolve: func(context.Context, string, string) (catalog.AccessFilter, error) { return tc.filter, nil }},
				AccountResolver: func(context.Context, string, string) (Account, error) { return tc.account, tc.accountErr },
			})
			rec := dispatchABSWithParams(http.MethodGet, "/api/me", nil, nil, "7", "p", h.handleMe)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d; body=%s", rec.Code, rec.Body.String())
			}
			var user struct {
				Username    string         `json:"username"`
				Email       any            `json:"email"`
				Type        string         `json:"type"`
				Token       string         `json:"token"`
				CreatedAt   int64          `json:"createdAt"`
				Permissions absPermissions `json:"permissions"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &user); err != nil {
				t.Fatalf("decode: %v", err)
			}
			if user.Type != tc.wantType || user.Username != tc.wantName || user.Email != tc.wantEmail || user.Token != "" {
				t.Errorf("type/username/email/token = %q/%q/%v/%q, want %q/%q/%v/\"\"", user.Type, user.Username, user.Email, user.Token, tc.wantType, tc.wantName, tc.wantEmail)
			}
			if tc.accountErr == nil && user.CreatedAt != created.UnixMilli() {
				t.Errorf("createdAt = %d, want %d", user.CreatedAt, created.UnixMilli())
			}
			p := user.Permissions
			if p.Update != tc.wantAdmin || p.Delete != tc.wantAdmin || p.Upload != tc.wantAdmin || p.CreateEreader != tc.wantAdmin || p.AccessExplicitContent != tc.wantExplict {
				t.Errorf("permissions = %+v, want update/delete/upload/createEreader %v, explicit %v", p, tc.wantAdmin, tc.wantExplict)
			}
		})
	}
}
