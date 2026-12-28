package apiv2

import (
	"context"
	"net/http"
	"strings"
	"testing"

	mediarequests "github.com/Silo-Server/silo-server/internal/requests"
	"github.com/Silo-Server/silo-server/internal/requestsystem/manual"
)

type fakeAdminRequests struct {
	AdminRequestService
	settings    mediarequests.Settings
	integration mediarequests.Integration
	limit       mediarequests.UserLimit
	viewer      mediarequests.Viewer
}

func fixtureAdminRequests() *fakeAdminRequests {
	return &fakeAdminRequests{settings: mediarequests.Settings{RequestsEnabled: true, GlobalMaxRequests: 5, GlobalWindowDays: 7, Revision: 1}, integration: mediarequests.Integration{ID: "integration-1", Name: "Router", CapabilityID: "arr", InstallationID: new(7), BaseURL: "https://router.example.test", APIKeyRef: "private-key", UpdatedAt: fixedTime(), Revision: 2}, limit: mediarequests.UserLimit{UserID: 2, LimitMode: mediarequests.LimitModeInherit, ApprovalMode: mediarequests.ApprovalModeInherit, Revision: 3}}
}
func (f *fakeAdminRequests) GetSettings(_ context.Context, v mediarequests.Viewer) (mediarequests.Settings, error) {
	f.viewer = v
	return f.settings, nil
}
func (f *fakeAdminRequests) UpdateSettingsConditional(_ context.Context, v mediarequests.Viewer, r mediarequests.Settings, rev int64) (mediarequests.Settings, error) {
	panic("unused")
}
func (f *fakeAdminRequests) GetUserLimit(_ context.Context, v mediarequests.Viewer, id int) (*mediarequests.UserLimit, error) {
	f.viewer = v
	return &f.limit, nil
}
func (f *fakeAdminRequests) UpsertUserLimitConditional(_ context.Context, v mediarequests.Viewer, r mediarequests.UserLimit, rev int64) (*mediarequests.UserLimit, error) {
	panic("unused")
}
func (f *fakeAdminRequests) ListIntegrations(_ context.Context, v mediarequests.Viewer) ([]mediarequests.Integration, error) {
	f.viewer = v
	return []mediarequests.Integration{f.integration}, nil
}
func adminRequestsHandler(f *fakeAdminRequests) http.Handler {
	deps := requestDeps(fixtureRequests())
	deps.AdminRequests = f
	return NewHandler(deps)
}

var actingRequestAdmin = with(bearer(adminToken), "X-Profile-Id", "p-primary")

func TestAdminRequestIntegrationListHidesCredentials(t *testing.T) {
	f := fixtureAdminRequests()
	f.integration.PluginConfig = map[string]any{"service_kind": "movie", "private": "sensitive"}
	r := do(t, adminRequestsHandler(f), http.MethodGet, Prefix+"/admin/request-integrations", "", actingRequestAdmin)
	body := r.Body.String()
	if r.Code != http.StatusOK || !strings.Contains(body, `"service_kind":"movie"`) || strings.Contains(body, f.integration.BaseURL) || strings.Contains(body, f.integration.APIKeyRef) || strings.Contains(body, "sensitive") {
		t.Fatal("expected only public connection metadata", r.Code)
	}
}

func adminRequestFixtureCases() []fixtureCase {
	cases := []fixtureCase{
		{name: "admin_request_settings_ok", operationID: "getAdminRequestSettings", path: Prefix + "/admin/request-settings", schema: "AdminRequestSettings"},
		{name: "admin_request_limit_ok", operationID: "getAdminRequestUserLimit", path: Prefix + "/admin/request-users/2/limit", schema: "AdminRequestUserLimit"},
		{name: "admin_request_integrations_ok", operationID: opListRequestIntegrations, path: Prefix + "/admin/request-integrations", schema: "CollectionAdminRequestIntegration"},
	}
	for i := range cases {
		c := &cases[i]
		c.method, c.status = http.MethodGet, http.StatusOK
		c.headers = actingRequestAdmin
		c.scenario = "Acting administrator reads or configures requests with synthetic integration state."
		c.schema = "#/components/schemas/" + c.schema
		c.assertHeaders = []string{"Content-Type", "Cache-Control"}
		if strings.Contains(c.name, "settings") || strings.Contains(c.name, "limit") {
			c.assertHeaders = append(c.assertHeaders, "ETag")
		}
	}
	upgraded := func(_ *testing.T, deps *Dependencies) {
		settings := fixtureRequestSystemSettings()
		settings.settings.Active = &manual.Owner
		deps.RequestSystemSettings, deps.RequestRules = settings, &fakeRequestRules{}
	}
	return append(cases,
		fixtureCase{name: "admin_request_system_manual", operationID: "getAdminRequestSystem", method: http.MethodGet, path: requestSystemPath,
			scenario: "Manual requests is active. The server can import saved settings when switching to the installed plugin.",
			headers:  actingRequestAdmin, status: http.StatusOK, schema: "#/components/schemas/AdminRequestSystem", assertHeaders: []string{"Content-Type", "Cache-Control", "ETag"}, deps: upgraded},
		fixtureCase{name: "admin_request_import_refused", operationID: "updateAdminRequestSystem", method: http.MethodPut, path: requestSystemPath,
			scenario: "The plugin cannot import these settings. Saved settings are read-only, so the administrator must enter settings manually after switching.",
			headers:  with(actingRequestAdmin, "If-Match", requestSystemSettingsTag(5).String()), status: http.StatusUnprocessableEntity, schema: "#/components/schemas/Problem",
			body:          `{"active":{"plugin_id":"silo.requests.example","capability_id":"requests"},"share_requester_email":false,"import_existing":true}`,
			assertHeaders: []string{"Content-Type", "Cache-Control"}, deps: upgraded},
		fixtureCase{name: "admin_request_rules_manual", operationID: "listRequestRules", method: http.MethodGet, path: requestRulesPath,
			scenario: "Manual requests does not support request rules.",
			headers:  actingRequestAdmin, status: http.StatusOK, schema: "#/components/schemas/AdminRequestRuleList", assertHeaders: []string{"Content-Type", "Cache-Control"}, deps: upgraded},
	)
}
