package abs

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
)

func newBaseTestABSHandler(t *testing.T, deps Dependencies) *Handler {
	t.Helper()
	if deps.LoginLimiter == nil {
		lim := NewLoginLimiter()
		t.Cleanup(lim.Stop)
		deps.LoginLimiter = lim
	}
	return New(deps)
}

type staticDemoSettings string

func (s staticDemoSettings) Get(context.Context, string) (string, error) { return string(s), nil }

type demoPasswordAccounts struct {
	recordingAccounts
	passwordChanged bool
}

func (a *demoPasswordAccounts) ChangePassword(context.Context, string, string, string) error {
	a.passwordChanged = true
	return nil
}

func TestHandleChangePassword_BlockedInDemoMode(t *testing.T) {
	store := &memAdminStore{
		accounts: []AdminAccount{
			{ID: "1", Username: "admin", Admin: true, Enabled: true, PrimaryProfileID: "p-admin"},
			{ID: "2", Username: "demo", Admin: false, Enabled: true, PrimaryProfileID: "p-demo"},
		},
	}
	accts := &demoPasswordAccounts{recordingAccounts: recordingAccounts{store: store}}
	h := newBaseTestABSHandler(t, Dependencies{
		MediaStore:   noopMediaStore{},
		Admin:        store,
		DemoSettings: staticDemoSettings("true"),
		AccountIsAdmin: func(_ context.Context, userID string) (bool, error) {
			return userID == "1", nil
		},
	})
	h.SetAccountManager(accts)

	// Non-admin user in demo mode must be refused with 403 before calling ChangePassword.
	req := httptest.NewRequest(http.MethodPatch, "/api/me/password", strings.NewReader(`{"password":"old","newPassword":"newpassword123"}`))
	req = req.WithContext(context.WithValue(req.Context(), ctxKey{}, ctxAuth{UserID: "2", ProfileID: "p-demo", JTI: "jti-demo"}))
	rec := httptest.NewRecorder()
	h.handleChangePassword(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("demo non-admin PATCH /api/me/password = %d, want 403", rec.Code)
	}
	if accts.passwordChanged {
		t.Fatal("ChangePassword was called for a demo-restricted user")
	}

	// Admin user in demo mode is still permitted.
	req = httptest.NewRequest(http.MethodPatch, "/api/me/password", strings.NewReader(`{"password":"old","newPassword":"newpassword123"}`))
	req = req.WithContext(context.WithValue(req.Context(), ctxKey{}, ctxAuth{UserID: "1", ProfileID: "p-admin", JTI: "jti-admin"}))
	rec = httptest.NewRecorder()
	h.handleChangePassword(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("demo admin PATCH /api/me/password = %d, want 200", rec.Code)
	}
	if !accts.passwordChanged {
		t.Fatal("ChangePassword was not called for an admin user")
	}
}

type adminStoreWithAudioIDs struct {
	*memAdminStore
	allIDs   []int
	audioIDs []int
}

func (s *adminStoreWithAudioIDs) ListLibraryIDs(context.Context) ([]int, error) {
	return slices.Clone(s.allIDs), nil
}

func (s *adminStoreWithAudioIDs) ListAudiobookLibraryIDs(context.Context) ([]int, error) {
	return slices.Clone(s.audioIDs), nil
}

func TestHandleCreateAndUpdateUser_LibraryIsolation(t *testing.T) {
	// Server has enabled audiobook lib 1, disabled audiobook lib 2, and movie lib 7.
	baseStore := &memAdminStore{
		accounts: []AdminAccount{{ID: "1", Username: "admin", Admin: true, Enabled: true}},
	}
	store := &adminStoreWithAudioIDs{memAdminStore: baseStore, allIDs: []int{1, 2, 7}, audioIDs: []int{1, 2}}
	accts := &recordingAccounts{store: baseStore}
	h := newBaseTestABSHandler(t, Dependencies{
		MediaStore:     newCatalogStub("One"),
		Admin:          store,
		AccessResolver: ownerAccessResolver{admin: true},
	})
	h.SetAccountManager(accts)

	// Creating a restricted user selecting the one enabled audiobook library must
	// not fail open to nil and must not grant the movie library (7).
	req := httptest.NewRequest(http.MethodPost, "/api/users", strings.NewReader(
		`{"username":"reader","password":"pw","permissions":{"accessAllLibraries":false},"librariesAccessible":["1"]}`))
	req = req.WithContext(context.WithValue(req.Context(), ctxKey{}, ctxAuth{UserID: "1", JTI: "jti-1"}))
	rec := httptest.NewRecorder()
	h.handleCreateUser(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("create restricted user = %d %s, want 200", rec.Code, rec.Body.String())
	}
	created := accts.created[0]
	if created.LibraryIDs == nil || !slices.Equal(created.LibraryIDs, []int{1}) {
		t.Fatalf("created.LibraryIDs = %#v, want []int{1}", created.LibraryIDs)
	}

	// libraryChange with accessAll=false on an unrestricted user must not preserve
	// disabled audiobook library 2 as a "non-audio" library, and must not fail open.
	restrict, err := h.libraryChange(context.Background(), false, []string{"1"})
	if err != nil {
		t.Fatalf("libraryChange(false): %v", err)
	}
	next, changed := restrict(nil)
	if !changed || !slices.Equal(next, []int{1, 7}) {
		t.Fatalf("restrict(nil) = (%#v, %v), want ([]int{1, 7}, true)", next, changed)
	}

	// Restoring accessAll=true when all non-audio libraries are present restores nil.
	restore, err := h.libraryChange(context.Background(), true, nil)
	if err != nil {
		t.Fatalf("libraryChange(true): %v", err)
	}
	next, changed = restore([]int{1, 7})
	if !changed || next != nil {
		t.Fatalf("restore([1, 7]) = (%#v, %v), want (nil, true)", next, changed)
	}
}

type failingLookupTokenStore struct{ *memTokenStore }

func (failingLookupTokenStore) GetTokenByJTI(context.Context, string) (ABSToken, error) {
	return ABSToken{}, errors.New("connection refused")
}

func TestBearerAuth_StoreErrorReturns503Not401(t *testing.T) {
	cfg := &staticConfig{secret: []byte("test-secret-32-bytes-aaaaaaaaaaaaa")}
	tok, err := IssueAccessToken(cfg.secret, "1", "p1", nil, "jti-1", time.Hour)
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	h := newBaseTestABSHandler(t, Dependencies{
		Config:     cfg,
		TokenStore: failingLookupTokenStore{memTokenStore: newMemTokenStore()},
		MediaStore: noopMediaStore{},
	})

	r := chi.NewRouter()
	h.Mount(r)
	req := httptest.NewRequest(http.MethodGet, "/api/me", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503 on token store outage (not 401)", rec.Code)
	}
}

type accessFilteredBookmarkMedia struct {
	noopMediaStore
	allowed string
	hidden  string
}

func (m accessFilteredBookmarkMedia) GetAudiobookByID(_ context.Context, contentID string, access catalog.AccessFilter) (*models.MediaItem, error) {
	if contentID == m.allowed {
		return &models.MediaItem{ContentID: m.allowed, Type: "audiobook"}, nil
	}
	if contentID == m.hidden && access.AllowedLibraryIDs == nil {
		return &models.MediaItem{ContentID: m.hidden, Type: "audiobook"}, nil
	}
	return nil, nil
}

func (m accessFilteredBookmarkMedia) GetAudiobooksByIDs(_ context.Context, ids []string, access catalog.AccessFilter) (map[string]*models.MediaItem, error) {
	out := map[string]*models.MediaItem{}
	for _, id := range ids {
		if it, _ := m.GetAudiobookByID(context.Background(), id, access); it != nil {
			out[id] = it
		}
	}
	return out, nil
}

type restrictedAccessResolver struct{ libs []int }

func (r restrictedAccessResolver) ResolveABSAccess(context.Context, string, string) (catalog.AccessFilter, error) {
	return catalog.AccessFilter{AllowedLibraryIDs: r.libs}, nil
}

func (r restrictedAccessResolver) ResolveABSOwnerAccess(context.Context, string, string) (catalog.AccessFilter, bool, error) {
	return catalog.AccessFilter{AllowedLibraryIDs: r.libs}, false, nil
}

func TestBookmarks_AccessFilterAndNoExistenceOracle(t *testing.T) {
	bstore := newMemBookmarkStore()
	_, _ = bstore.Upsert(context.Background(), "1", "p1", "visible-book", 10, "Visible")
	_, _ = bstore.Upsert(context.Background(), "1", "p1", "hidden-book", 20, "Hidden")

	h := newBaseTestABSHandler(t, Dependencies{
		MediaStore:     accessFilteredBookmarkMedia{allowed: "visible-book", hidden: "hidden-book"},
		BookmarkStore:  bstore,
		AccessResolver: restrictedAccessResolver{libs: []int{1}},
	})

	// GET /api/me/bookmarks drops bookmarks for hidden books.
	rec := dispatchABSWithParams(http.MethodGet, "/api/me/bookmarks", nil, nil, "1", "p1", h.handleMyBookmarks)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/me/bookmarks = %d", rec.Code)
	}
	var all bookmarksBody
	if err := json.Unmarshal(rec.Body.Bytes(), &all); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(all.Bookmarks) != 1 || all.Bookmarks[0].LibraryItemID != "visible-book" {
		t.Fatalf("bookmarks = %+v, want only visible-book", all.Bookmarks)
	}

	// GET /api/me/bookmarks/{hidden} answers 404 (not 403 existence oracle).
	rec = dispatchABSWithParams(http.MethodGet, "/api/me/bookmarks/hidden-book", map[string]string{"libraryItemId": "hidden-book"}, nil, "1", "p1", h.handleMyItemBookmarks)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("GET /api/me/bookmarks/hidden-book = %d, want 404 (no existence oracle)", rec.Code)
	}
}

type ownerAccessResolver struct{ admin bool }

func (o ownerAccessResolver) ResolveABSAccess(context.Context, string, string) (catalog.AccessFilter, error) {
	return catalog.AccessFilter{}, nil
}

func (o ownerAccessResolver) ResolveABSOwnerAccess(context.Context, string, string) (catalog.AccessFilter, bool, error) {
	return catalog.AccessFilter{}, o.admin, nil
}

type closingSessionStore struct {
	fakePlaybackSessionStore
	closedSessions []ABSPlaybackSession
}

func (s *closingSessionStore) CloseOpenSessionsForPrincipalReturning(context.Context, string, string) ([]ABSPlaybackSession, error) {
	return s.closedSessions, nil
}

func (s *closingSessionStore) CloseOpenSessionsForFamilyReturning(_ context.Context, _, _, _ string) ([]ABSPlaybackSession, error) {
	return s.closedSessions, nil
}

type trackingNativeSessions struct {
	PlaybackSessionManager

	finished []string
}

func (t *trackingNativeSessions) BeginTransport(string) error { return nil }
func (t *trackingNativeSessions) EndTransport(string) error   { return nil }
func (t *trackingNativeSessions) FinishSession(_ context.Context, sessionID string) error {
	t.finished = append(t.finished, sessionID)
	return nil
}
