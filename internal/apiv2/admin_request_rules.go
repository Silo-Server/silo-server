package apiv2

import (
	"context"
	"errors"
	"net/http"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"

	"github.com/Silo-Server/silo-server/internal/requests/conditions"
	"github.com/Silo-Server/silo-server/internal/requestsystem/portal"
	"github.com/Silo-Server/silo-server/internal/requestsystem/rules"
)

// The rules an administrator makes for the plugin that runs requests
// (docs/architecture/request-systems.md, "Rules"). Silo owns the list and the
// matching; what a rule sets is a form of the plugin's.

// RequestRulesService is the slice of *portal.RuleAdmin the operations use.
type RequestRulesService interface {
	List(ctx context.Context, locale string) (*portal.RuleList, error)
	Get(ctx context.Context, id string) (*rules.Rule, error)
	Create(ctx context.Context, rule rules.Rule, locale string) (*rules.Rule, error)
	Update(ctx context.Context, rule rules.Rule, expected int64, locale string) (*rules.Rule, error)
	Delete(ctx context.Context, id string, expected int64) error
	Reorder(ctx context.Context, mediaType string, ids []string) error
	Form(ctx context.Context, mediaType string, values map[string]any, locale string) (*pluginv1.RequestRuleFormResponse, error)
	Preview(ctx context.Context, title *pluginv1.RequestTitle, requester int, locale string) (*portal.RulePreview, error)
}

// AdminRequestRuleMediaType is a kind of title rules can be made for, or that
// still has some.
type AdminRequestRuleMediaType struct {
	MediaType  string   `json:"media_type" example:"movie"`
	Name       string   `json:"name,omitempty" doc:"What the request system calls it, as a heading; absent for movie and series"`
	Conditions []string `json:"conditions" doc:"Kinds of condition its rules can have: anime, genre, language, country, year, status, rating, network, studio, requester, keyword"`

	Requestable bool `json:"requestable" doc:"False when the request system takes no requests of this type now. Its rules are kept, and can be turned on or off, reordered and deleted, but what they set cannot be changed"`
}

// AdminRequestRule is one rule.
type AdminRequestRule struct {
	ID         ID                          `json:"id"`
	MediaType  string                      `json:"media_type" example:"movie"`
	Name       string                      `json:"name" example:"Anime"`
	Enabled    bool                        `json:"enabled"`
	Conditions AdminRequestRouteConditions `json:"conditions"`
	Values     map[string]any              `json:"values" doc:"What the rule sets, by the field IDs of getRequestRuleForm"`
}

// AdminRequestRuleListing is a rule with what the plugin says it does.
type AdminRequestRuleListing struct {
	AdminRequestRule
	Summary string `json:"summary,omitempty" doc:"What the rule does, in the request system's words" example:"Anime Sonarr, no 4K"`
	Problem string `json:"problem,omitempty" doc:"Why the rule cannot be followed, such as a server that was removed"`
}

type AdminRequestRuleList struct {
	Supported  bool                        `json:"supported" doc:"Whether the active plugin supports rules. Other rule operations return 501 for plugins without rule support."`
	Described  bool                        `json:"described" doc:"False when the request system did not say what its rules do: summary and problem are missing"`
	MediaTypes []AdminRequestRuleMediaType `json:"media_types"`
	Rules      []AdminRequestRuleListing   `json:"rules" doc:"By media type, each in the order the request system gets them. It decides how they combine; usually the first rule that sets something wins"`
}

type AdminRequestRuleListInput struct {
	Language string `header:"Accept-Language" doc:"Language for the plugin's own texts"`
}
type AdminRequestRuleListOutput struct{ Body AdminRequestRuleList }

type AdminRequestRuleIDInput struct {
	ID ID `path:"id" maxLength:"64"`
}
type AdminRequestRuleOutput struct {
	ETag string `header:"ETag"`
	Body AdminRequestRule
}

// AdminRequestRuleBody is what an administrator edits of a rule.
type AdminRequestRuleBody struct {
	MediaType  string                      `json:"media_type,omitempty" pattern:"^[a-z0-9._-]{1,64}$" doc:"Required on create; ignored on update"`
	Name       string                      `json:"name" maxLength:"100"`
	Enabled    bool                        `json:"enabled"`
	Conditions AdminRequestRouteConditions `json:"conditions" doc:"At least one. A media type other than movie and series only takes the year, rating and requester ones"`
	Values     map[string]any              `json:"values" doc:"What the rule sets, by the field IDs of getRequestRuleForm. An empty string, an empty list and null set nothing"`
}
type AdminRequestRuleCreateInput struct {
	AdminRequestRuleListInput
	Body AdminRequestRuleBody
}
type AdminRequestRuleCreateOutput struct {
	Location string `header:"Location"`
	ETag     string `header:"ETag"`
	Body     AdminRequestRule
}
type AdminRequestRuleUpdateInput struct {
	AdminRequestRuleIDInput
	AdminRequestRuleListInput
	IfMatch     string `header:"If-Match"`
	IfNoneMatch string `header:"If-None-Match"`
	Body        AdminRequestRuleBody
}
type AdminRequestRuleDeleteInput struct {
	AdminRequestRuleIDInput
	IfMatch     string `header:"If-Match"`
	IfNoneMatch string `header:"If-None-Match"`
}
type AdminRequestRuleOrderInput struct {
	Body struct {
		MediaType string `json:"media_type" pattern:"^[a-z0-9._-]{1,64}$"`
		IDs       []ID   `json:"ids" maxItems:"100" doc:"Every rule of the media type, in the new order"`
	}
}

type AdminRequestRuleFormInput struct {
	AdminRequestRuleListInput
	Body struct {
		MediaType string         `json:"media_type" pattern:"^[a-z0-9._-]{1,64}$" example:"movie"`
		Values    map[string]any `json:"values,omitempty" doc:"The values so far"`
	}
}
type AdminRequestRuleForm struct {
	Form        RequestSystemForm `json:"form" doc:"What a rule can set. Ask again when a field with reloads changes. Ignore its title and submit_label"`
	FieldErrors map[string]string `json:"field_errors,omitempty" doc:"What is wrong with the values so far, by field ID"`
}
type AdminRequestRuleFormOutput struct{ Body AdminRequestRuleForm }

type AdminRequestRulePreviewInput struct {
	AdminRequestRuleListInput
	Body struct {
		RequestSystemTitleRef
		RequesterUserID *ID `json:"requester_user_id,omitempty" doc:"As this account's request; without it, rules for certain accounts do not match"`
	}
}

// AdminRequestRuleMatch is what a rule makes of the title.
type AdminRequestRuleMatch struct {
	RuleID  ID       `json:"rule_id"`
	Name    string   `json:"name"`
	Enabled bool     `json:"enabled"`
	Unmet   []string `json:"unmet_conditions" doc:"The conditions the title fails, by field name (e.g. genre_ids). An enabled rule with none applies"`
}

// AdminRequestRuleOutcome is part of what a request would get.
type AdminRequestRuleOutcome struct {
	Label  string `json:"label" example:"Standard"`
	Detail string `json:"detail" example:"Anime Sonarr, folder /anime"`
	RuleID ID     `json:"rule_id,omitempty" doc:"The rule that decided it"`
}
type AdminRequestRulePreview struct {
	Facts     AdminRequestRouteFacts    `json:"facts" doc:"What the rules matched on. Of a media type other than movie and series, only the year and rating are known"`
	Rules     []AdminRequestRuleMatch   `json:"rules" doc:"Every rule of the media type, in order"`
	Described bool                      `json:"described" doc:"False when the request system did not say what would happen: outcomes is empty"`
	Outcomes  []AdminRequestRuleOutcome `json:"outcomes" doc:"What a request for the title would get, in the request system's words"`
}
type AdminRequestRulePreviewOutput struct{ Body AdminRequestRulePreview }

func registerAdminRequestRules(reg *Registry) {
	const path = "/admin/request-system/rules"
	op := func(method, suffix, id, summary string, guard bool) Operation {
		o := Operation{Operation: humaOp(method, Prefix+path+suffix, id, "admin", summary), Class: ClassActingAdmin, DemoRestricted: isMutatingMethod(method), ServiceBacked: true, Guarded: guard}
		o.Errors = []int{http.StatusConflict}
		if suffix == "/{id}" {
			o.Errors = append(o.Errors, http.StatusNotFound)
		}
		if method != http.MethodGet {
			o.RetrySafety = RetrySafetyNonRetryable
		}
		return o
	}
	// ask is an operation that only reads.
	ask := func(suffix, id, summary string) Operation {
		o := op(http.MethodPost, suffix, id, summary, false)
		o.RetrySafety, o.DemoRestricted = RetrySafetyNaturalIdempotent, false
		return o
	}
	// Keep the existing search URL for the rule editor.
	Register(reg, Operation{Operation: humaOp(http.MethodGet, Prefix+"/admin/request-routes/titles", "searchRequestRouteTitles", "admin", "Search TMDB for titles to test request rules. Works when requests are turned off."), Class: ClassActingAdmin, ServiceBacked: true}, reg.searchAdminRequestRouteTitles)
	Register(reg, op(http.MethodGet, "", "listRequestRules", "List the rules of the plugin that runs requests, in order per media type.", false), reg.listRequestRules)
	Register(reg, op(http.MethodGet, "/{id}", "getRequestRule", "Get one request rule.", false), reg.getRequestRule)
	create := op(http.MethodPost, "", "createRequestRule", "Add a request rule after the media type's others. The plugin checks what it sets first.", false)
	create.DefaultStatus = http.StatusCreated
	Register(reg, create, reg.createRequestRule)
	Register(reg, op(http.MethodPut, "/{id}", "updateRequestRule", "Replace a request rule. The plugin checks what it sets first.", true), reg.updateRequestRule)
	del := op(http.MethodDelete, "/{id}", "deleteRequestRule", "Delete a request rule.", true)
	del.DefaultStatus = http.StatusNoContent
	Register(reg, del, reg.deleteRequestRule)
	order := op(http.MethodPost, "/order", "reorderRequestRules", "Set the order of a media type's request rules.", false)
	order.DefaultStatus = http.StatusNoContent
	Register(reg, order, reg.reorderRequestRules)
	Register(reg, ask("/form", "getRequestRuleForm", "Get what a request rule can set, for the values so far. Changes nothing."), reg.getRequestRuleForm)
	Register(reg, ask("/preview", "previewRequestRules", "Show which rules a title matches and what a request for it would get. Changes nothing."), reg.previewRequestRules)
}

func (reg *Registry) requestRules() (RequestRulesService, *Problem) {
	if reg.deps.RequestRules == nil {
		return nil, unavailable("request_system")
	}
	return reg.deps.RequestRules, nil
}

func requestRuleProblem(err error) error {
	switch {
	case errors.Is(err, portal.ErrNoRules):
		return CapabilityProblem(StateUnsupported, "request rules")
	case errors.Is(err, rules.ErrNotFound):
		return NewProblem(TypeNotFound, "The request rule was not found.")
	case errors.Is(err, rules.ErrTooMany):
		return NewProblem(TypeValidationFailed, "This media type has all the rules it can have. Delete one first.")
	case errors.Is(err, rules.ErrOrder):
		return validationProblem("body.ids", codeInvalid, "The order must list every rule for this media type exactly once; reload and try again.")
	}
	return requestSystemProblem(err)
}

func requestRuleOf(rule rules.Rule) AdminRequestRule {
	return AdminRequestRule{
		ID: ID(rule.ID), MediaType: rule.MediaType, Name: rule.Name, Enabled: rule.Enabled,
		Conditions: AdminRequestRouteConditions(rule.Conditions), Values: NonNilMap(rule.Values),
	}
}

func (b AdminRequestRuleBody) domain(id ID) rules.Rule {
	return rules.Rule{ID: string(id), MediaType: b.MediaType, Name: b.Name, Enabled: b.Enabled, Conditions: conditions.Conditions(b.Conditions), Values: b.Values}
}

func requestRuleTag(ctx context.Context, rule *rules.Rule) EntityTag {
	return adminRequestTag(ctx, "rule", rule.ID, rule.Revision)
}

func (reg *Registry) listRequestRules(ctx context.Context, in *AdminRequestRuleListInput) (*AdminRequestRuleListOutput, error) {
	svc, p := reg.requestRules()
	if p != nil {
		return nil, p
	}
	list, err := svc.List(ctx, firstLanguage(in.Language))
	if err != nil {
		return nil, requestRuleProblem(err)
	}
	out := AdminRequestRuleList{Supported: list.Supported, Described: list.Described, MediaTypes: []AdminRequestRuleMediaType{}, Rules: []AdminRequestRuleListing{}}
	for _, mediaType := range list.MediaTypes {
		out.MediaTypes = append(out.MediaTypes, AdminRequestRuleMediaType(mediaType))
	}
	for _, rule := range list.Rules {
		out.Rules = append(out.Rules, AdminRequestRuleListing{requestRuleOf(rule.Rule), rule.Summary, rule.Problem})
	}
	return &AdminRequestRuleListOutput{Body: out}, nil
}

func (reg *Registry) getRequestRule(ctx context.Context, in *AdminRequestRuleIDInput) (*AdminRequestRuleOutput, error) {
	svc, p := reg.requestRules()
	if p != nil {
		return nil, p
	}
	rule, err := svc.Get(ctx, string(in.ID))
	if err != nil {
		return nil, requestRuleProblem(err)
	}
	return &AdminRequestRuleOutput{ETag: requestRuleTag(ctx, rule).String(), Body: requestRuleOf(*rule)}, nil
}

func (reg *Registry) createRequestRule(ctx context.Context, in *AdminRequestRuleCreateInput) (*AdminRequestRuleCreateOutput, error) {
	svc, p := reg.requestRules()
	if p != nil {
		return nil, p
	}
	rule, err := svc.Create(ctx, in.Body.domain(""), firstLanguage(in.Language))
	if err != nil {
		return nil, requestRuleProblem(err)
	}
	return &AdminRequestRuleCreateOutput{
		Location: Prefix + "/admin/request-system/rules/" + rule.ID, ETag: requestRuleTag(ctx, rule).String(), Body: requestRuleOf(*rule),
	}, nil
}

// guardedRequestRule checks the preconditions against the rule as it is, and
// returns the revision to change.
func guardedRequestRule(ctx context.Context, svc RequestRulesService, id ID, headers AdminRequestPreconditions) (int64, error) {
	current, err := svc.Get(ctx, string(id))
	if err != nil {
		return 0, requestRuleProblem(err)
	}
	revision, p := adminRequestGuard(headers, requestRuleTag(ctx, current), current.Revision)
	if p != nil {
		return 0, p
	}
	return revision, nil
}

// changedRequestRule is the problem of a change that failed. One that lost to
// another carries the tag to go on from.
func changedRequestRule(ctx context.Context, svc RequestRulesService, id ID, err error) error {
	if !errors.Is(err, rules.ErrStale) {
		return requestRuleProblem(err)
	}
	latest, err := svc.Get(ctx, string(id))
	if err != nil {
		return requestRuleProblem(err)
	}
	return StaleVersionProblem(requestRuleTag(ctx, latest))
}

func (reg *Registry) updateRequestRule(ctx context.Context, in *AdminRequestRuleUpdateInput) (*AdminRequestRuleOutput, error) {
	svc, p := reg.requestRules()
	if p != nil {
		return nil, p
	}
	revision, err := guardedRequestRule(ctx, svc, in.ID, AdminRequestPreconditions{in.IfMatch, in.IfNoneMatch})
	if err != nil {
		return nil, err
	}
	rule, err := svc.Update(ctx, in.Body.domain(in.ID), revision, firstLanguage(in.Language))
	if err != nil {
		return nil, changedRequestRule(ctx, svc, in.ID, err)
	}
	return &AdminRequestRuleOutput{ETag: requestRuleTag(ctx, rule).String(), Body: requestRuleOf(*rule)}, nil
}

func (reg *Registry) deleteRequestRule(ctx context.Context, in *AdminRequestRuleDeleteInput) (*struct{}, error) {
	svc, p := reg.requestRules()
	if p != nil {
		return nil, p
	}
	revision, err := guardedRequestRule(ctx, svc, in.ID, AdminRequestPreconditions{in.IfMatch, in.IfNoneMatch})
	if err != nil {
		return nil, err
	}
	if err := svc.Delete(ctx, string(in.ID), revision); err != nil {
		return nil, changedRequestRule(ctx, svc, in.ID, err)
	}
	return nil, nil
}

func (reg *Registry) reorderRequestRules(ctx context.Context, in *AdminRequestRuleOrderInput) (*struct{}, error) {
	svc, p := reg.requestRules()
	if p != nil {
		return nil, p
	}
	ids := make([]string, len(in.Body.IDs))
	for i, id := range in.Body.IDs {
		ids[i] = string(id)
	}
	if err := svc.Reorder(ctx, in.Body.MediaType, ids); err != nil {
		return nil, requestRuleProblem(err)
	}
	return nil, nil
}

func (reg *Registry) getRequestRuleForm(ctx context.Context, in *AdminRequestRuleFormInput) (*AdminRequestRuleFormOutput, error) {
	svc, p := reg.requestRules()
	if p != nil {
		return nil, p
	}
	answer, err := svc.Form(ctx, in.Body.MediaType, in.Body.Values, firstLanguage(in.Language))
	if err != nil {
		return nil, requestRuleProblem(err)
	}
	return &AdminRequestRuleFormOutput{Body: AdminRequestRuleForm{Form: requestSystemFormOf(answer.GetForm()), FieldErrors: answer.GetFieldErrors()}}, nil
}

func (reg *Registry) previewRequestRules(ctx context.Context, in *AdminRequestRulePreviewInput) (*AdminRequestRulePreviewOutput, error) {
	svc, p := reg.requestRules()
	if p != nil {
		return nil, p
	}
	title, p := in.Body.title("body")
	if p != nil {
		return nil, p
	}
	requester, p := previewRequester(in.Body.RequesterUserID)
	if p != nil {
		return nil, p
	}
	preview, err := svc.Preview(ctx, title, requester, firstLanguage(in.Language))
	if err != nil {
		return nil, requestRuleProblem(err)
	}
	out := AdminRequestRulePreview{Facts: adminRequestRouteFactsOf(preview.Facts), Described: preview.Described, Rules: []AdminRequestRuleMatch{}, Outcomes: []AdminRequestRuleOutcome{}}
	for _, rule := range preview.Rules {
		out.Rules = append(out.Rules, AdminRequestRuleMatch{RuleID: ID(rule.ID), Name: rule.Name, Enabled: rule.Enabled, Unmet: NonNil(rule.Unmet)})
	}
	for _, outcome := range preview.Outcomes {
		out.Outcomes = append(out.Outcomes, AdminRequestRuleOutcome{Label: outcome.GetLabel(), Detail: outcome.GetDetail(), RuleID: ID(outcome.GetRuleId())})
	}
	return &AdminRequestRulePreviewOutput{Body: out}, nil
}
