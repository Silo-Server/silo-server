package apiv2

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/historyimport"
	"github.com/Silo-Server/silo-server/internal/watchsync"
)

type policySettingReader map[string]string

func (s policySettingReader) Get(_ context.Context, key string) (string, error) { return s[key], nil }

type policyWatchProviders struct{ WatchProviderService }

func (policyWatchProviders) ListProviders() []watchsync.ProviderSummary {
	return []watchsync.ProviderSummary{
		{Key: "simkl", DisplayName: "Simkl", Capabilities: watchsync.Capabilities{ImportWatched: true}},
		{Key: "mdblist", DisplayName: "MDBList", Capabilities: watchsync.Capabilities{ImportWatchlist: true}},
		// Export only: nothing to import, so the policy does not list it.
		{Key: "scrobbler", DisplayName: "Scrobbler", Capabilities: watchsync.Capabilities{ExportWatched: true}},
	}
}

// policyHistoryImportDeps serves the personal endpoints through the real
// service and seam, with the policy read from settings. The service has no
// repository: a refused request must be answered before reaching one.
func policyHistoryImportDeps(settings map[string]string) Dependencies {
	svc := historyimport.NewService(context.Background(), nil, nil)
	svc.SetPersonalPolicy(historyimport.NewPersonalPolicyReader(policySettingReader(settings)))
	deps := pilotDeps(nil, nil)
	deps.CursorSecret = []byte("history-import-cursor-key")
	deps.HistoryImports = handlers.NewHistoryImportHandler(svc)
	deps.WatchProviders = policyWatchProviders{}
	return deps
}

func readHistoryImportPolicy(t *testing.T, h http.Handler) HistoryImportPolicy {
	t.Helper()
	rec := do(t, h, http.MethodGet, "/api/v2/history-imports/policy", "", bearer(memberToken))
	if rec.Code != http.StatusOK {
		t.Fatalf("policy read: %d %s", rec.Code, rec.Body.String())
	}
	var body HistoryImportPolicy
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	return body
}

// With only admin sources allowed, every way a person names their own server
// or account is refused with personal_import_not_allowed.
func TestPersonalImportsLimitedToAdminSources(t *testing.T) {
	h := newTestHandler(t, policyHistoryImportDeps(map[string]string{
		historyimport.SettingPersonalImports:       historyimport.PersonalImportsAdminSources,
		historyimport.SettingBlockedWatchProviders: `["simkl"]`,
	}))
	for _, request := range []struct{ path, body string }{
		{"/api/v2/history-imports/runs", `{"profile_id":"p-owner","source":"jellyfin","jellyfin_base_url":"https://jf.example.test","jellyfin_username":"u","jellyfin_password":"p"}`},
		{"/api/v2/history-imports/runs", `{"profile_id":"p-owner","source":"emby","emby_base_url":"https://emby.example.test","username":"u"}`},
		{"/api/v2/history-imports/runs", `{"profile_id":"p-owner","source":"plex","plex_base_url":"https://8.8.8.8","plex_token":"t"}`},
		{"/api/v2/history-imports/plex/auth/pin", ``},
		{"/api/v2/history-imports/plex/auth/check", `{"session_id":"s"}`},
		{"/api/v2/history-imports/emby-connect/login", `{"username":"u","password":"p"}`},
	} {
		requireProblem(t, do(t, h, http.MethodPost, request.path, request.body, mainProfile(memberToken)), TypePersonalImportNotAllowed)
	}
	got := readHistoryImportPolicy(t, h)
	if got.PersonalImports != "admin_sources" || !got.AdminSourcesAllowed || got.OwnServersAllowed {
		t.Fatalf("policy = %+v", got)
	}
	want := []HistoryImportPolicyProvider{{Key: "simkl", DisplayName: "Simkl", Allowed: false}, {Key: "mdblist", DisplayName: "MDBList", Allowed: true}}
	if len(got.WatchProviders) != len(want) || got.WatchProviders[0] != want[0] || got.WatchProviders[1] != want[1] {
		t.Fatalf("watch providers = %+v, want %+v", got.WatchProviders, want)
	}
}

// With personal imports off, even the admin's sources are refused.
func TestPersonalImportsOff(t *testing.T) {
	h := newTestHandler(t, policyHistoryImportDeps(map[string]string{historyimport.SettingPersonalImports: historyimport.PersonalImportsOff}))
	requireProblem(t, do(t, h, http.MethodGet, "/api/v2/history-imports/sources", "", bearer(memberToken)), TypePersonalImportNotAllowed)
	requireProblem(t, do(t, h, http.MethodPost, "/api/v2/history-imports/runs",
		`{"profile_id":"p-owner","source":"emby","source_id":"1","username":"u"}`, mainProfile(memberToken)), TypePersonalImportNotAllowed)
	if got := readHistoryImportPolicy(t, h); got.PersonalImports != "off" || got.AdminSourcesAllowed || got.OwnServersAllowed {
		t.Fatalf("policy = %+v", got)
	}
	rec := do(t, h, http.MethodGet, "/api/v2/history-imports/capability", "", bearer(memberToken))
	var capability HistoryImportCapability
	if err := json.Unmarshal(rec.Body.Bytes(), &capability); err != nil || !capability.PersonalImportPolicy {
		t.Fatalf("capability = %s", rec.Body.String())
	}
}

// The admin edits the policy under its own validator: an unrelated settings
// change does not make the edit stale, a stale policy tag does.
func TestAdminHistoryImportPolicyGuardedWrite(t *testing.T) {
	f := &fakeAdminSettingsWrite{stored: map[string]string{"server.log_level": "info"}}
	deps := pilotDeps(nil, nil)
	deps.CursorSecret = []byte("synthetic-settings-test-secret")
	deps.AdminSettingsWrite = f
	deps.WatchProviders = policyWatchProviders{}
	h := NewHandler(deps)
	path := Prefix + "/admin/history-imports/policy"

	read := do(t, h, http.MethodGet, path, "", bearer(adminToken))
	tag := read.Header().Get("ETag")
	var initial AdminHistoryImportPolicy
	if err := json.Unmarshal(read.Body.Bytes(), &initial); err != nil || read.Code != 200 || tag == "" {
		t.Fatalf("read: %d %q %s", read.Code, tag, read.Body.String())
	}
	if initial.PersonalImports != "own_servers" || len(initial.BlockedWatchProviders) != 0 || len(initial.WatchProviders) != 2 {
		t.Fatalf("default policy = %+v", initial)
	}

	body := `{"personal_imports":"admin_sources","blocked_watch_providers":["simkl"]}`
	requireProblem(t, do(t, h, http.MethodPut, path, body, bearer(adminToken)), TypePreconditionRequired)
	requireProblem(t, do(t, h, http.MethodPut, path, body, bearer(memberToken)), TypePermissionDenied)

	f.stored["server.log_level"] = "debug"
	saved := do(t, h, http.MethodPut, path, body, with(bearer(adminToken), "If-Match", tag))
	if saved.Code != 200 || f.stored[config.HistoryImportPersonalImportsSettingKey] != "admin_sources" || f.stored[config.HistoryImportBlockedWatchProvidersSettingKey] != `["simkl"]` {
		t.Fatalf("save: %d %s stored=%v", saved.Code, saved.Body.String(), f.stored)
	}
	newTag := saved.Header().Get("ETag")
	if newTag == "" || newTag == tag {
		t.Fatalf("write did not advance the validator: %q -> %q", tag, newTag)
	}
	requireProblem(t, do(t, h, http.MethodPut, path, `{"personal_imports":"off","blocked_watch_providers":[]}`, with(bearer(adminToken), "If-Match", tag)), TypePreconditionFailed)
	if f.stored[config.HistoryImportPersonalImportsSettingKey] != "admin_sources" {
		t.Fatal("stale write replaced the policy")
	}
}

// A child profile reads that it may import from nothing, whatever the policy
// allows the account's other profiles.
func TestHistoryImportPolicyForChildProfile(t *testing.T) {
	fake := fixtureHistoryImports()
	fake.childProfiles = map[string]bool{"p-owner": true}
	h := newTestHandler(t, historyImportDeps(fake))
	rec := do(t, h, http.MethodGet, "/api/v2/history-imports/policy", "", mainProfile(memberToken))
	if rec.Code != http.StatusOK {
		t.Fatalf("policy read: %d %s", rec.Code, rec.Body.String())
	}
	var got HistoryImportPolicy
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if !got.ChildProfile || got.AdminSourcesAllowed || got.OwnServersAllowed {
		t.Fatalf("child profile policy = %+v, want child_profile and nothing allowed", got)
	}
	if got := readHistoryImportPolicy(t, h); got.ChildProfile || !got.OwnServersAllowed {
		t.Fatalf("no acting profile: policy = %+v, want today's behavior", got)
	}
}

// A watch-provider operation that would import into a child profile answers
// as history import does: 403 personal_import_not_allowed with the same
// detail, and a profile check that can't run is 503.
func TestWatchProviderChildProfileRefusal(t *testing.T) {
	p := watchProviderProblem(fmt.Errorf("updating connection: %w", historyimport.ErrChildProfileImport))
	if p.Type != TypePersonalImportNotAllowed.URI() || p.Detail != historyimport.ChildProfileImportMessage {
		t.Fatalf("child refusal = %s %q, want personal_import_not_allowed with the child message", p.Type, p.Detail)
	}
	if p := watchProviderProblem(fmt.Errorf("%w: db down", historyimport.ErrPersonalPolicyUnavailable)); p.Type != TypeDependencyUnavailable.URI() {
		t.Fatalf("unreadable profile = %s, want dependency_unavailable", p.Type)
	}
}
