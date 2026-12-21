package apiv2

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	mediarequests "github.com/Silo-Server/silo-server/internal/requests"
)

type fakeAdminRequests struct {
	handlers.RequestService
	settings                  mediarequests.Settings
	integration               mediarequests.Integration
	limit                     mediarequests.UserLimit
	viewer                    mediarequests.Viewer
	writes                    int
	stale                     bool
	filter                    mediarequests.ListFilter
	action, reason, requestID string
	probedBaseURL             string
	probedBaseURLCleared      bool
	probedTestConnection      bool
	// failed gives every returned request the errors a failed submission
	// leaves (withSubmissionErrors).
	failed bool
}

func fixtureAdminRequests() *fakeAdminRequests {
	return &fakeAdminRequests{settings: mediarequests.Settings{RequestsEnabled: true, GlobalMaxRequests: 5, GlobalWindowDays: 7, Revision: 1}, integration: mediarequests.Integration{ID: "integration-1", Name: "Router", CapabilityID: "arr", InstallationID: new(7), BaseURL: "https://router.example.test", APIKeyRef: "private-key", UpdatedAt: fixedTime(), Revision: 2}, limit: mediarequests.UserLimit{UserID: 2, LimitMode: mediarequests.LimitModeInherit, ApprovalMode: mediarequests.ApprovalModeInherit, Revision: 3}}
}
func (f *fakeAdminRequests) GetSettings(_ context.Context, v mediarequests.Viewer) (mediarequests.Settings, error) {
	f.viewer = v
	return f.settings, nil
}
func (f *fakeAdminRequests) UpdateSettingsConditional(_ context.Context, v mediarequests.Viewer, r mediarequests.Settings, rev int64) (mediarequests.Settings, error) {
	f.viewer = v
	if f.stale {
		f.settings.Revision++
		return mediarequests.Settings{}, mediarequests.ErrStaleRevision
	}
	if rev != -1 && rev != f.settings.Revision {
		return mediarequests.Settings{}, mediarequests.ErrStaleRevision
	}
	f.writes++
	r.Revision = f.settings.Revision + 1
	f.settings = r
	return r, nil
}
func (f *fakeAdminRequests) GetUserLimit(_ context.Context, v mediarequests.Viewer, id int) (*mediarequests.UserLimit, error) {
	f.viewer = v
	if id != 2 {
		return nil, mediarequests.ErrNotFound
	}
	return &f.limit, nil
}
func (f *fakeAdminRequests) UpsertUserLimitConditional(_ context.Context, v mediarequests.Viewer, r mediarequests.UserLimit, rev int64) (*mediarequests.UserLimit, error) {
	f.viewer = v
	if rev != -1 && rev != f.limit.Revision {
		return nil, mediarequests.ErrStaleRevision
	}
	f.writes++
	r.Revision = f.limit.Revision + 1
	f.limit = r
	return &r, nil
}
func (f *fakeAdminRequests) GetIntegration(_ context.Context, v mediarequests.Viewer, id string) (*mediarequests.Integration, error) {
	f.viewer = v
	if id != f.integration.ID {
		return nil, mediarequests.ErrNotFound
	}
	return &f.integration, nil
}
func (f *fakeAdminRequests) ListIntegrations(_ context.Context, v mediarequests.Viewer) ([]mediarequests.Integration, error) {
	f.viewer = v
	return []mediarequests.Integration{f.integration}, nil
}
func (f *fakeAdminRequests) CreateIntegration(_ context.Context, v mediarequests.Viewer, r mediarequests.Integration) (*mediarequests.Integration, error) {
	f.viewer = v
	f.writes++
	r.ID = "created-1"
	r.UpdatedAt = fixedTime()
	r.Revision = 4
	return &r, nil
}
func (f *fakeAdminRequests) UpdateIntegrationConditional(_ context.Context, v mediarequests.Viewer, r mediarequests.Integration, rev int64) (*mediarequests.Integration, error) {
	f.viewer = v
	if rev != -1 && rev != f.integration.Revision {
		return nil, mediarequests.ErrStaleRevision
	}
	f.writes++
	r.Revision = f.integration.Revision + 1
	r.UpdatedAt = fixedTime()
	f.integration = r
	return &r, nil
}
func (f *fakeAdminRequests) DeleteIntegrationConditional(_ context.Context, v mediarequests.Viewer, _ string, rev int64) error {
	f.viewer = v
	if rev != -1 && rev != f.integration.Revision {
		return mediarequests.ErrStaleRevision
	}
	f.writes++
	return nil
}
func (f *fakeAdminRequests) LoadIntegrationOptions(_ context.Context, v mediarequests.Viewer, r mediarequests.Integration) (map[string][]mediarequests.RouterOption, error) {
	f.viewer = v
	f.probedBaseURL = r.BaseURL
	f.probedBaseURLCleared = r.BaseURLCleared
	f.probedTestConnection = r.TestConnection
	if r.APIKeyRef == "bad" {
		return nil, &mediarequests.ValidationError{FieldErrors: map[string]string{"api_key_ref": "invalid key"}}
	}
	if r.APIKeyRef == "unreachable" {
		return nil, &mediarequests.IntegrationUnreachableError{Detail: "Nothing answered at that address. Check the host and port.", Err: fmt.Errorf("dial tcp: connect: connection refused")}
	}
	return map[string][]mediarequests.RouterOption{}, nil
}

func (f *fakeAdminRequests) ListAdmin(_ context.Context, v mediarequests.Viewer, filter mediarequests.ListFilter) ([]*mediarequests.Request, error) {
	f.viewer = v
	f.filter = filter
	rows := []*mediarequests.Request{f.request("r-3", 3), f.request("r-2", 2), f.request("r-1", 1)}
	out := []*mediarequests.Request{}
	for _, r := range rows {
		if filter.Before != nil && r.ID >= filter.Before.ID {
			continue
		}
		out = append(out, r)
		if len(out) == filter.Limit {
			break
		}
	}
	return out, nil
}
func (f *fakeAdminRequests) moderate(v mediarequests.Viewer, action, id, reason string) (*mediarequests.Request, error) {
	f.viewer = v
	f.action, f.requestID, f.reason = action, id, reason
	f.writes++
	return f.request(id, 1), nil
}
func (f *fakeAdminRequests) request(id string, tmdbID int) *mediarequests.Request {
	r := fixtureMediaRequest(id, tmdbID)
	if f.failed {
		withSubmissionErrors(r)
	}
	return r
}
func (f *fakeAdminRequests) Approve(_ context.Context, v mediarequests.Viewer, id string) (*mediarequests.Request, error) {
	return f.moderate(v, "approve", id, "")
}
func (f *fakeAdminRequests) Decline(_ context.Context, v mediarequests.Viewer, id, reason string) (*mediarequests.Request, error) {
	return f.moderate(v, "decline", id, reason)
}
func (f *fakeAdminRequests) Cancel(_ context.Context, v mediarequests.Viewer, id, reason string) (*mediarequests.Request, error) {
	return f.moderate(v, "cancel", id, reason)
}
func (f *fakeAdminRequests) Retry(_ context.Context, v mediarequests.Viewer, id string) (*mediarequests.Request, error) {
	return f.moderate(v, "retry", id, "")
}
func adminRequestsHandler(f *fakeAdminRequests) http.Handler {
	deps := requestDeps(fixtureRequests())
	deps.AdminRequests = f
	return NewHandler(deps)
}

var actingRequestAdmin = with(bearer(adminToken), "X-Profile-Id", "p-primary")

const requestIntegrationBody = `{"name":"Router","capability_id":"arr","installation_id":"7","supported_media_types":["movie"],"plugin_config":{},"enabled":true,"base_url":"https://router.example.test","api_key_ref":"private-key"}`

func TestAdminRequestIntegrationSecretsAndGuard(t *testing.T) {
	f := fixtureAdminRequests()
	h := adminRequestsHandler(f)
	path := Prefix + "/admin/request-integrations/integration-1"
	r := do(t, h, http.MethodGet, path, "", actingRequestAdmin)
	if r.Code != 200 || strings.Contains(r.Body.String(), "private-key") || strings.Contains(r.Body.String(), "api_key_ref") || !strings.Contains(r.Body.String(), `"has_api_key":true`) {
		t.Fatal(r.Code, r.Body.String())
	}
	tag := r.Header().Get("ETag")
	requireProblem(t, do(t, h, http.MethodDelete, path, "", actingRequestAdmin), TypePreconditionRequired)
	missing := do(t, h, http.MethodDelete, Prefix+"/admin/request-integrations/missing", "", with(actingRequestAdmin, "If-Match", `"stale"`))
	requireProblem(t, missing, TypeNotFound)
	f.integration.Revision++
	requireProblem(t, do(t, h, http.MethodDelete, path, "", with(actingRequestAdmin, "If-Match", tag)), TypePreconditionFailed)
	if f.writes != 0 {
		t.Fatal("stale delete changed state")
	}
	saved := do(t, h, http.MethodPut, path, requestIntegrationBody, with(actingRequestAdmin, "If-Match", "*"))
	if saved.Code != 200 || strings.Contains(saved.Body.String(), "private-key") {
		t.Fatal(saved.Code, saved.Body.String())
	}
	deleted := do(t, h, http.MethodDelete, path, "", with(actingRequestAdmin, "If-Match", saved.Header().Get("ETag")))
	if deleted.Code != 204 || deleted.Header().Get("ETag") != "" {
		t.Fatal(deleted.Code, deleted.Body.String())
	}
	created := do(t, h, http.MethodPost, Prefix+"/admin/request-integrations", requestIntegrationBody, actingRequestAdmin)
	if created.Code != 201 || created.Header().Get("Location") != Prefix+"/admin/request-integrations/created-1" {
		t.Fatal(created.Code, created.Body.String())
	}
}

func adminRequestFixtureCases() []fixtureCase {
	cases := []fixtureCase{
		{name: "admin_request_settings_ok", operationID: "getAdminRequestSettings", path: Prefix + "/admin/request-settings", schema: "AdminRequestSettings"},
		{name: "admin_request_limit_ok", operationID: "getAdminRequestUserLimit", path: Prefix + "/admin/request-users/2/limit", schema: "AdminRequestUserLimit"},
		{name: "admin_request_integration_ok", operationID: "getRequestIntegration", path: Prefix + "/admin/request-integrations/integration-1", schema: "AdminRequestIntegration"},
		{name: "admin_request_integrations_ok", operationID: opListRequestIntegrations, path: Prefix + "/admin/request-integrations", schema: "CollectionAdminRequestIntegration"},
		{name: "admin_requests_ok", operationID: opListAdminRequests, path: Prefix + "/admin/requests", schema: "MediaRequestCollection"},
		{name: "admin_request_integration_created", operationID: "createRequestIntegration", method: http.MethodPost, path: Prefix + "/admin/request-integrations", body: requestIntegrationBody, schema: "AdminRequestIntegration", status: 201},
	}
	for i := range cases {
		c := &cases[i]
		if c.method == "" {
			c.method = http.MethodGet
		}
		if c.status == 0 {
			c.status = 200
		}
		c.headers = actingRequestAdmin
		c.scenario = "Acting administrator reads or configures requests with synthetic integration state."
		c.schema = "#/components/schemas/" + c.schema
		c.assertHeaders = []string{"Content-Type", "Cache-Control"}
		if strings.Contains(c.name, "settings") || strings.Contains(c.name, "limit") || c.name == "admin_request_integration_ok" || c.status == 201 {
			c.assertHeaders = append(c.assertHeaders, "ETag")
		}
		if c.status == 201 {
			c.assertHeaders = append(c.assertHeaders, "Location")
		}
	}
	return cases
}

type previewRequestAdmin struct {
	*fakeAdminRequests
	adminRequestRoutes
}

func (previewRequestAdmin) PreviewRoute(context.Context, mediarequests.Viewer, mediarequests.MediaType, int, int) (*mediarequests.RoutePreview, error) {
	return &mediarequests.RoutePreview{Jobs: []mediarequests.Target{
		{Variant: "Original", Quality: mediarequests.Quality1080p, IntegrationID: "films", Job: []byte("private"), OperationKey: "secret"},
		{Variant: "Dub", Quality: mediarequests.Quality1080p, IntegrationID: "films"},
	}}, nil
}

func TestAdminPlanPreviewPreservesIndependentOrders(t *testing.T) {
	deps := requestDeps(fixtureRequests())
	deps.AdminRequests = previewRequestAdmin{fakeAdminRequests: fixtureAdminRequests()}
	rec := do(t, NewHandler(deps), http.MethodPost, Prefix+"/admin/request-routes/preview", `{"media_type":"movie","tmdb_id":42}`, actingRequestAdmin)
	var body struct {
		Jobs []map[string]any `json:"jobs"`
	}
	decodeBody(t, rec.Body, &body)
	if rec.Code != 200 || len(body.Jobs) != 2 || body.Jobs[0]["variant"] != "Original" || body.Jobs[1]["variant"] != "Dub" || body.Jobs[0]["operation_key"] != nil || body.Jobs[0]["job"] != nil {
		t.Fatal(rec.Code, rec.Body.String())
	}
}

func TestOrderedRouteActionRoundTrip(t *testing.T) {
	var body AdminRequestRouteBody
	if err := json.Unmarshal([]byte(`{"actions":[{"slot":"original","integration_id":"movies","variant_id":"first","required":true,"overrides":{"profile_id":2}},{"slot":"dub","skip":true}]}`), &body); err != nil {
		t.Fatal(err)
	}
	converted := adminRequestRouteOf(body.domain("r"))
	raw, err := json.Marshal(converted)
	if err != nil {
		t.Fatal(err)
	}
	var check struct {
		Actions []map[string]any `json:"actions"`
	}
	if err := json.Unmarshal(raw, &check); err != nil {
		t.Fatal(err)
	}
	if len(check.Actions) != 2 || check.Actions[0]["variant_id"] != "first" || check.Actions[0]["required"] != true || check.Actions[0]["overrides"] == nil || check.Actions[1]["slot"] != "dub" || check.Actions[1]["skip"] != true {
		t.Fatal(string(raw))
	}
}

func (f *fakeAdminRequests) RequestOptionsSupported(context.Context) bool { return true }

func (f *fakeAdminRequests) ApproverOptions(_ context.Context, v mediarequests.Viewer, _ string) (mediarequests.RequesterOffer, error) {
	if !v.IsAdmin {
		return mediarequests.RequesterOffer{}, mediarequests.ErrForbidden
	}
	return mediarequests.RequesterOffer{Token: "admin-offer", Saved: mediarequests.RequesterChoices{Version: 1, Choices: []mediarequests.RequesterChoice{{Key: "folder", Value: "/private/location", ValueLabel: "Folder 2"}}}, ReviewRequired: true, RequesterReselectionRequired: true}, nil
}

func (f *fakeAdminRequests) ApproveWithOptions(_ context.Context, v mediarequests.Viewer, id, offer string, picks map[string]string) (*mediarequests.Request, error) {
	if offer != "admin-offer" || picks["profile"] != "balanced" {
		return nil, &mediarequests.ValidationError{FieldErrors: map[string]string{"options_offer": "Refresh the choices."}}
	}
	return f.moderate(v, "approve", id, "")
}

func TestRequestOptionApproval(t *testing.T) {
	f := fixtureAdminRequests()
	h := adminRequestsHandler(f)
	path := Prefix + "/admin/requests/r-1/"
	requireProblem(t, do(t, h, "GET", path+"options", "", requestOwner), TypePermissionDenied)
	r := do(t, h, "GET", path+"options", "", actingRequestAdmin)
	if r.Code != 200 || !strings.Contains(r.Body.String(), `"offer":"admin-offer"`) || !strings.Contains(r.Body.String(), `"value_label":"Folder 2"`) || strings.Contains(r.Body.String(), "/private/") || !strings.Contains(r.Body.String(), `"review_required":true`) || !strings.Contains(r.Body.String(), `"requester_reselection_required":true`) {
		t.Fatal(r.Code, r.Body.String())
	}
	body := `{"options":{"profile":"balanced"},"options_offer":"outdated"}`
	r = do(t, h, "POST", path+"approve", body, actingRequestAdmin)
	requireProblem(t, r, TypeValidationFailed)
	if !strings.Contains(r.Body.String(), "body.options_offer") {
		t.Fatal(r.Body.String())
	}
	requireProblem(t, do(t, h, "POST", path+"retry", body, actingRequestAdmin), TypeValidationFailed)
	if f.writes != 0 {
		t.Fatal("applied stale picks")
	}
	r = do(t, h, "POST", path+"approve", strings.Replace(body, "outdated", "admin-offer", 1), actingRequestAdmin)
	if r.Code != 200 || f.writes != 1 {
		t.Fatal(r.Code, r.Body.String())
	}
}

func TestRequestOptionIntegrationPolicy(t *testing.T) {
	f := fixtureAdminRequests()
	h := adminRequestsHandler(f)
	path := Prefix + "/admin/request-integrations/integration-1"
	for _, tc := range []struct {
		policy string
		nilMap bool
		count  int
	}{{`"request_options":{"profile":"requester"},`, false, 1}, {`"request_options":{},`, false, 0}, {"", true, 0}} {
		r := do(t, h, "PUT", path, "{"+tc.policy+requestIntegrationBody[1:], with(actingRequestAdmin, "If-Match", "*"))
		if r.Code != 200 || (f.integration.RequestOptions == nil) != tc.nilMap || len(f.integration.RequestOptions) != tc.count || (tc.count == 1 && !strings.Contains(r.Body.String(), `"profile":"requester"`)) {
			t.Fatal(r.Code, r.Body.String(), f.integration.RequestOptions)
		}
	}
}

func TestRequestVersionPolicy(t *testing.T) {
	f := fixtureAdminRequests()
	h := adminRequestsHandler(f)
	path := Prefix + "/admin/request-settings"
	get := do(t, h, "GET", path, "", actingRequestAdmin)
	if !strings.Contains(get.Body.String(), `"version_policy":{}`) {
		t.Fatal(get.Code, get.Body.String())
	}
	body := `{"requests_enabled":true,"global_max_requests":5,"global_window_days":7,"global_auto_approval_enabled":true,"force_dual_quality":false,"version_policy":{"standard":{"allowed":true},"uhd":{"allowed":true,"require_approval":false}}}`
	r := do(t, h, "PUT", path, body, with(actingRequestAdmin, "If-Match", "*"))
	if r.Code != 200 || !strings.Contains(r.Body.String(), `"require_approval":false`) {
		t.Fatal(r.Code, r.Body.String())
	}
	requireProblem(t, do(t, h, "PUT", path, strings.Replace(body, "uhd", "invalid", 1), with(actingRequestAdmin, "If-Match", "*")), TypeValidationFailed)
	const results = `"results":{"` + offeredResult + `":{"allowed":false,"require_approval":true}}`
	withResults := strings.Replace(body, `"standard"`, results+`,"standard"`, 1)
	r = do(t, h, "PUT", path, withResults, with(actingRequestAdmin, "If-Match", "*"))
	if r.Code != 200 || !strings.Contains(r.Body.String(), results) {
		t.Fatalf("per-result denial lost on round trip: %d %s", r.Code, r.Body)
	}
	requireProblem(t, do(t, h, "PUT", path, strings.Replace(withResults, "require_approval", "unknown", 1), with(actingRequestAdmin, "If-Match", "*")), TypeValidationFailed)
}
