package apiv2

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"

	"github.com/Silo-Server/silo-server/internal/plugins"
	"github.com/Silo-Server/silo-server/internal/requestsystem"
	"github.com/Silo-Server/silo-server/internal/requestsystem/manual"
	"github.com/Silo-Server/silo-server/internal/requestsystem/portal"
)

// fakeRequestSystem is an active request plugin with one series request.
type fakeRequestSystem struct {
	inactive bool
	err      error
	response *pluginv1.RequestActionResponse
	got      portal.Action
	viewer   portal.Viewer
	next     *requestsystem.Cursor
	after    *requestsystem.Cursor
	searched []string
}

func fixtureRequestRecord() *portal.Record {
	at := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	return &portal.Record{
		RequestRecord: &pluginv1.RequestRecord{
			Id: "rec-1", Revision: 3, Seasons: []int32{1, 2},
			Title:    &pluginv1.RequestTitle{MediaType: "series", ExternalIds: map[string]string{"tmdb": "1396", "tvdb": "81189"}, Name: "Example Series", Year: 2008},
			Phase:    pluginv1.RequestPhase_REQUEST_PHASE_WORKING,
			Approval: pluginv1.RequestApproval_REQUEST_APPROVAL_GRANTED,
			Label:    "Downloading", Detail: "1 of 2 seasons",
			Parts: []*pluginv1.RequestPart{
				{Label: "Season 1", Phase: pluginv1.RequestPhase_REQUEST_PHASE_DONE, Done: 7, Total: 7},
				{Label: "Season 2", Phase: pluginv1.RequestPhase_REQUEST_PHASE_WORKING, Done: 2, Total: 13},
			},
			Actions:   []*pluginv1.RequestAction{{Id: "cancel", Kind: pluginv1.RequestActionKind_REQUEST_ACTION_KIND_CANCEL, Label: "Cancel request", Style: "danger", ConfirmText: "Cancel this request?"}},
			CreatedAt: timestamppb.New(at), UpdatedAt: timestamppb.New(at.Add(time.Hour)),
		},
		Mine: true, Requester: "Owner", PosterPath: "/example.jpg",
	}
}

func (f *fakeRequestSystem) ready(viewer portal.Viewer) error {
	f.viewer = viewer
	if f.inactive {
		return portal.ErrInactive
	}
	return f.err
}

func (f *fakeRequestSystem) Status(_ context.Context, viewer portal.Viewer) (*portal.Status, error) {
	if err := f.ready(viewer); err != nil {
		return nil, err
	}
	return &portal.Status{System: &portal.System{
		Owner: requestsystem.Owner{PluginID: "silo.requests.example", CapabilityID: "requests"}, Name: "Example Requests", MediaTypes: []string{"movie", "series", "audiobook"},
		MediaTypeNames: map[string]string{"audiobook": "Audiobooks"}, Ready: true,
	}, Allowed: true, Approves: []string{"movie"}, Waiting: 3}, nil
}

func (f *fakeRequestSystem) Titles(_ context.Context, viewer portal.Viewer, titles []*pluginv1.RequestTitle) ([]portal.Title, error) {
	if err := f.ready(viewer); err != nil {
		return nil, err
	}
	out := make([]portal.Title, len(titles))
	for i, title := range titles {
		out[i].Requestable = true
		if title.GetExternalIds()["tmdb"] == "1396" {
			out[i].Records = []*portal.Record{fixtureRequestRecord()}
		}
	}
	return out, nil
}

func (f *fakeRequestSystem) Search(_ context.Context, viewer portal.Viewer, mediaType, query, page string) ([]portal.Match, string, error) {
	f.searched = []string{mediaType, query, page}
	if err := f.ready(viewer); err != nil {
		return nil, "", err
	}
	return []portal.Match{{
		RequestTitleMatch: &pluginv1.RequestTitleMatch{
			Title:       &pluginv1.RequestTitle{MediaType: mediaType, ExternalIds: map[string]string{"asin": "B000000001"}, Name: "Example Book", Creator: "Example Author", Year: 1999},
			Description: "A book.", ImageUrl: "https://covers.example.test/1.jpg",
		},
		Title: portal.Title{Requestable: true},
	}}, "page-2", nil
}

func (f *fakeRequestSystem) List(_ context.Context, viewer portal.Viewer, _ portal.View, after *requestsystem.Cursor, _ int) ([]*portal.Record, *requestsystem.Cursor, error) {
	f.after = after
	if err := f.ready(viewer); err != nil {
		return nil, nil, err
	}
	return []*portal.Record{fixtureRequestRecord()}, f.next, nil
}

func (f *fakeRequestSystem) Get(_ context.Context, viewer portal.Viewer, id string) (*portal.Record, error) {
	if err := f.ready(viewer); err != nil {
		return nil, err
	}
	if id != "rec-1" {
		return nil, portal.ErrNotFound
	}
	return fixtureRequestRecord(), nil
}

func (f *fakeRequestSystem) Act(ctx context.Context, viewer portal.Viewer, action portal.Action) (*pluginv1.RequestActionResponse, error) {
	if action.CheckSeason != nil {
		if err := action.CheckSeason(ctx); err != nil {
			return nil, err
		}
	}
	f.got = action
	if err := f.ready(viewer); err != nil {
		return nil, err
	}
	if f.response != nil {
		return f.response, nil
	}
	if action.Preview {
		return &pluginv1.RequestActionResponse{Result: &pluginv1.RequestActionResponse_Form{Form: &pluginv1.RequestForm{
			Title: "Request Example Movie", SubmitLabel: "Request",
			Fields: []*pluginv1.RequestField{{
				Id: "version", Type: "select", Label: "Version", Required: true, Reloads: true, DefaultValue: structpb.NewStringValue("hd"),
				Options: []*pluginv1.RequestFieldOption{{Value: "hd", Label: "HD"}, {Value: "uhd", Label: "4K", DisabledReason: "You can't request 4K."}},
			}},
		}}}, nil
	}
	return &pluginv1.RequestActionResponse{Result: &pluginv1.RequestActionResponse_Done{Done: &pluginv1.RequestDone{RecordIds: []string{"rec-1"}, Message: "Requested."}}}, nil
}

type fakeRequestSystemSettings struct {
	settings  portal.Settings
	err       error
	overtaken bool
}

func fixtureRequestSystemSettings() *fakeRequestSystemSettings {
	return &fakeRequestSystemSettings{settings: portal.Settings{Active: &requestsystem.Owner{PluginID: "silo.requests.example", CapabilityID: "requests"}, Revision: 5}}
}

func (f *fakeRequestSystemSettings) Settings(context.Context) (*portal.Settings, error) {
	out := f.settings
	return &out, nil
}

func (f *fakeRequestSystemSettings) Available(context.Context) ([]portal.Available, error) {
	return []portal.Available{
		{RequestSystem: plugins.RequestSystem{PluginID: manual.Owner.PluginID, CapabilityID: manual.Owner.CapabilityID, DisplayName: manual.Name}},
		{CanImport: *f.settings.Active == manual.Owner, RequestSystem: plugins.RequestSystem{
			PluginID: "silo.requests.example", CapabilityID: "requests", InstallationID: 12, DisplayName: "Example Requests", Description: "Sends requests to an example service.", UsesRequesterEmail: true,
		}},
	}, nil
}

func (f *fakeRequestSystemSettings) Active(context.Context) (*portal.System, error) {
	if *f.settings.Active == manual.Owner {
		return &portal.System{Owner: manual.Owner, Name: manual.Name, Ready: true}, nil
	}
	return &portal.System{Name: "Example Requests", Problem: "Add a server first."}, nil
}

func (f *fakeRequestSystemSettings) ImportAndChoose(ctx context.Context, owner requestsystem.Owner, share bool, expected int64) (*portal.Settings, error) {
	return nil, &portal.ImportProblem{Message: "Cannot map the saved settings."}
}

func (f *fakeRequestSystemSettings) Update(_ context.Context, active *requestsystem.Owner, share bool, expected int64) (*portal.Settings, error) {
	if f.err != nil {
		return nil, f.err
	}
	if f.overtaken {
		f.settings.Revision++
	}
	if expected != f.settings.Revision {
		return nil, portal.ErrStaleSettings
	}
	if active == nil {
		active = &manual.Owner
	}
	f.settings = portal.Settings{Active: active, ShareEmail: share, Revision: expected + 1}
	return f.Settings(context.Background())
}

var requestViewer = with(bearer(memberToken), "X-Profile-Id", "p-owner")

const (
	requestActionPath  = Prefix + "/request-system/actions"
	requestCreateBody  = `{"submission_id":"sub-00000001","action_id":"create","kind":"create","media_type":"movie","tmdb_id":550,"values":{"version":"hd"}}`
	requestPreviewBody = `{"action_id":"create","kind":"create","media_type":"movie","tmdb_id":550,"preview":true}`
	requestSystemPath  = Prefix + "/admin/request-system"
)

func requestSystemHandler() (http.Handler, *fakeRequestSystem, *fakeRequestSystemSettings) {
	deps, system, settings := fixtureDeps(), &fakeRequestSystem{}, fixtureRequestSystemSettings()
	deps.RequestSystem, deps.RequestSystemSettings = system, settings
	return NewHandler(deps), system, settings
}

// A title that is no movie or series is named by the IDs it was found with, and
// never by half of what its type needs.
func TestRequestSystemNamesOtherTypes(t *testing.T) {
	h, system, _ := requestSystemHandler()
	path := Prefix + "/request-system/search?media_type=audiobook&query=example"
	var page struct {
		Items []RequestSystemMatch
		Page  PageInfo
	}
	rec := do(t, h, http.MethodGet, path, "", requestViewer)
	if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("search = %d %s", rec.Code, rec.Body)
	}
	if found := page.Items[0]; found.TMDBID != 0 || found.ExternalIDs["asin"] == "" || found.Creator != "Example Author" || !found.Requestable {
		t.Fatalf("found %+v", found)
	}
	if rec = do(t, h, http.MethodGet, path+"&cursor="+page.Page.NextCursor, "", requestViewer); rec.Code != http.StatusOK || system.searched[2] != "page-2" {
		t.Fatalf("the next page = %d, asked %v", rec.Code, system.searched)
	}
	requireProblem(t, do(t, h, http.MethodGet, strings.Replace(path, "example", "other", 1)+"&cursor="+page.Page.NextCursor, "", requestViewer), TypeInvalidCursor)

	create := func(title string) string {
		return `{"submission_id":"sub-00000001","action_id":"create","kind":"create",` + title + `}`
	}
	if rec = do(t, h, http.MethodPost, requestActionPath, create(`"media_type":"audiobook","external_ids":{"asin":"B000000001"}`), requestViewer); rec.Code != http.StatusOK || system.got.ExternalIDs["asin"] == "" {
		t.Fatalf("create = %d %s", rec.Code, rec.Body)
	}
	for _, bad := range []string{
		`"media_type":"audiobook","tmdb_id":5`, `"media_type":"audiobook","external_ids":{"asin":""}`, `"media_type":"movie","external_ids":{"tmdb":"5"}`,
		`"media_type":"a:b","external_ids":{"asin":"1"}`,
	} {
		requireProblem(t, do(t, h, http.MethodPost, requestActionPath, create(bad), requestViewer), TypeValidationFailed)
		requireProblem(t, do(t, h, http.MethodPost, Prefix+"/request-system/titles", `{"titles":[{`+bad+`}]}`, requestViewer), TypeValidationFailed)
	}
}

// The first submission of an attempt carries exactly what the person chose, and
// an attempt that can change something has an id.
func TestRequestActionsCarryTheChoice(t *testing.T) {
	h, system, _ := requestSystemHandler()
	body := `{"submission_id":"sub-00000002","action_id":"create","kind":"create","media_type":"series","tmdb_id":1396,"seasons":[1,3],"values":{"version":"uhd","notify":true},"interactive":false,"vocabulary":9}`
	rec := do(t, h, http.MethodPost, requestActionPath, body, with(requestViewer, "Accept-Language", "de-AT, en;q=0.5"))
	if rec.Code != http.StatusOK {
		t.Fatalf("create = %d %s", rec.Code, rec.Body)
	}
	got := system.got
	if got.SubmissionID != "sub-00000002" || got.TMDBID != 1396 || !slices.Equal(got.Seasons, []int32{1, 3}) || got.Interactive || got.Preview ||
		got.Values.AsMap()["version"] != "uhd" || got.Values.AsMap()["notify"] != true || got.Kind != pluginv1.RequestActionKind_REQUEST_ACTION_KIND_CREATE {
		t.Fatalf("the plugin was asked %+v", got)
	}
	if system.viewer.Locale != "de-AT" || system.viewer.Vocabulary != requestSystemVocabulary || system.viewer.ProfileID != "p-owner" {
		t.Fatalf("the viewer was %+v", system.viewer)
	}

	system.got = portal.Action{}
	for name, bad := range map[string]string{
		"no submission id":  `{"action_id":"create","kind":"create","media_type":"movie","tmdb_id":550}`,
		"no title":          `{"submission_id":"sub-00000003","action_id":"create","kind":"create","media_type":"movie"}`,
		"no record":         `{"submission_id":"sub-00000004","action_id":"approve","kind":"approve"}`,
		"impossible season": `{"submission_id":"sub-00000005","action_id":"create","kind":"create","media_type":"series","tmdb_id":1396,"seasons":[-1]}`,
	} {
		t.Run(name, func(t *testing.T) {
			requireProblem(t, do(t, h, http.MethodPost, requestActionPath, bad, requestViewer), TypeValidationFailed)
		})
	}
	if system.got.ID != "" {
		t.Fatalf("an unusable request reached the plugin: %+v", system.got)
	}
}

// A season card can outlive a change to the series match. Neither the
// preview nor the submission should send a stale selection to the plugin.
func TestRequestActionRechecksCatalogSeason(t *testing.T) {
	h, system, _ := requestSystemHandler()
	body := `{"submission_id":"sub-00000011","action_id":"create","kind":"create","media_type":"series","tmdb_id":900000041,"catalog_season_id":"series:signal-harbor-S01","seasons":[1]}`
	stale := strings.Replace(body, "S01", "S02", 1)
	requireProblem(t, do(t, h, http.MethodPost, requestActionPath, stale, requestViewer), TypeConflict)
	requireProblem(t, do(t, h, http.MethodPost, requestActionPath, strings.Replace(stale, `"submission_id":"sub-00000011"`, `"preview":true`, 1), requestViewer), TypeConflict)
	if system.got.ID != "" {
		t.Fatal("stale season reached the plugin")
	}
	if got := do(t, h, http.MethodPost, requestActionPath, body, requestViewer); got.Code != http.StatusOK || !slices.Equal(system.got.Seasons, []int32{1}) {
		t.Fatal(got.Code, got.Body.String())
	}
}

// Every answer a plugin can give reaches the client as the word it switches on.
func TestRequestActionResults(t *testing.T) {
	h, system, _ := requestSystemHandler()
	for want, response := range map[string]*pluginv1.RequestActionResponse{
		"invalid": {Result: &pluginv1.RequestActionResponse_Invalid{Invalid: &pluginv1.RequestInvalid{FieldErrors: map[string]string{"version": "Choose one."}}}},
		"refused": {Result: &pluginv1.RequestActionResponse_Refused{Refused: &pluginv1.RequestRefused{Code: "limit_reached", Message: "You reached your limit."}}},
		"stale":   {Result: &pluginv1.RequestActionResponse_Stale{Stale: &pluginv1.RequestStale{RecordId: "rec-1"}}},
	} {
		system.response = response
		rec := do(t, h, http.MethodPost, requestActionPath, requestCreateBody, requestViewer)
		var got RequestSystemActionResult
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || rec.Code != http.StatusOK || got.Result != want {
			t.Fatalf("%s = %d %s", want, rec.Code, rec.Body)
		}
		if want == "refused" && (got.Code != "limit_reached" || got.Message == "") || want == "invalid" && got.FieldErrors["version"] == "" || want == "stale" && got.RecordID != "rec-1" {
			t.Fatalf("%s lost its details: %s", want, rec.Body)
		}
	}
}

func TestRequestSystemProblems(t *testing.T) {
	h, system, _ := requestSystemHandler()
	for _, c := range []struct {
		name string
		err  error
		want ProblemType
	}{
		{"nobody runs requests", portal.ErrInactive, TypeCapabilityDisabled},
		{"the plugin is not set up", portal.ErrNotReady, TypeCapabilityNotConfigured},
		{"not allowed", portal.ErrForbidden, TypePermissionDenied},
		{"attempt id used for something else", requestsystem.ErrKeyReused, TypeConflict},
		{"still running", requestsystem.ErrActionRunning, TypeConflict},
		{"the plugin failed", requestsystem.ErrPluginFailed, TypeDependencyUnavailable},
		{"a value the form refused", &portal.InvalidError{Fields: map[string]string{"version": "Unknown choice."}}, TypeValidationFailed},
	} {
		t.Run(c.name, func(t *testing.T) {
			system.err = c.err
			rec := do(t, h, http.MethodPost, requestActionPath, requestCreateBody, requestViewer)
			requireProblem(t, rec, c.want)
			if c.want == TypeValidationFailed && !strings.Contains(rec.Body.String(), "body.values.version") {
				t.Fatalf("the refusal names no field: %s", rec.Body)
			}
		})
	}
	system.err = nil
	requireProblem(t, do(t, h, http.MethodGet, Prefix+"/request-system/requests/other", "", requestViewer), TypeNotFound)
}

// A page's cursor continues the list it came from and no other.
func TestRequestSystemListContinues(t *testing.T) {
	h, system, _ := requestSystemHandler()
	system.next = &requestsystem.Cursor{CreatedAt: time.Date(2026, 3, 4, 5, 6, 7, 123000, time.UTC), ID: "rec-1"}
	var page struct {
		Page struct {
			NextCursor string `json:"next_cursor"`
			HasMore    bool   `json:"has_more"`
		} `json:"page"`
	}
	path := Prefix + "/request-system/requests?view=mine"
	if err := json.Unmarshal(do(t, h, http.MethodGet, path, "", requestViewer).Body.Bytes(), &page); err != nil || !page.Page.HasMore {
		t.Fatalf("first page = %+v, %v", page, err)
	}
	if rec := do(t, h, http.MethodGet, path+"&cursor="+page.Page.NextCursor, "", requestViewer); rec.Code != http.StatusOK {
		t.Fatalf("second page = %d %s", rec.Code, rec.Body)
	}
	if system.after == nil || !system.after.CreatedAt.Equal(system.next.CreatedAt) || system.after.ID != "rec-1" {
		t.Fatalf("continued after %+v", system.after)
	}
	if rec := do(t, h, http.MethodGet, Prefix+"/request-system/requests?view=all&cursor="+page.Page.NextCursor, "", requestViewer); rec.Code < 400 {
		t.Fatal("a cursor from one list was accepted by another")
	}
}

// Choosing a request system is guarded, and a plugin that does not answer
// leaves the current one running.
func TestRequestSystemChoiceIsGuarded(t *testing.T) {
	h, _, settings := requestSystemHandler()
	body := `{"active":null,"share_requester_email":false}`
	requireProblem(t, do(t, h, http.MethodPut, requestSystemPath, body, actingRequestAdmin), TypePreconditionRequired)
	requireProblem(t, do(t, h, http.MethodPut, requestSystemPath, body, requestViewer), TypePermissionDenied)
	tag := do(t, h, http.MethodGet, requestSystemPath, "", actingRequestAdmin).Header().Get("ETag")
	guarded := with(actingRequestAdmin, "If-Match", tag)

	importing := `{"active":{"plugin_id":"next","capability_id":"requests"},"share_requester_email":false,"import_existing":true}`
	refused := do(t, h, http.MethodPut, requestSystemPath, importing, guarded)
	requireProblem(t, refused, TypeValidationFailed)
	if !strings.Contains(refused.Body.String(), "Cannot map the saved settings.") || settings.settings.Revision != 5 {
		t.Fatal("a refused import must explain why and keep the original choice")
	}

	settings.err = portal.ErrUnavailable
	requireProblem(t, do(t, h, http.MethodPut, requestSystemPath, body, guarded), TypeDependencyUnavailable)
	settings.err, settings.overtaken = nil, true
	overtaken := do(t, h, http.MethodPut, requestSystemPath, body, guarded)
	requireProblem(t, overtaken, TypePreconditionFailed)
	if settings.overtaken = false; settings.settings.Active == nil {
		t.Fatal("a refused change was kept")
	}
	latest := do(t, h, http.MethodGet, requestSystemPath, "", actingRequestAdmin).Header().Get("ETag")
	if got := overtaken.Header().Get("ETag"); got != latest || got == tag {
		t.Fatalf("a change that came too late got the tag %q, want %q", got, latest)
	}
	tag, guarded = latest, with(actingRequestAdmin, "If-Match", latest)
	saved := do(t, h, http.MethodPut, requestSystemPath, body, guarded)
	if saved.Code != http.StatusOK || *settings.settings.Active != manual.Owner || saved.Header().Get("ETag") == tag {
		t.Fatalf("save = %d %s", saved.Code, saved.Body)
	}
	requireProblem(t, do(t, h, http.MethodPut, requestSystemPath, body, guarded), TypePreconditionFailed)
}

func requestSystemFixtureCases() []fixtureCase {
	inactive := func(_ *testing.T, deps *Dependencies) { deps.RequestSystem = &fakeRequestSystem{inactive: true} }
	refused := func(_ *testing.T, deps *Dependencies) {
		deps.RequestSystem = &fakeRequestSystem{response: &pluginv1.RequestActionResponse{Result: &pluginv1.RequestActionResponse_Refused{
			Refused: &pluginv1.RequestRefused{Code: "already_requested", Message: "Someone already requested this."},
		}}}
	}
	cases := []fixtureCase{
		{name: "request_system_status_ok", operationID: opGetRequestSystemStatus, scenario: "A plugin runs requests here, and the viewer may approve movies.",
			path: Prefix + "/request-system/status", schema: "RequestSystemStatus"},
		{name: "request_system_status_inactive", operationID: opGetRequestSystemStatus, scenario: "No request plugin is available.",
			path: Prefix + "/request-system/status", schema: "RequestSystemStatus", deps: inactive},
		{name: "request_system_search_ok", operationID: opSearchRequestSystem, scenario: "A title of a type Silo does not look up, as the request system found it.",
			path: Prefix + "/request-system/search?media_type=audiobook&query=example", schema: "CollectionRequestSystemMatch"},
		{name: "request_system_titles_ok", operationID: opQueryRequestSystemTitles, scenario: "The states of a page of titles, one of them requested.",
			method: http.MethodPost, status: http.StatusOK, path: Prefix + "/request-system/titles",
			body: `{"titles":[{"media_type":"series","tmdb_id":1396},{"media_type":"movie","tmdb_id":550}]}`, schema: "CollectionRequestSystemTitle"},
		{name: "request_system_list_ok", operationID: opListRequestSystemRecords, scenario: "The household's requests, newest first.",
			path: Prefix + "/request-system/requests", schema: "CollectionRequestSystemRecord"},
		{name: "request_system_record_ok", operationID: opGetRequestSystemRecord, scenario: "A series request with one season delivered and one on its way.",
			path: Prefix + "/request-system/requests/rec-1", schema: "RequestSystemRecord"},
		{name: "request_system_action_form", operationID: opPerformRequestAction, scenario: "A preview asks which version to request; the viewer's permissions rule out 4K.",
			method: http.MethodPost, status: http.StatusOK, path: requestActionPath, body: requestPreviewBody, schema: "RequestSystemActionResult"},
		{name: "request_system_action_done", operationID: opPerformRequestAction, scenario: "The form's values make the request.",
			method: http.MethodPost, status: http.StatusOK, path: requestActionPath, body: requestCreateBody, schema: "RequestSystemActionResult"},
		{name: "request_system_action_refused", operationID: opPerformRequestAction, scenario: "The request system says no, with a code and a message for the person.",
			method: http.MethodPost, status: http.StatusOK, path: requestActionPath, body: requestCreateBody, schema: "RequestSystemActionResult", deps: refused},
		{name: "request_system_action_inactive", operationID: opPerformRequestAction, scenario: "No plugin runs requests on this server.",
			method: http.MethodPost, status: http.StatusConflict, path: requestActionPath, body: requestCreateBody, schema: "Problem", deps: inactive},
		{name: "admin_request_system_ok", operationID: "getAdminRequestSystem", scenario: "The chosen plugin still needs a server, and it can match people by email address.",
			path: requestSystemPath, headers: actingRequestAdmin, schema: "AdminRequestSystem", assertHeaders: []string{"ETag"}},
		{name: "admin_request_system_precondition_required", operationID: "updateAdminRequestSystem", scenario: "A change that does not name the version it replaces.",
			method: http.MethodPut, status: http.StatusPreconditionRequired, path: requestSystemPath, headers: actingRequestAdmin,
			body: `{"active":null,"share_requester_email":false}`, schema: "Problem"},
	}
	for _, c := range requestRuleFixtureCases() {
		c.headers = actingRequestAdmin
		cases = append(cases, c)
	}
	for i := range cases {
		c := &cases[i]
		if c.method == "" {
			c.method, c.status = http.MethodGet, http.StatusOK
		}
		if c.headers == nil {
			c.headers = requestViewer
		}
		c.schema = "#/components/schemas/" + c.schema
		c.assertHeaders = append([]string{"Content-Type", "Cache-Control"}, c.assertHeaders...)
	}
	return cases
}
