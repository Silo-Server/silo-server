package abs

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/Silo-Server/silo-server/internal/catalog"
)

// memAdminStore is an in-memory AdminStore. Library 1 is the audiobook
// library; library 7 is a movie library this listener does not show.
type memAdminStore struct {
	mu        sync.Mutex
	accounts  []AdminAccount
	sessions  []AdminSession
	keys      []AdminAPIKey
	query     AdminSessionQuery
	deleted   []string
	keyDenied bool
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

func (m *memAdminStore) DeleteSessions(_ context.Context, ids []string) ([]ABSPlaybackSession, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.deleted = append(m.deleted, ids...)
	return nil, nil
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

func (m *memAdminStore) GetAPIKey(_ context.Context, id string) (AdminAPIKey, error) {
	for _, k := range m.keys {
		if k.ID == id {
			return k, nil
		}
	}
	return AdminAPIKey{}, ErrNotFound
}

func (m *memAdminStore) CreateAPIKey(_ context.Context, _, userID, name string) (AdminAPIKey, string, error) {
	if m.keyDenied {
		return AdminAPIKey{}, "", ErrAdminForbidden
	}
	key := AdminAPIKey{ID: "41", Name: name, UserID: userID, Username: "member", Usable: true, CreatedAt: time.UnixMilli(1_700_000_000_000)}
	m.keys = append(m.keys, key)
	return key, "sa_secret", nil
}

func (m *memAdminStore) DeleteAPIKey(_ context.Context, _, id string) error {
	if m.keyDenied {
		return ErrAdminForbidden
	}
	for i, k := range m.keys {
		if k.ID == id {
			m.keys = slices.Delete(m.keys, i, i+1)
			return nil
		}
	}
	return ErrNotFound
}

// recordingAccounts is an AccountManager that records what it was asked.
type recordingAccounts struct {
	store     *memAdminStore
	created   []NewAccount
	updated   []AccountChanges
	deleted   []string
	createErr error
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

func (r *recordingAccounts) ChangePassword(context.Context, string, string, string) error { return nil }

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

// POST /api/users creates a Silo account with ABS's options mapped onto it:
// type, isActive, download, and audiobook library access that keeps the
// account's other libraries. Item tag restrictions and guest are refused.
func TestABSCreateUserMapsOntoAnAccount(t *testing.T) {
	ax := acctNewAdminHarness(t)
	code, body := ax.doJSON("1", http.MethodPost, "/api/users",
		`{"username":"new","password":"pw","type":"admin","permissions":{"download":false,"accessAllLibraries":false},"librariesAccessible":[]}`)
	if code != http.StatusOK {
		t.Fatalf("create = %d %v", code, body)
	}
	if user, _ := body["user"].(map[string]any); user["id"] != "50" || user["mediaProgress"] == nil {
		t.Fatalf("created user = %v, want the full user object of account 50", body)
	}
	got := ax.accounts.created[0]
	if !got.Admin || !got.Disabled || got.DownloadAllowed == nil || *got.DownloadAllowed || got.LibraryIDs == nil || len(got.LibraryIDs) != 0 {
		t.Fatalf("new account = %+v; want an admin, disabled (no isActive), no downloads, empty restricted library list (no non-audiobook libraries leaked)", got)
	}
	for _, tc := range []struct{ body, text string }{
		{`{"username":"g","password":"pw","type":"guest"}`, "Invalid account type"},
		{`{"username":"g","password":"pw","itemTagsSelected":["kids"]}`, textTagsUnsupported},
		{`{"username":"g"}`, "Username and password are required"},
	} {
		if code, text := ax.do("1", http.MethodPost, "/api/users", tc.body); code != http.StatusBadRequest || text != tc.text {
			t.Errorf("create %s = %d %q, want 400 %q", tc.body, code, text, tc.text)
		}
	}
	ax.accounts.createErr = ErrUsernameTaken
	if code, text := ax.do("1", http.MethodPost, "/api/users", `{"username":"admin","password":"pw"}`); code != http.StatusBadRequest || text != "Username already taken" {
		t.Errorf("taken username = %d %q", code, text)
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

// The API key routes mint, list and delete Silo keys, and refuse with 400
// what a Silo key cannot be: expiring, inactive, or moved to another user.
func TestABSAPIKeyRoutes(t *testing.T) {
	ax := acctNewAdminHarness(t)
	for _, body := range []string{
		`{"name":"k","userId":"2","isActive":true,"expiresIn":3600}`,
		`{"name":"k","userId":"2"}`,
		`{"name":"k","userId":"404","isActive":true}`,
		`{"userId":"2","isActive":true}`,
	} {
		if code, _ := ax.do("1", http.MethodPost, "/api/api-keys", body); code != http.StatusBadRequest {
			t.Errorf("create %s = %d, want 400", body, code)
		}
	}
	if code, _ := ax.do("1", http.MethodPost, "/api/api-keys", `{"name":"k","userId":"9","isActive":true}`); code != http.StatusForbidden {
		t.Errorf("admin minting root's key = %d, want 403", code)
	}
	code, body := ax.doJSON("1", http.MethodPost, "/api/api-keys", `{"name":"k","userId":"2","isActive":true}`)
	key, _ := body["apiKey"].(map[string]any)
	if code != http.StatusOK || key["apiKey"] != "sa_secret" || key["userId"] != "2" || key["createdByUserId"] != "1" {
		t.Fatalf("create = %d %v", code, body)
	}
	code, body = ax.doJSON("1", http.MethodGet, "/api/api-keys", "")
	keys, _ := body["apiKeys"].([]any)
	if code != http.StatusOK || len(keys) != 1 || strings.Contains(mustMarshal(t, body), "sa_secret") {
		t.Fatalf("list = %d %v; want the key without its secret", code, body)
	}
	if code, _ := ax.do("1", http.MethodPatch, "/api/api-keys/41", `{"isActive":false}`); code != http.StatusBadRequest {
		t.Errorf("deactivate = %d, want 400", code)
	}
	if code, _ := ax.do("1", http.MethodPatch, "/api/api-keys/41", `{"isActive":true,"userId":"2"}`); code != http.StatusOK {
		t.Errorf("no-op update = %d, want 200", code)
	}
	ax.store.keyDenied = true
	if code, _ := ax.do("1", http.MethodDelete, "/api/api-keys/41", ""); code != http.StatusForbidden {
		t.Errorf("delete refused by the Owner rules = %d, want 403", code)
	}
	ax.store.keyDenied = false
	if code, _ := ax.do("1", http.MethodDelete, "/api/api-keys/41", ""); code != http.StatusOK {
		t.Errorf("delete = %d, want 200", code)
	}
	if code, _ := ax.do("1", http.MethodDelete, "/api/api-keys/41", ""); code != http.StatusNotFound {
		t.Errorf("delete again = %d, want 404", code)
	}
}

// The session admin routes list every account's sessions with their user,
// and delete session records: one with the delete permission (an admin),
// many with a valid id list.
func TestABSAdminSessionRoutes(t *testing.T) {
	ax := acctNewAdminHarness(t)
	ax.store.sessions = []AdminSession{{ABSPlaybackSession: ABSPlaybackSession{ID: "s1", UserID: "2", ContentID: "b1", TimeListeningSeconds: 30, StartedAt: time.Now()}, Username: "member"}}
	code, body := ax.doJSON("1", http.MethodGet, "/api/sessions?user=2&sort=timeListening&desc=1&itemsPerPage=0&page=-3", "")
	if code != http.StatusOK || body["userId"] != "2" || body["itemsPerPage"] != float64(10) || body["page"] != float64(0) {
		t.Fatalf("list = %d %v", code, body)
	}
	if q := ax.store.query; q.UserID != "2" || q.Sort != "timeListening" || !q.Desc || q.Limit != 10 || q.Offset != 0 {
		t.Fatalf("query = %+v", q)
	}
	sessions, _ := body["sessions"].([]any)
	first, _ := sessions[0].(map[string]any)
	if user, _ := first["user"].(map[string]any); user["username"] != "member" || first["audioTracks"] == nil {
		t.Fatalf("session = %v; want its user and Audiobookshelf's spread keys", first)
	}

	sid := "7f0c2a3e-0000-4000-8000-000000000001"
	ax.sessions.sessions = map[string]ABSPlaybackSession{sid: {ID: sid, UserID: "2", ContentID: "b1"}}
	// An admin reads any account's open session; another user still finds
	// none.
	if code, _ := ax.do("3", http.MethodGet, "/api/session/"+sid, ""); code != http.StatusNotFound {
		t.Errorf("another user's open session = %d, want 404", code)
	}
	if code, body := ax.do("1", http.MethodGet, "/api/session/"+sid, ""); code != http.StatusOK {
		t.Errorf("admin reading an open session = %d %s, want 200", code, body)
	}
	if code, _ := ax.do("2", http.MethodDelete, "/api/sessions/"+sid, ""); code != http.StatusForbidden {
		t.Errorf("owner without the delete permission = %d, want 403", code)
	}
	if code, _ := ax.do("1", http.MethodDelete, "/api/sessions/unknown", ""); code != http.StatusNotFound {
		t.Errorf("unknown session = %d, want 404", code)
	}
	if code, _ := ax.do("1", http.MethodDelete, "/api/sessions/"+sid, ""); code != http.StatusOK {
		t.Errorf("admin delete = %d, want 200", code)
	}
	if code, text := ax.do("1", http.MethodPost, "/api/sessions/batch/delete", `{"sessions":["not-a-uuid"]}`); code != http.StatusBadRequest ||
		text != `Invalid request body. "sessions" array of session id strings is required.` {
		t.Errorf("batch with a bad id = %d %q", code, text)
	}
	if code, _ := ax.do("1", http.MethodPost, "/api/sessions/batch/delete", `{"sessions":["`+sid+`"]}`); code != http.StatusOK {
		t.Errorf("batch delete = %d, want 200", code)
	}
	if !slices.Equal(ax.store.deleted, []string{sid, sid}) {
		t.Errorf("deleted %v", ax.store.deleted)
	}
}

func mustMarshal(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
