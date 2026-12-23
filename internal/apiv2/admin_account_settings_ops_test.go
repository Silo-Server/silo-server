package apiv2

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/api/handlers"
	apimw "github.com/Silo-Server/silo-server/internal/api/middleware"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

const adminSettingsBase = Prefix + "/admin/users/7/settings"

// fakeAdminSettingsMore records what the admin settings operations hand the
// settings service.
type fakeAdminSettingsMore struct {
	fakeAdminAccountSettings
	userID    int
	effective *handlers.AdminEffectiveSettingsQuery
}

func (f *fakeAdminSettingsMore) SetAdminAccountSetting(ctx context.Context, userID int, in handlers.SettingIdentityRequest, value json.RawMessage) (handlers.SettingValueView, error) {
	panic("unused")
}

func (f *fakeAdminSettingsMore) DeleteAdminAccountSetting(ctx context.Context, userID int, in handlers.SettingIdentityRequest) error {
	panic("unused")
}

func (f *fakeAdminSettingsMore) reached() bool {
	return f.userID != 0 || f.writes != 0
}

func (f *fakeAdminSettingsMore) ListAdminAccountSettingsFiltered(ctx context.Context, userID int, filter userstore.AdminSettingValueFilter, after userstore.SettingIdentity, limit int) ([]handlers.SettingValueView, bool, error) {
	panic("unused")
}

func (f *fakeAdminSettingsMore) ResolveAdminEffectiveSettings(_ context.Context, userID int, q handlers.AdminEffectiveSettingsQuery) ([]handlers.EffectiveSettingValueView, error) {
	f.userID, f.effective = userID, &q
	return []handlers.EffectiveSettingValueView{{Key: "ui.theme", Value: json.RawMessage(`"midnight-cinema"`), Source: "default", DefinitionRevision: 1}}, nil
}

func (f *fakeAdminSettingsMore) ResolveAdminEffectiveSettingContexts(_ context.Context, userID int, q handlers.AdminEffectiveSettingsQuery, contexts []handlers.EffectiveContextRequest) ([]handlers.EffectiveSettingContextView, error) {
	panic("unused")
}

func (f *fakeAdminSettingsMore) BatchAdminAccountSettings(_ context.Context, userID int, entries []handlers.AdminSettingBatchEntry) ([]handlers.ExplicitSettingValueView, error) {
	panic("unused")
}

// fakeAdminPluginSettings records the account plugin settings are read and
// written for, and the last write.
type fakeAdminPluginSettings struct {
	fakePluginSettingsSeam
	users      []int
	configured []string
}

func (f *fakeAdminPluginSettings) GetAdminUserPluginSettings(ctx context.Context, userID, id int) (handlers.AdminPluginSettingsView, error) {
	f.users = append(f.users, userID)
	view, err := f.GetUserPluginSettings(ctx, userID, id)
	return handlers.AdminPluginSettingsView{PluginUserSettingsDetailView: view, ConfiguredSecrets: f.configured}, err
}

func (f *fakeAdminPluginSettings) SetAdminUserPluginSettings(ctx context.Context, userID, id int, write handlers.AdminPluginSettingsWrite) error {
	panic("unused")
}

// adminSettingsResolver gives account 7's p-kid a playback ceiling the
// administrator's own scope lacks, so a test can tell which scope reached the
// service.
type adminSettingsResolver struct{}

func (adminSettingsResolver) Resolve(ctx context.Context, in access.ResolveInput) (access.Scope, error) {
	scope, err := fakeResolver{}.Resolve(ctx, in)
	if err == nil && in.UserID == 7 && in.ProfileID == "p-kid" {
		scope.MaxPlaybackQuality = "720p"
	}
	return scope, err
}

func adminSettingsFixture(t *testing.T) (http.Handler, *fakeAdminSettingsMore, *fakeAdminPluginSettings, *fakeAdminAccounts) {
	t.Helper()
	settings := &fakeAdminSettingsMore{}
	_, _, seam, values := settingsFakes()
	plugins := &fakeAdminPluginSettings{fakePluginSettingsSeam: *seam}
	accounts := fixtureAdminAccounts()
	deps := requestDeps(fixtureRequests())
	deps.AdminAccounts = accounts
	deps.AdminAccountSettings = settings
	deps.SettingValues = values
	deps.PluginSettings = plugins
	deps.ViewerAccess = apimw.NewViewerAccessMiddleware(adminSettingsResolver{})
	return NewHandler(deps), settings, plugins, accounts
}

const adminBatchBody = `{"entries":[{"key":"ui.theme","scope":"profile","profile_id":"p-kid","value":"cinema-light"},{"key":"playback.preferred_quality","scope":"profile","profile_id":"p-kid","delete":true}]}`

// Only the server Owner may change another admin account's settings; reads
// stay open to every administrator.
func TestAdminSettingsWritesFollowTheOwnerRules(t *testing.T) {
	h, settings, plugins, accounts := adminSettingsFixture(t)
	accounts.snapshot.User.Role = "admin"
	for _, c := range []struct{ method, path, body string }{
		{http.MethodPut, adminSettingsBase + "/values/ui.theme?scope=profile&profile_id=p-kid", `{"value":"cinema-light"}`},
		{http.MethodDelete, adminSettingsBase + "/values/ui.theme?scope=profile&profile_id=p-kid", ""},
		{http.MethodPut, adminSettingsBase + "/values/batch", adminBatchBody},
		{http.MethodPut, Prefix + "/admin/users/7/profiles/p-kid/settings/values/nav.shortcuts/item", `{"item":{"type":"home","label":"Home"},"present":true}`},
		{http.MethodPut, adminSettingsBase + "/plugins/3", `{"values":{"region":"gb"}}`},
	} {
		requireProblem(t, do(t, h, c.method, c.path, c.body, actingRequestAdmin), TypePermissionDenied)
	}
	if settings.reached() || len(plugins.users) != 0 {
		t.Fatal("a refused write reached the settings service")
	}
	for _, path := range []string{"/values", "/values/effective?profile_id=p-kid", "/plugins/3"} {
		if rec := do(t, h, http.MethodGet, adminSettingsBase+path, "", actingRequestAdmin); rec.Code != http.StatusOK {
			t.Fatalf("read %s: %d %s", path, rec.Code, rec.Body)
		}
	}
}
