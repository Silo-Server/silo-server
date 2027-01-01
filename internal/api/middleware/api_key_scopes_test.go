package middleware

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/models"
)

func TestAPIKeyScopesAllow(t *testing.T) {
	users := []string{auth.ScopeAdminUsers}
	groups := []string{auth.ScopeAdminAccessGroupsRead}
	both := []string{auth.ScopeAdminUsers, auth.ScopeAdminAccessGroupsRead}
	monitor := []string{auth.ScopeAdminMonitorRead}
	control := []string{auth.ScopeAdminSessionsControl}
	tvRefresh := []string{auth.ScopeAdminTVRefresh}

	tests := []struct {
		name   string
		scopes []string
		method string
		path   string
		want   bool
	}{
		{"unscoped allows anything", nil, http.MethodPost, "/api/v2/admin/settings", true},
		{"empty scopes allow anything", []string{}, http.MethodGet, "/api/v2/watch/home", true},

		{"users list", users, http.MethodGet, "/api/v2/admin/users", true},
		{"users update", users, http.MethodPut, "/api/v2/admin/users/42", true},
		{"summary read", []string{auth.ScopeAdminSessionsSummaryRead}, http.MethodGet, "/api/v2/admin/sessions/summary?user_id=42&limit=5", true},
		{"summary denies control", []string{auth.ScopeAdminSessionsSummaryRead}, http.MethodDelete, "/api/v2/admin/sessions/session-a", false},
		{"monitor sessions", monitor, http.MethodGet, "/api/v2/admin/sessions?limit=50", true},
		{"monitor history denies nested path", monitor, http.MethodGet, "/api/v2/admin/playback-history/sess-123/extra", false},
		{"monitor insights title detail", monitor, http.MethodGet, "/api/v2/admin/insights/titles/series-1?range=30d", true},
		{"monitor insights denies write", monitor, http.MethodPost, "/api/v2/admin/insights/activity", false},
		{"monitor denies request actions", monitor, http.MethodPost, "/api/v2/admin/requests/1834729/approve", false},
		{"monitor denies item files", monitor, http.MethodGet, "/api/v2/admin/items/movie-1/files", false},
		{"monitor events ticket", monitor, http.MethodPost, "/api/v2/events/ws-ticket", true},
		{"monitor denies log stream ticket", monitor, http.MethodPost, "/api/v2/admin/logs/ws-ticket", false},
		{"monitor denies node rows", monitor, http.MethodGet, "/api/v2/admin/nodes", false},
		{"monitor denies user settings", monitor, http.MethodGet, "/api/v2/admin/users/42/settings/values", false},
		{"monitor denies user keys", monitor, http.MethodGet, "/api/v2/admin/users/42/api-keys", false},
		{"monitor denies login sessions", monitor, http.MethodGet, "/api/v2/admin/users/42/login-sessions", false},
		{"monitor denies account editing", monitor, http.MethodPut, "/api/v2/admin/users/42", false},
		{"monitor denies session control", monitor, http.MethodPost, "/api/v2/admin/sessions/session-a/stop", false},
		{"monitor live TV viewers", monitor, http.MethodGet, "/api/v2/admin/tv/streams", true},
		{"monitor live TV history", monitor, http.MethodGet, "/api/v2/admin/tv/live/history?user_id=42", true},
		{"monitor denies stopping a live TV stream", monitor, http.MethodPost, "/api/v2/admin/tv/streams/in-1/stop", false},
		{"monitor denies live TV sources", monitor, http.MethodGet, "/api/v2/admin/tv/sources", false},
		{"monitor denies TV settings", monitor, http.MethodGet, "/api/v2/admin/tv/settings", false},
		{"control stops a live TV stream", control, http.MethodPost, "/api/v2/admin/tv/streams/in-1/stop", true},
		{"control denies the live TV stream list", control, http.MethodGet, "/api/v2/admin/tv/streams", false},
		{"control terminates", control, http.MethodPost, "/api/v2/admin/sessions/session-a/terminate", true},
		{"control denies session reads", control, http.MethodGet, "/api/v2/admin/sessions", false},
		{"control denies nested session paths", control, http.MethodPost, "/api/v2/admin/sessions/a/b/stop", false},
		{"tv refresh starts a source refresh", tvRefresh, http.MethodPost, "/api/v2/admin/tv/sources/s1/refresh", true},
		{"tv refresh starts a guide refresh", tvRefresh, http.MethodPost, "/api/v2/admin/tv/guide-sources/g1/refresh", true},
		{"tv refresh reads its job", tvRefresh, http.MethodGet, "/api/v2/admin/tv/jobs/j1", true},
		{"tv refresh denies the source list", tvRefresh, http.MethodGet, "/api/v2/admin/tv/sources", false},
		{"tv refresh denies a source", tvRefresh, http.MethodGet, "/api/v2/admin/tv/sources/s1", false},
		{"tv refresh denies a source edit", tvRefresh, http.MethodPatch, "/api/v2/admin/tv/sources/s1", false},
		{"tv refresh denies a source test", tvRefresh, http.MethodPost, "/api/v2/admin/tv/sources/s1/test", false},
		{"tv refresh denies guide channels", tvRefresh, http.MethodGet, "/api/v2/admin/tv/guide-sources/g1/channels", false},
		{"tv refresh denies the stream list", tvRefresh, http.MethodGet, "/api/v2/admin/tv/streams", false},
		{"tv refresh denies nested paths", tvRefresh, http.MethodPost, "/api/v2/admin/tv/sources/a/b/refresh", false},
		{"tv refresh denies the events ticket", tvRefresh, http.MethodPost, "/api/v2/events/ws-ticket", false},
		{"control denies login session revocation", control, http.MethodDelete, "/api/v2/admin/users/42/login-sessions/7", false},
		{"library discovery", []string{auth.ScopeLibrariesRead}, http.MethodGet, "/api/v2/user/libraries", true},
		{"library denies storage metadata", []string{auth.ScopeLibrariesRead}, http.MethodGet, "/api/v2/libraries", false},
		{"library denies playback", []string{auth.ScopeLibrariesRead}, http.MethodPost, "/api/v2/playback/start", false},
		{"users v2 denies impersonation", users, http.MethodPost, "/api/v2/admin/users/42/impersonate", false},
		{"users v2 denies keys", users, http.MethodGet, "/api/v2/admin/users/42/api-keys", false},
		{"groups v2 denies write", groups, http.MethodPut, "/api/v2/admin/access-groups/3", false},
		{"users scope denies v2 profile update", users, http.MethodPatch, "/api/v2/profiles/1", false},

		{"users scope denies admin settings", users, http.MethodGet, "/api/v2/admin/settings", false},

		// The router reads these spellings as other routes than their cleaned
		// or decoded forms, so a scoped key is refused them outright.
		{"dot segments are refused", users, http.MethodGet, "/api/v2/admin/settings/../users", false},
		{"traversal cannot reach unlisted route", users, http.MethodGet, "/api/v2/admin/users/42/../../settings", false},
		{"double slash is refused", users, http.MethodGet, "/api/v2//admin//users", false},
		{"trailing slash is refused", users, http.MethodGet, "/api/v2/admin/users/", false},
		{"encoded slash traversal is refused", users, http.MethodPut, "/api/v2/admin/settings/..%2Fusers%2F1", false},
		{"needless escape is refused", users, http.MethodGet, "/api/v2/admin/users/%34%32", false},
		{"unscoped keys keep encoded paths", nil, http.MethodPut, "/api/v2/admin/settings/a%2Fb", true},

		{"watch write marks watched", []string{auth.ScopeWatchWrite}, http.MethodPatch, "/api/v2/watched", true},
		{"watch read cannot mark watched", []string{auth.ScopeWatchRead}, http.MethodPatch, "/api/v2/watched", false},
		{"user scopes deny settings", []string{auth.ScopeCatalogRead, auth.ScopeWatchWrite, auth.ScopeNotifications, auth.ScopeRequests}, http.MethodPut, "/api/v2/settings/values/batch", false},

		{"groups read list", groups, http.MethodGet, "/api/v2/admin/access-groups", true},
		{"groups scope denies users", groups, http.MethodGet, "/api/v2/admin/users", false},

		{"combined scopes union", both, http.MethodGet, "/api/v2/admin/access-groups", true},

		{"overlays scope upsert", []string{auth.ScopeAdminOverlays}, http.MethodPut, "/api/v2/admin/overlays/imdb-top-250", true},
		{"overlays scope image delete", []string{auth.ScopeAdminOverlays}, http.MethodDelete, "/api/v2/admin/overlay-images/" + strings.Repeat("a", 64) + ".webp", true},
		{"overlays scope denies admin settings", []string{auth.ScopeAdminOverlays}, http.MethodGet, "/api/v2/admin/settings", false},
		{"overlays scope denies bad image ref", []string{auth.ScopeAdminOverlays}, http.MethodDelete, "/api/v2/admin/overlay-images/not-a-ref", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := httptest.NewRequest(tt.method, tt.path, nil)
			if got := apiKeyScopesAllow(tt.scopes, "", r); got != tt.want {
				t.Fatalf("apiKeyScopesAllow(%v, %s %s) = %v, want %v", tt.scopes, tt.method, tt.path, got, tt.want)
			}
		})
	}
}

// A monitoring key is read-only. The only POST routes this test admits are
// minting an events socket ticket (POST /api/v2/events/ws-ticket), which only
// opens a read-only stream, and the read-only batch catalog lookup
// (POST /api/v2/admin/catalog/items/lookup), which uses POST only to send up
// to 200 lookup references in the request body.
func TestAPIKeyMonitorScopeOnlyReads(t *testing.T) {
	allowedReadOnlyPOST := map[string]bool{
		`^/api/v2/events/ws-ticket$`:           true,
		`^/api/v2/admin/catalog/items/lookup$`: true,
	}
	for _, route := range apiKeyScopeRoutes[auth.ScopeAdminMonitorRead] {
		if route.method != http.MethodGet && (route.method != http.MethodPost || !allowedReadOnlyPOST[route.pattern.String()]) {
			t.Errorf("%s %s admits a write", route.method, route.pattern)
		}
	}
}

type fakeAPIKeyValidator struct {
	key *models.APIKey
}

func (f *fakeAPIKeyValidator) GetByKey(_ context.Context, key string) (*models.APIKey, error) {
	if f.key != nil && f.key.Key == key {
		return f.key, nil
	}
	return nil, auth.ErrAPIKeyNotFound
}

func (f *fakeAPIKeyValidator) UpdateLastUsed(context.Context, int64) error { return nil }

type fakeAPIKeyUserLoader struct {
	user *models.User
}

func (f *fakeAPIKeyUserLoader) GetByID(context.Context, int) (*models.User, error) {
	return f.user, nil
}

func TestAPIKeyScopesCannotManageV2Credentials(t *testing.T) {
	for _, route := range []struct{ method, path string }{
		{http.MethodGet, "/api/v2/admin/api-keys/capabilities"},
		{http.MethodGet, "/api/v2/admin/api-keys"},
		{http.MethodGet, "/api/v2/admin/api-keys/1"},
		{http.MethodPost, "/api/v2/admin/api-keys"},
		{http.MethodPut, "/api/v2/admin/api-keys/1/tier"},
		{http.MethodDelete, "/api/v2/admin/api-keys/1"},
	} {
		t.Run(route.method+route.path, func(t *testing.T) {
			request := httptest.NewRequest(route.method, route.path, nil)
			if apiKeyScopesAllow(auth.ValidAPIKeyScopes(), "viewer", request) {
				t.Fatal("scoped key can escape its allowlist through key management")
			}
			if !apiKeyScopesAllow(nil, "", request) {
				t.Fatal("unscoped key lost its existing account-level access")
			}
		})
	}
}

// The monitor scope promises never to return filesystem paths, node
// addresses or raw failure text. This walks every response schema the scope
// can reach in the committed OpenAPI document, so a field added to one of
// those operations has to be withheld from scoped keys and listed here, or
// kept out of the scope. It also catches allowlist rows that match no
// operation.
func TestAPIKeyMonitorScopeResponsesCarryNoDeploymentDetails(t *testing.T) {
	raw, err := os.ReadFile("../../../contracts/api/v2/openapi.json")
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Paths      map[string]map[string]json.RawMessage `json:"paths"`
		Components struct {
			Schemas map[string]json.RawMessage `json:"schemas"`
		} `json:"components"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	denied := map[string]bool{"path": true, "file_path": true, "dir": true, "url": true, "public_url": true, "origin": true, "hostname": true, "storage_key": true, "error": true, "last_stats": true, "download_artifact_dir_override": true}
	// Fields a handler withholds from scoped keys. The catalog listing refuses
	// file paths to a key without admin:catalog:paths.
	withheld := map[string]bool{"AdminDiskStats.path": true, "AdminDownloadPreparation.error": true, "AdminCatalogItemVersion.file_path": true}
	// Fields with a denied name that cannot carry a deployment detail: each
	// is a closed set of words, and is excused only while its schema lists
	// exactly these. origin here is what a play came from, not an address.
	labels := map[string][]string{
		"AdminPlaybackSession.origin":      {"library", "tv"},
		"AdminPlaybackHistoryEntry.origin": {"library", "tv"},
	}
	isLabel := func(name string, schema json.RawMessage) bool {
		var s struct {
			Enum []string `json:"enum"`
		}
		want, ok := labels[name]
		return ok && json.Unmarshal(schema, &s) == nil && slices.Equal(s.Enum, want)
	}

	var walk func(owner string, schema json.RawMessage, seen map[string]bool, report func(string))
	walk = func(owner string, schema json.RawMessage, seen map[string]bool, report func(string)) {
		var s struct {
			Ref                  string                     `json:"$ref"`
			Properties           map[string]json.RawMessage `json:"properties"`
			Items                json.RawMessage            `json:"items"`
			AdditionalProperties json.RawMessage            `json:"additionalProperties"`
			AllOf, AnyOf, OneOf  []json.RawMessage
		}
		if json.Unmarshal(schema, &s) != nil {
			return
		}
		if s.Ref != "" {
			name := strings.TrimPrefix(s.Ref, "#/components/schemas/")
			if !seen[name] {
				seen[name] = true
				walk(name, doc.Components.Schemas[name], seen, report)
			}
			return
		}
		for field, sub := range s.Properties {
			if denied[field] && !withheld[owner+"."+field] && !isLabel(owner+"."+field, sub) {
				report(owner + "." + field)
			}
			walk(owner, sub, seen, report)
		}
		for _, sub := range append(append(append([]json.RawMessage{s.Items, s.AdditionalProperties}, s.AllOf...), s.AnyOf...), s.OneOf...) {
			if len(sub) > 0 && sub[0] == '{' {
				walk(owner, sub, seen, report)
			}
		}
	}

	scopes := []string{auth.ScopeAdminMonitorRead}
	matched := map[string]bool{}
	for path, operations := range doc.Paths {
		concrete := regexp.MustCompile(`\{[^}]+\}`).ReplaceAllString(path, "42")
		for method, operation := range operations {
			request := httptest.NewRequest(strings.ToUpper(method), concrete, nil)
			if !apiKeyScopesAllow(scopes, "", request) {
				continue
			}
			for _, route := range apiKeyScopeRoutes[auth.ScopeAdminMonitorRead] {
				if route.method == request.Method && route.pattern.MatchString(concrete) {
					matched[route.method+" "+route.pattern.String()] = true
				}
			}
			var op struct {
				Responses map[string]struct {
					Content map[string]struct {
						Schema json.RawMessage `json:"schema"`
					} `json:"content"`
				} `json:"responses"`
			}
			if err := json.Unmarshal(operation, &op); err != nil {
				t.Fatal(err)
			}
			for status, response := range op.Responses {
				if !strings.HasPrefix(status, "2") {
					continue
				}
				for _, content := range response.Content {
					walk("", content.Schema, map[string]bool{}, func(field string) {
						t.Errorf("%s %s returns %s to a monitor key", strings.ToUpper(method), path, field)
					})
				}
			}
		}
	}
	for _, route := range apiKeyScopeRoutes[auth.ScopeAdminMonitorRead] {
		if !matched[route.method+" "+route.pattern.String()] {
			t.Errorf("%s %s matches no operation", route.method, route.pattern)
		}
	}
}

// A profile-bound key always acts as its profile: it is declared for a request
// that names none, another profile is refused, and the key holds no admin
// role even on an admin account. A bound key the store should never hold (one
// without user scopes) is refused rather than treated as an account key.
func TestRequireAuthBindsAPIKeyToItsProfile(t *testing.T) {
	owner := &models.User{ID: 7, Role: "admin", Enabled: true}
	serve := func(key *models.APIKey, path, profile string) (int, string, string) {
		am := NewAuthMiddleware(nil, nil, &fakeAPIKeyValidator{key: key}, &fakeAPIKeyUserLoader{user: owner})
		var acted, role string
		handler := am.RequireAuth(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			acted, role = r.Header.Get("X-Profile-Id"), GetClaims(r.Context()).Role
		}))
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Authorization", "Bearer sa_test")
		if profile != "" {
			req.Header.Set("X-Profile-Id", profile)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec.Code, acted, role
	}
	bound := &models.APIKey{ID: 1, UserID: 7, Key: "sa_test", ProfileID: "kid", Scopes: []string{auth.ScopeWatchRead}}
	for _, named := range []string{"", "kid"} {
		if code, acted, role := serve(bound, "/api/v2/history", named); code != http.StatusOK || acted != "kid" || role != models.RoleUser {
			t.Fatalf("naming %q: status %d, acted as %q with role %q", named, code, acted, role)
		}
	}
	if code, _, _ := serve(bound, "/api/v2/history", "parent"); code != http.StatusForbidden {
		t.Fatalf("another profile: status %d, want 403", code)
	}
	if code, _, _ := serve(bound, "/api/v2/playback/start", ""); code != http.StatusForbidden {
		t.Fatalf("playback: status %d, want 403", code)
	}
	for _, scopes := range [][]string{nil, {auth.ScopeAdminUsers}} {
		broken := &models.APIKey{ID: 1, UserID: 7, Key: "sa_test", ProfileID: "kid", Scopes: scopes}
		if code, _, _ := serve(broken, "/api/v2/admin/users", ""); code != http.StatusForbidden {
			t.Fatalf("bound key with scopes %v: status %d, want 403", scopes, code)
		}
	}
}

// Only a stored profile binding authorizes personal channels. Naming a
// profile on the request cannot turn a whole-account key into a profile key.
func TestRequireAuthPersonalChannelScopes(t *testing.T) {
	const base = "/api/v2/tv/personal-channels"
	read := []string{auth.ScopeTVChannelsRead}
	write := []string{auth.ScopeTVChannelsWrite}
	both := []string{auth.ScopeTVChannelsRead, auth.ScopeTVChannelsWrite}
	owner := &models.User{ID: 7, Role: models.RoleAdmin, Enabled: true}
	check := func(profile string, scopes []string, method, path string, want int) {
		t.Helper()
		key := &models.APIKey{ID: 1, UserID: owner.ID, Key: "sa_test", ProfileID: profile, Scopes: scopes}
		am := NewAuthMiddleware(nil, nil, &fakeAPIKeyValidator{key: key}, &fakeAPIKeyUserLoader{user: owner})
		req := httptest.NewRequest(method, path, nil)
		req.Header.Set("Authorization", "Bearer sa_test")
		req.Header.Set("X-Profile-Id", "viewer")
		rec := httptest.NewRecorder()
		am.RequireAuth(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNoContent)
		})).ServeHTTP(rec, req)
		if rec.Code != want {
			t.Errorf("profile %q scopes %v %s %s: got %d, want %d", profile, scopes, method, path, rec.Code, want)
		}
	}
	for _, path := range []string{"/api/v2/tv/capabilities", base, base + "/options?kind=genre", base + "/pc_1"} {
		check("viewer", read, http.MethodGet, path, http.StatusNoContent)
	}
	for _, route := range []struct{ method, path string }{
		{http.MethodPost, base}, {http.MethodPost, base + "/preview"}, {http.MethodPost, base + "/bulk-create"},
		{http.MethodPut, base + "/pc_1"}, {http.MethodDelete, base + "/pc_1"},
	} {
		check("viewer", both, route.method, route.path, http.StatusNoContent)
		check("viewer", read, route.method, route.path, http.StatusForbidden)
		check("viewer", write, route.method, route.path, http.StatusForbidden)
	}
	check("", nil, http.MethodPost, base, http.StatusNoContent)
	check("", both, http.MethodPost, base, http.StatusForbidden)
	check("other", read, http.MethodGet, base, http.StatusForbidden)
	check("viewer", []string{auth.ScopeCatalogRead, auth.ScopeWatchWrite}, http.MethodGet, base, http.StatusForbidden)
	check("", []string{auth.ScopeAdminTVRefresh}, http.MethodPost, base, http.StatusForbidden)
	check("viewer", both, http.MethodPost, "/api/v2/tv/channels/pc_1/tune", http.StatusForbidden)
	check("viewer", both, http.MethodPost, "/api/v2/playback/start", http.StatusForbidden)
	check("viewer", both, http.MethodPost, "/api/v2/admin/tv/channels", http.StatusForbidden)
	check("viewer", both, http.MethodPut, "/api/v2/tv/server-channels", http.StatusForbidden)
	check("viewer", both, http.MethodGet, base+"/pc_1/extra", http.StatusForbidden)
}
