package abs

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/Silo-Server/silo-server/internal/catalog"
)

// adminWorld stands for every Silo service behind the admin routes. Only the
// backup list answers; a request that reaches another service panics on its nil
// interface.
type adminWorld struct {
	noopMediaStore
	AdminCatalog
	LibraryAdmin
	SettingsAdmin
	MetadataEditor
	EmailSender
	BackupAdmin
}

func (*adminWorld) ListAudiobookLibraries(context.Context, catalog.AccessFilter) ([]AudiobookLibrary, error) {
	return []AudiobookLibrary{{ID: 1, Name: "Audiobooks", Type: "audiobooks"}}, nil
}

func (*adminWorld) ListBackups(context.Context) (BackupListing, error) { return BackupListing{}, nil }

// adminHarness serves the ABS router over an adminWorld. User "1" is the
// acting administrator; user "2" is an ordinary account.
type adminHarness struct {
	t      *testing.T
	router http.Handler
	cfg    *staticConfig
	tokens *memTokenStore
	minted map[string]string
	h      *Handler
}

func newAdminHarness(t *testing.T) *adminHarness {
	t.Helper()
	world := &adminWorld{}
	owners := newFakeOwnerResolver()
	owners.set("1", "", catalog.AccessFilter{})
	owners.set("2", "", catalog.AccessFilter{})
	owners.demote("2")
	hb := &adminHarness{
		t:      t,
		cfg:    &staticConfig{secret: []byte("test-secret-32-bytes-aaaaaaaaaaaaa")},
		tokens: newMemTokenStore(), minted: map[string]string{},
	}
	h := New(Dependencies{
		Config: hb.cfg, TokenStore: hb.tokens, MediaStore: world, AccessResolver: owners,
		LibraryWatcher: func(context.Context) bool { return true },
	})
	h.SetAdmin(AdminServices{
		Catalog: world, Libraries: world, Settings: world, Metadata: world, Email: world, Backups: world,
	})
	hb.h = h
	r := chi.NewRouter()
	h.Mount(r)
	hb.router = r
	return hb
}

func (hb *adminHarness) do(userID, method, path, body string) (int, string) {
	hb.t.Helper()
	tok, ok := hb.minted[userID]
	if !ok {
		tok = mintAndPersistAccess(hb.t, hb.tokens, hb.cfg, userID, "jti-"+userID)
		hb.minted[userID] = tok
	}
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+tok)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	hb.router.ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

// Audiobookshelf's admin routes answer only its admin and root users, Silo's
// acting administrator: anyone else gets ABS's refusal (404 on the email
// routes) and no Silo service is called.
func TestABSAdminRoutesRefuseOtherUsers(t *testing.T) {
	hb := newAdminHarness(t)
	for _, tc := range []struct{ method, path, body string }{
		{http.MethodPost, "/api/libraries", `{"name":"x","folders":[{"fullPath":"/x"}]}`},
		{http.MethodPatch, "/api/libraries/1", `{"name":"x"}`},
		{http.MethodDelete, "/api/libraries/1", ""},
		{http.MethodPost, "/api/libraries/order", `[]`},
		{http.MethodPost, "/api/libraries/1/scan", ""},
		{http.MethodGet, "/api/libraries/1/matchall", ""},
		{http.MethodDelete, "/api/libraries/1/issues", ""},
		{http.MethodDelete, "/api/libraries/1/narrators/eA%3D%3D", ""},
		{http.MethodGet, "/api/libraries/1/podcast-titles", ""},
		{http.MethodPost, "/api/libraries/1/remove-metadata", ""},
		{http.MethodGet, "/api/genres", ""},
		{http.MethodPost, "/api/genres/rename", `{"genre":"a","newGenre":"b"}`},
		{http.MethodDelete, "/api/tags/eA%3D%3D", ""},
		{http.MethodPatch, "/api/settings", `{"scannerDisableWatcher":true}`},
		{http.MethodPatch, "/api/sorting-prefixes", `{"sortingPrefixes":["the"]}`},
		{http.MethodGet, "/api/filesystem", ""},
		{http.MethodGet, "/api/logger-data", ""},
		{http.MethodPost, "/api/cache/purge", ""},
		{http.MethodPost, "/api/watcher/update", `{"libraryId":"1","path":"/x","type":"add"}`},
		{http.MethodPost, "/api/tools/item/b1/encode-m4b", ""},
		{http.MethodGet, "/api/backups", ""},
		{http.MethodPost, "/api/backups", ""},
		{http.MethodGet, "/api/notifications", ""},
		{http.MethodPatch, "/api/notifications", `{}`},
	} {
		if code, body := hb.do("2", tc.method, tc.path, tc.body); code != http.StatusForbidden || body != "Forbidden" {
			t.Errorf("%s %s by a user = %d %q, want 403 Forbidden", tc.method, tc.path, code, body)
		}
	}
	for _, path := range []string{"/api/emails/settings", "/abs/api/emails/settings"} {
		if code, _ := hb.do("2", http.MethodGet, path, ""); code != http.StatusNotFound {
			t.Errorf("GET %s by a user = %d, want 404 as ABS hides the email routes", path, code)
		}
	}
}

// The operator's acting-admin policy, which the native admin routes enforce,
// holds on the ABS admin routes too: it takes admin powers away, never adds
// them, and a decision that cannot be made fails closed.
func TestActingAdminPolicyLimitsAdminRoutes(t *testing.T) {
	hb := newAdminHarness(t)
	const path = "/api/backups"
	if code, body := hb.do("1", http.MethodGet, path, ""); code != http.StatusOK {
		t.Fatalf("admin without a policy = %d %s", code, body)
	}
	var asked []string
	hb.h.SetActingAdminPolicy(func(_ context.Context, userID, profileID string) (bool, error) {
		asked = append(asked, userID+"/"+profileID)
		return false, nil
	})
	if code, _ := hb.do("1", http.MethodGet, path, ""); code != http.StatusForbidden {
		t.Errorf("admin the policy refuses = %d, want 403", code)
	}
	hb.h.SetActingAdminPolicy(func(context.Context, string, string) (bool, error) { return true, nil })
	if code, _ := hb.do("2", http.MethodGet, path, ""); code != http.StatusForbidden {
		t.Errorf("non-admin the policy would allow = %d, want 403", code)
	}
	hb.h.SetActingAdminPolicy(func(context.Context, string, string) (bool, error) { return false, errors.New("policy down") })
	if code, _ := hb.do("1", http.MethodGet, path, ""); code != http.StatusInternalServerError {
		t.Errorf("admin while the policy cannot decide = %d, want 500", code)
	}
	if !slices.Equal(asked, []string{"1/"}) {
		t.Errorf("policy asked about %v; want account 1 once", asked)
	}
}
