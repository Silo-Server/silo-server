package abs

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/Silo-Server/silo-server/internal/catalog"
)

// memAdminStore is an in-memory AdminStore. Library 1 is the audiobook
// library; library 7 is a movie library this listener does not show.
type memAdminStore struct {
	AdminStore

	accounts []AdminAccount
	sessions []AdminSession
	keys     []AdminAPIKey
	query    AdminSessionQuery
}

func (m *memAdminStore) ListAccounts(context.Context) ([]AdminAccount, error) {
	return slices.Clone(m.accounts), nil
}

func (m *memAdminStore) GetAccount(_ context.Context, id string) (AdminAccount, error) {
	for _, a := range m.accounts {
		if a.ID == id {
			return a, nil
		}
	}
	return AdminAccount{}, ErrNotFound
}

func (m *memAdminStore) ListLibraryIDs(context.Context) ([]int, error) { return []int{1, 7}, nil }

func (m *memAdminStore) OnlineAccounts(context.Context, time.Time) (map[string]int, error) {
	return map[string]int{"2": 2}, nil
}

func (m *memAdminStore) ListSessions(_ context.Context, q AdminSessionQuery) ([]AdminSession, int, error) {
	m.query = q
	return slices.Clone(m.sessions), len(m.sessions), nil
}

func (m *memAdminStore) ListOpenSessions(context.Context) ([]AdminSession, error) {
	return slices.Clone(m.sessions), nil
}

func (m *memAdminStore) ServerStats(context.Context) (ServerStats, error) {
	return ServerStats{NumItems: 2, TotalSize: 300, NumAudioFiles: 5}, nil
}

func (m *memAdminStore) YearStats(context.Context, time.Time, time.Time) (YearStats, error) {
	return YearStats{NumListeningSessions: 3, TotalListeningTime: 90, Listening: map[string]float64{"b1": 90}}, nil
}

func (m *memAdminStore) ListAPIKeys(context.Context) ([]AdminAPIKey, error) {
	return slices.Clone(m.keys), nil
}

// recordingAccounts is an AccountManager that records what it was asked.
type recordingAccounts struct {
	AccountManager

	store     *memAdminStore
	created   []NewAccount
	updated   []AccountChanges
	deleted   []string
	createErr error
	updateErr error
	deleteErr error
}

func (r *recordingAccounts) CreateAccount(_ context.Context, _ string, in NewAccount) (string, error) {
	if r.createErr != nil {
		return "", r.createErr
	}
	r.created = append(r.created, in)
	r.store.accounts = append(r.store.accounts, AdminAccount{ID: "50", Username: in.Username, Admin: in.Admin, Enabled: !in.Disabled})
	return "50", nil
}

func (r *recordingAccounts) UpdateAccount(_ context.Context, _, _ string, ch AccountChanges) error {
	if r.updateErr != nil {
		return r.updateErr
	}
	r.updated = append(r.updated, ch)
	return nil
}

func (r *recordingAccounts) DeleteAccount(_ context.Context, _, userID string) error {
	if r.deleteErr != nil {
		return r.deleteErr
	}
	r.deleted = append(r.deleted, userID)
	return nil
}

// accountAdminHarness serves the ABS router with account "1" an acting admin,
// "9" the server Owner (root) and "2" an ordinary account.
type accountAdminHarness struct {
	*libraryContentHarness
	store    *memAdminStore
	accounts *recordingAccounts
	sessions *fakePlaybackSessionStore
}

func acctNewAdminHarness(t *testing.T) *accountAdminHarness {
	t.Helper()
	hb := &libraryContentHarness{
		t:      t,
		cfg:    &staticConfig{secret: []byte("test-secret-32-bytes-aaaaaaaaaaaaa")},
		tokens: newMemTokenStore(),
		minted: map[string]string{},
		media:  newCatalogStub("One"),
		owners: newFakeOwnerResolver(),
	}
	for _, uid := range []string{"1", "2", "3", "9"} {
		hb.owners.set(uid, "", catalog.AccessFilter{})
	}
	hb.owners.demote("2")
	hb.owners.demote("3")
	created := time.UnixMilli(1_700_000_000_000)
	store := &memAdminStore{accounts: []AdminAccount{
		{ID: "9", Username: "owner", Admin: true, Owner: true, Enabled: true, CreatedAt: created},
		{ID: "1", Username: "admin", Admin: true, Enabled: true, CreatedAt: created},
		{ID: "2", Username: "member", Enabled: true, CreatedAt: created},
	}}
	ax := &accountAdminHarness{
		libraryContentHarness: hb,
		store:                 store,
		accounts:              &recordingAccounts{store: store},
		sessions:              &fakePlaybackSessionStore{},
	}
	h := New(Dependencies{
		Config:               hb.cfg,
		TokenStore:           hb.tokens,
		MediaStore:           hb.media,
		AccessResolver:       hb.owners,
		Admin:                store,
		PlaybackSessionStore: ax.sessions,
		AccountResolver: func(_ context.Context, userID, _ string) (Account, error) {
			return Account{Owner: userID == "9", ActingAdmin: userID != "2"}, nil
		},
	})
	h.SetAccountManager(ax.accounts)
	r := chi.NewRouter()
	h.Mount(r)
	hb.router = r
	return ax
}

// The admin routes answer an ordinary account as Audiobookshelf answers a
// non-admin: 403, or 404 for the session listings, and serve an admin.
func TestABSAdminRoutesRequireAnAdmin(t *testing.T) {
	ax := acctNewAdminHarness(t)
	for _, tc := range []struct {
		method, path, body string
		member, admin      int
	}{
		{http.MethodGet, "/api/users", "", http.StatusForbidden, http.StatusOK},
		{http.MethodGet, "/api/users/online", "", http.StatusForbidden, http.StatusOK},
		{http.MethodGet, "/api/users/1", "", http.StatusForbidden, http.StatusOK},
		{http.MethodPost, "/api/users", `{}`, http.StatusForbidden, http.StatusBadRequest},
		{http.MethodPatch, "/api/users/2", `{}`, http.StatusForbidden, http.StatusOK},
		{http.MethodDelete, "/api/users/2", "", http.StatusForbidden, http.StatusOK},
		{http.MethodGet, "/api/users/1/listening-sessions", "", http.StatusForbidden, http.StatusOK},
		{http.MethodGet, "/api/sessions", "", http.StatusNotFound, http.StatusOK},
		{http.MethodGet, "/api/sessions/open", "", http.StatusNotFound, http.StatusOK},
		{http.MethodPost, "/api/sessions/batch/delete", `{}`, http.StatusForbidden, http.StatusBadRequest},
		{http.MethodGet, "/api/api-keys", "", http.StatusForbidden, http.StatusOK},
		{http.MethodGet, "/api/stats/server", "", http.StatusForbidden, http.StatusOK},
		{http.MethodGet, "/api/stats/year/2026", "", http.StatusForbidden, http.StatusOK},
		{http.MethodGet, "/api/auth-settings", "", http.StatusForbidden, http.StatusOK},
		{http.MethodGet, "/auth/openid/config", "", http.StatusForbidden, http.StatusBadRequest},
	} {
		if code, body := ax.do("2", tc.method, tc.path, tc.body); code != tc.member {
			t.Errorf("member %s %s = %d %q, want %d", tc.method, tc.path, code, body, tc.member)
		}
		if code, body := ax.do("1", tc.method, tc.path, tc.body); code != tc.admin {
			t.Errorf("admin %s %s = %d %q, want %d", tc.method, tc.path, code, body, tc.admin)
		}
	}
	// An ordinary account reads its own listening sessions.
	if code, _ := ax.do("2", http.MethodGet, "/api/users/2/listening-stats", ""); code != http.StatusOK {
		t.Errorf("own listening stats = %d, want 200", code)
	}
}

// PATCH and DELETE /api/users/{id} keep ABS's root rules and Silo's own
// account safeguards.
func TestABSUpdateAndDeleteUserRules(t *testing.T) {
	ax := acctNewAdminHarness(t)
	code, body := ax.doJSON("1", http.MethodPatch, "/api/users/2", `{"type":"admin","isActive":false,"permissions":{"accessAllLibraries":true}}`)
	if code != http.StatusOK || body["success"] != true {
		t.Fatalf("update = %d %v", code, body)
	}
	ch := ax.accounts.updated[0]
	if ch.Admin == nil || !*ch.Admin || ch.Enabled == nil || *ch.Enabled || ch.Libraries != nil {
		t.Fatalf("changes = %+v; want admin, disabled, libraries untouched", ch)
	}
	if code, _ := ax.do("1", http.MethodPatch, "/api/users/9", `{"username":"x"}`); code != http.StatusForbidden {
		t.Errorf("admin changing root = %d, want 403", code)
	}
	if code, _ := ax.do("9", http.MethodPatch, "/api/users/9", `{"type":"user"}`); code != http.StatusOK || len(ax.accounts.updated) != 1 {
		t.Errorf("root changing its own type = %d with %d updates; want 200, type ignored", code, len(ax.accounts.updated))
	}
	if code, text := ax.do("1", http.MethodPatch, "/api/users/2", `{"token":null}`); code != http.StatusBadRequest || text != `Key "token" cannot be updated` {
		t.Errorf("token update = %d %q", code, text)
	}
	ax.accounts.updateErr = ErrAdminSecondFactor
	if code, text := ax.do("1", http.MethodPatch, "/api/users/2", `{"email":"moved@example.test"}`); code != http.StatusForbidden || !strings.Contains(text, "two-step sign-in") {
		t.Errorf("a change that needs a second step = %d %q, want 403 naming two-step sign-in", code, text)
	}
	if code, _ := ax.do("1", http.MethodDelete, "/api/users/1", ""); code != http.StatusBadRequest {
		t.Errorf("deleting self = %d, want 400", code)
	}
	if code, _ := ax.do("1", http.MethodDelete, "/api/users/9", ""); code != http.StatusForbidden {
		t.Errorf("deleting root = %d, want 403", code)
	}
	if code, _ := ax.do("1", http.MethodDelete, "/api/users/404", ""); code != http.StatusNotFound {
		t.Errorf("deleting an unknown user = %d, want 404", code)
	}
	// An avatar write on the account holds its lock: the delete is a retryable
	// 503 and deletes nothing.
	ax.accounts.deleteErr = RetryLaterError{Seconds: 30}
	busy := httptest.NewRequest(http.MethodDelete, "/api/users/2", nil)
	busy.Header.Set("Authorization", "Bearer "+ax.minted["1"])
	rec := httptest.NewRecorder()
	ax.router.ServeHTTP(rec, busy)
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") != "30" || len(ax.accounts.deleted) != 0 {
		t.Errorf("delete behind a held avatar lock = %d, Retry-After %q, deleted %v; want 503, 30, none", rec.Code, rec.Header().Get("Retry-After"), ax.accounts.deleted)
	}
	ax.accounts.deleteErr = nil
	if code, body := ax.doJSON("1", http.MethodDelete, "/api/users/2", ""); code != http.StatusOK || body["success"] != true || !slices.Equal(ax.accounts.deleted, []string{"2"}) {
		t.Errorf("delete = %d %v, deleted %v", code, body, ax.accounts.deleted)
	}
}
