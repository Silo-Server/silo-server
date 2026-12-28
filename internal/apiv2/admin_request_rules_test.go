package apiv2

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"

	"google.golang.org/protobuf/types/known/structpb"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/plugins"
	mediarequests "github.com/Silo-Server/silo-server/internal/requests"
	"github.com/Silo-Server/silo-server/internal/requests/conditions"
	"github.com/Silo-Server/silo-server/internal/requestsystem/portal"
	"github.com/Silo-Server/silo-server/internal/requestsystem/rules"
)

const requestRulesPath = Prefix + "/admin/request-system/rules"

// fakeRequestRules has one rule, which sends anime to a server of its own.
type fakeRequestRules struct {
	rule      rules.Rule
	err       error
	overtaken bool
	ordered   []string
	requester int
}

func fixtureRequestRules() *fakeRequestRules {
	return &fakeRequestRules{rule: rules.Rule{
		ID: "501", MediaType: "series", Name: "Anime", Enabled: true, Conditions: conditions.Conditions{Anime: new(true)},
		Values: map[string]any{"server": "anime", "tags": []any{"3"}}, Revision: 7,
	}}
}

func (f *fakeRequestRules) List(context.Context, string) (*portal.RuleList, error) {
	if f.rule.ID == "" {
		return &portal.RuleList{}, f.err
	}
	return &portal.RuleList{Supported: true, Described: true,
		MediaTypes: []portal.RuleMediaType{{MediaType: "series", Conditions: conditions.Kinds("series"), Requestable: true}, {MediaType: "audiobook", Name: "Audiobooks", Conditions: conditions.Kinds("audiobook"), Requestable: true}},
		Rules:      []portal.DescribedRule{{Rule: f.rule, Summary: "Anime Sonarr, no 4K"}},
	}, f.err
}

func (f *fakeRequestRules) Get(_ context.Context, id string) (*rules.Rule, error) {
	if id != f.rule.ID {
		return nil, rules.ErrNotFound
	}
	out := f.rule
	return &out, nil
}

func (f *fakeRequestRules) Create(_ context.Context, rule rules.Rule, _ string) (*rules.Rule, error) {
	rule.ID, rule.Revision = "502", 8
	return &rule, f.err
}

func (f *fakeRequestRules) change(expected int64) error {
	if f.overtaken {
		f.rule.Revision++
	}
	if f.err == nil && expected != rules.AnyRevision && expected != f.rule.Revision {
		return rules.ErrStale
	}
	return f.err
}

func (f *fakeRequestRules) Update(_ context.Context, rule rules.Rule, expected int64, _ string) (*rules.Rule, error) {
	if err := f.change(expected); err != nil {
		return nil, err
	}
	rule.MediaType, rule.Revision = f.rule.MediaType, f.rule.Revision+1
	f.rule = rule
	return &rule, nil
}

func (f *fakeRequestRules) Delete(_ context.Context, _ string, expected int64) error {
	return f.change(expected)
}

func (f *fakeRequestRules) Reorder(_ context.Context, _ string, ids []string) error {
	f.ordered = ids
	return f.err
}

func (f *fakeRequestRules) Form(_ context.Context, _ string, values map[string]any, _ string) (*pluginv1.RequestRuleFormResponse, error) {
	out := &pluginv1.RequestRuleFormResponse{Form: &pluginv1.RequestForm{Fields: []*pluginv1.RequestField{{
		Id: "server", Type: "select", Label: "Server", Reloads: true, DefaultValue: structpb.NewStringValue("later"),
		Options: []*pluginv1.RequestFieldOption{{Value: "later", Label: "Leave to later rules"}, {Value: "anime", Label: "Anime Sonarr"}},
	}}}}
	if values["server"] == "gone" {
		out.FieldErrors = map[string]string{"server": "This server was removed."}
	}
	return out, f.err
}

func (f *fakeRequestRules) Preview(_ context.Context, _ *pluginv1.RequestTitle, requester int, _ string) (*portal.RulePreview, error) {
	f.requester = requester
	return &portal.RulePreview{
		Facts: conditions.Facts{Year: 2008, OriginalLanguage: "ja", OriginCountries: []string{"JP"}, ContentRating: new("TV-14"), SeriesStatus: new("ended")},
		Rules: []portal.PreviewedRule{{Rule: f.rule, Unmet: []string{"anime"}}}, Described: true,
		Outcomes: []*pluginv1.RequestRuleOutcome{{Label: "Standard", Detail: "Sonarr"}},
	}, f.err
}

func requestRulesHandler() (http.Handler, *fakeRequestRules) {
	deps, svc := fixtureDeps(), fixtureRequestRules()
	deps.RequestRules = svc
	return NewHandler(deps), svc
}

const requestRuleBody = `{"media_type":"series","name":"Anime","enabled":true,"conditions":{"anime":true},"values":{"server":"anime"}}`

// Changing a rule names the version it replaces, and one that lost to another
// change says which version to go on from.
func TestRequestRulesAreGuarded(t *testing.T) {
	h, svc := requestRulesHandler()
	path := requestRulesPath + "/501"
	for _, method := range []string{http.MethodPut, http.MethodDelete} {
		body := ""
		if method == http.MethodPut {
			body = requestRuleBody
		}
		requireProblem(t, do(t, h, method, path, body, actingRequestAdmin), TypePreconditionRequired)
		requireProblem(t, do(t, h, method, path, body, requestViewer), TypePermissionDenied)
		tag := do(t, h, http.MethodGet, path, "", actingRequestAdmin).Header().Get("ETag")
		svc.overtaken = true
		overtaken := do(t, h, method, path, body, with(actingRequestAdmin, "If-Match", tag))
		svc.overtaken = false
		requireProblem(t, overtaken, TypePreconditionFailed)
		latest := do(t, h, http.MethodGet, path, "", actingRequestAdmin).Header().Get("ETag")
		if got := overtaken.Header().Get("ETag"); got != latest || got == tag {
			t.Errorf("%s that came too late got the tag %q, want %q", method, got, latest)
		}
		if rec := do(t, h, method, path, body, with(actingRequestAdmin, "If-Match", latest)); rec.Code >= 300 {
			t.Errorf("%s = %d %s", method, rec.Code, rec.Body)
		}
	}
	requireProblem(t, do(t, h, http.MethodGet, requestRulesPath+"/other", "", actingRequestAdmin), TypeNotFound)
}

func TestRequestRuleProblems(t *testing.T) {
	h, svc := requestRulesHandler()
	for name, c := range map[string]struct {
		err    error
		want   ProblemType
		detail string
	}{
		"a setting the plugin refused": {&mediarequests.ValidationError{FieldErrors: map[string]string{"values.server": "Marked 4K."}}, TypeValidationFailed, `"body.values.server"`},
		"too many":                     {rules.ErrTooMany, TypeValidationFailed, "Delete one"},
		"no rules here":                {portal.ErrNoRules, TypeCapabilityUnsupported, ""},
		"no active plugin":             {portal.ErrInactive, TypeCapabilityDisabled, ""},
		"plugin is down":               {portal.ErrUnavailable, TypeDependencyUnavailable, ""},
	} {
		svc.err = c.err
		rec := do(t, h, http.MethodPost, requestRulesPath, requestRuleBody, actingRequestAdmin)
		requireProblem(t, rec, c.want)
		if !strings.Contains(rec.Body.String(), c.detail) {
			t.Errorf("%s: %s", name, rec.Body)
		}
	}
	svc.err = rules.ErrOrder
	order := `{"media_type":"series","ids":["501"]}`
	requireProblem(t, do(t, h, http.MethodPost, requestRulesPath+"/order", order, actingRequestAdmin), TypeValidationFailed)
	svc.err = nil
	if rec := do(t, h, http.MethodPost, requestRulesPath+"/order", order, actingRequestAdmin); rec.Code != http.StatusNoContent || !slices.Equal(svc.ordered, []string{"501"}) {
		t.Errorf("order = %d, %v", rec.Code, svc.ordered)
	}
	preview := requestRulesPath + "/preview"
	if rec := do(t, h, http.MethodPost, preview, `{"media_type":"series","tmdb_id":1396,"requester_user_id":"12"}`, actingRequestAdmin); rec.Code != http.StatusOK || svc.requester != 12 {
		t.Errorf("preview = %d for %d", rec.Code, svc.requester)
	}
	requireProblem(t, do(t, h, http.MethodPost, preview, `{"media_type":"series"}`, actingRequestAdmin), TypeValidationFailed)
}

// fakeConfigEntries keeps the entries of a repeatable schema.
type fakeConfigEntries struct {
	AdminPluginConfigurationService
	removed string
	err     error
}

func (f *fakeConfigEntries) AddAdminPluginConfigEntry(_ context.Context, _ int, schemaKey string, _ map[string]any) (string, error) {
	return schemaKey + "/k3v9x2m4q7ab", f.err
}

func (f *fakeConfigEntries) RemoveAdminPluginConfigEntry(_ context.Context, _ int, key string) error {
	f.removed = key
	return f.err
}

func (f *fakeConfigEntries) SetAdminPluginConfig(context.Context, int, handlers.PluginConfigInput) error {
	return errors.New("not used")
}

func TestPluginConfigEntries(t *testing.T) {
	deps, entries := fixtureDeps(), &fakeConfigEntries{}
	deps.AdminPluginConfiguration = entries
	h := NewHandler(deps)
	const path = Prefix + "/admin/plugins/installations/12/config/entries"
	add := func() string {
		rec := do(t, h, http.MethodPost, path, `{"schema_key":"server","value":{"name":"Anime"}}`, actingRequestAdmin)
		return rec.Body.String()
	}
	if got := add(); !strings.Contains(got, `"key":"server/k3v9x2m4q7ab"`) {
		t.Errorf("add = %s", got)
	}
	if rec := do(t, h, http.MethodDelete, path+"/server/k3v9x2m4q7ab", "", actingRequestAdmin); rec.Code != http.StatusNoContent || entries.removed != "server/k3v9x2m4q7ab" {
		t.Errorf("remove = %d, %q", rec.Code, entries.removed)
	}
	entries.err = &plugins.ConnectionTestError{Message: "Check the marked settings.", Fields: map[string]string{"url": "No answer."}}
	if got := add(); !strings.Contains(got, `"body.value.url"`) {
		t.Errorf("a refused entry = %s", got)
	}
	entries.err = plugins.ErrConfigEntryNotFound
	requireProblem(t, do(t, h, http.MethodDelete, path+"/server/gone", "", actingRequestAdmin), TypeNotFound)
}

func requestRuleFixtureCases() []fixtureCase {
	return []fixtureCase{
		{name: "request_rules_ok", operationID: "listRequestRules", scenario: "The rules of the active request plugin, and what rules can be made for.",
			path: requestRulesPath, schema: "AdminRequestRuleList"},
		{name: "request_rule_ok", operationID: "getRequestRule", scenario: "One rule, with the tag an edit sends back.",
			path: requestRulesPath + "/501", schema: "AdminRequestRule", assertHeaders: []string{"ETag"}},
		{name: "request_rule_form", operationID: "getRequestRuleForm", scenario: "What a rule can set, with a server that was removed since.",
			method: http.MethodPost, status: http.StatusOK, path: requestRulesPath + "/form", body: `{"media_type":"series","values":{"server":"gone"}}`, schema: "AdminRequestRuleForm"},
		{name: "request_rules_preview", operationID: "previewRequestRules", scenario: "A title no rule applies to goes where the plugin sends everything else.",
			method: http.MethodPost, status: http.StatusOK, path: requestRulesPath + "/preview", body: `{"media_type":"series","tmdb_id":1396}`, schema: "AdminRequestRulePreview"},
	}
}
