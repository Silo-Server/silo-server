package portal

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"google.golang.org/protobuf/types/known/structpb"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	contract "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/requestsystem"

	mediarequests "github.com/Silo-Server/silo-server/internal/requests"
	"github.com/Silo-Server/silo-server/internal/requests/conditions"
	"github.com/Silo-Server/silo-server/internal/requestsystem"
	"github.com/Silo-Server/silo-server/internal/requestsystem/rules"
)

// ErrNoRules means the active request system takes no rules.
var ErrNoRules = errors.New("the request system takes no rules")

const (
	// describeRulesTimeout bounds asking what the rules do: the list is shown
	// without it.
	describeRulesTimeout = 5 * time.Second
	// ruleFormTimeout bounds asking what a rule can set. It is longer than a
	// plugin waits for its own services, so the form can say which one hangs.
	ruleFormTimeout = 30 * time.Second
	maxRuleName     = 100
)

// RulePlugin is the part of a running request system that knows rules.
// *pluginhost.RequestSystemClient implements it.
type RulePlugin interface {
	RuleForm(ctx context.Context, req *pluginv1.RequestRuleFormRequest) (*pluginv1.RequestRuleFormResponse, error)
	DescribeRules(ctx context.Context, req *pluginv1.DescribeRequestRulesRequest) (*pluginv1.DescribeRequestRulesResponse, error)
}

// RuleSystems finds the active request system and its rules. *Manager
// implements it.
type RuleSystems interface {
	Systems
	Rules(ctx context.Context, owner requestsystem.Owner) (RulePlugin, error)
}

// RuleStore keeps the rules. *rules.Store implements it.
type RuleStore interface {
	Rules
	Get(ctx context.Context, owner requestsystem.Owner, id string) (*rules.Rule, error)
	Create(ctx context.Context, owner requestsystem.Owner, rule rules.Rule) (*rules.Rule, error)
	Update(ctx context.Context, owner requestsystem.Owner, rule rules.Rule, expected int64) (*rules.Rule, error)
	Delete(ctx context.Context, owner requestsystem.Owner, id string, expected int64) error
	Reorder(ctx context.Context, owner requestsystem.Owner, mediaType string, ids []string) error
}

// RuleAdmin is the administrator's side of the active request system's rules.
// Its callers have checked that they are one.
type RuleAdmin struct {
	systems RuleSystems
	store   RuleStore
	titles  TitleLookup
}

// NewRuleAdmin builds the administrator's side.
func NewRuleAdmin(systems RuleSystems, store RuleStore, titles TitleLookup) *RuleAdmin {
	return &RuleAdmin{systems: systems, store: store, titles: titles}
}

// RuleMediaType is a media type rules can be made for, or that still has some.
type RuleMediaType struct {
	MediaType string
	Name      string // empty for movies and series
	// Conditions are the kinds of condition its rules can have.
	Conditions []string
	// Requestable is false when the system takes no requests of this type now.
	// Its rules are kept for when it does again.
	Requestable bool
}

// DescribedRule is a rule with what the plugin says about it.
type DescribedRule struct {
	rules.Rule
	Summary string
	Problem string
}

// RuleList is every rule of the active request system.
type RuleList struct {
	// Supported is false while there is nothing to make rules for.
	Supported  bool
	MediaTypes []RuleMediaType
	Rules      []DescribedRule
	// Described is false when the plugin did not say what the rules do.
	Described bool
}

// List returns the rules by media type, each in their order.
func (a *RuleAdmin) List(ctx context.Context, locale string) (*RuleList, error) {
	system, err := a.systems.Active(ctx)
	if err != nil {
		return nil, err
	}
	out := &RuleList{}
	if system == nil {
		return out, nil
	}
	all, err := a.store.List(ctx, system.Owner, "")
	if err != nil {
		return nil, err
	}
	for _, rule := range all {
		out.Rules = append(out.Rules, DescribedRule{Rule: rule})
	}
	if !system.SupportsRules {
		return out, nil
	}
	out.Supported = true
	mediaTypes := slices.Clone(system.MediaTypes)
	for _, rule := range all {
		if !slices.Contains(mediaTypes, rule.MediaType) {
			mediaTypes = append(mediaTypes, rule.MediaType)
		}
	}
	for _, mediaType := range mediaTypes {
		out.MediaTypes = append(out.MediaTypes, RuleMediaType{
			mediaType, system.MediaTypeNames[mediaType], conditions.Kinds(mediaType), slices.Contains(system.MediaTypes, mediaType),
		})
	}
	if err := a.describeAll(ctx, system, out.Rules, locale); err != nil {
		slog.WarnContext(ctx, "listing request rules without what they do", "component", "requests", "plugin_id", system.Owner.PluginID, "error", err)
		return out, nil
	}
	out.Described = true
	return out, nil
}

// describeAll fills in what the plugin says about the rules, which are sorted
// by media type.
func (a *RuleAdmin) describeAll(ctx context.Context, system *System, all []DescribedRule, locale string) error {
	ctx, cancel := context.WithTimeout(ctx, describeRulesTimeout)
	defer cancel()
	for start, end := 0, 0; start < len(all); start = end {
		mediaType := all[start].MediaType
		var ofType []rules.Rule
		for ; end < len(all) && all[end].MediaType == mediaType; end++ {
			ofType = append(ofType, all[end].Rule)
		}
		if !slices.Contains(system.MediaTypes, mediaType) {
			continue // the plugin may no longer know what it is
		}
		described, err := a.describe(ctx, system, mediaType, ofType, locale)
		if err != nil {
			return err
		}
		for i, one := range described.GetRules() {
			all[start+i].Summary, all[start+i].Problem = one.GetSummary(), one.GetProblem()
		}
	}
	return nil
}

func (a *RuleAdmin) describe(ctx context.Context, system *System, mediaType string, of []rules.Rule, locale string) (*pluginv1.DescribeRequestRulesResponse, error) {
	messages, err := ruleMessages(of)
	if err != nil {
		return nil, err
	}
	plugin, err := a.systems.Rules(ctx, system.Owner)
	if err != nil {
		return nil, err
	}
	described, err := plugin.DescribeRules(ctx, &pluginv1.DescribeRequestRulesRequest{MediaType: mediaType, Rules: messages, Locale: locale})
	if err == nil {
		err = contract.ValidateRuleDescriptions(len(of), described)
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %w", requestsystem.ErrPluginFailed, err)
	}
	return described, nil
}

// active returns the active system, for work on its rules.
func (a *RuleAdmin) active(ctx context.Context) (*System, error) {
	system, err := a.systems.Active(ctx)
	switch {
	case err != nil:
		return nil, err
	case system == nil:
		return nil, ErrInactive
	case !system.SupportsRules:
		return nil, ErrNoRules
	}
	return system, nil
}

// Get returns one rule.
func (a *RuleAdmin) Get(ctx context.Context, id string) (*rules.Rule, error) {
	system, err := a.active(ctx)
	if err != nil {
		return nil, err
	}
	return a.store.Get(ctx, system.Owner, id)
}

// Create adds a rule after the media type's others.
func (a *RuleAdmin) Create(ctx context.Context, rule rules.Rule, locale string) (*rules.Rule, error) {
	system, err := a.active(ctx)
	if err != nil {
		return nil, err
	}
	if err := a.check(ctx, system, &rule, nil, locale); err != nil {
		return nil, err
	}
	return a.store.Create(ctx, system.Owner, rule)
}

// Update replaces a rule of the revision the administrator read, or of any
// for rules.AnyRevision. Its media type stays.
func (a *RuleAdmin) Update(ctx context.Context, rule rules.Rule, expected int64, locale string) (*rules.Rule, error) {
	system, err := a.active(ctx)
	if err != nil {
		return nil, err
	}
	current, err := a.store.Get(ctx, system.Owner, rule.ID)
	if err != nil {
		return nil, err
	}
	rule.MediaType = current.MediaType
	if err := a.check(ctx, system, &rule, current.Values, locale); err != nil {
		return nil, err
	}
	return a.store.Update(ctx, system.Owner, rule, expected)
}

// Delete removes a rule, under the same condition as Update.
func (a *RuleAdmin) Delete(ctx context.Context, id string, expected int64) error {
	system, err := a.active(ctx)
	if err != nil {
		return err
	}
	return a.store.Delete(ctx, system.Owner, id, expected)
}

// Reorder puts a media type's rules in the order of ids.
func (a *RuleAdmin) Reorder(ctx context.Context, mediaType string, ids []string) error {
	system, err := a.active(ctx)
	if err != nil {
		return err
	}
	return a.store.Reorder(ctx, system.Owner, mediaType, ids)
}

// Form returns what a rule for the media type can set, given the values so
// far, and what is wrong with them.
func (a *RuleAdmin) Form(ctx context.Context, mediaType string, values map[string]any, locale string) (*pluginv1.RequestRuleFormResponse, error) {
	system, err := a.active(ctx)
	if err != nil {
		return nil, err
	}
	if !slices.Contains(system.MediaTypes, mediaType) {
		return nil, ErrUnsupported
	}
	sent, problem := formValues(values)
	if problem != "" {
		return nil, &mediarequests.ValidationError{FieldErrors: map[string]string{"values": problem}}
	}
	return a.form(ctx, system, &pluginv1.RequestRuleFormRequest{MediaType: mediaType, Values: sent, Locale: locale})
}

func (a *RuleAdmin) form(ctx context.Context, system *System, req *pluginv1.RequestRuleFormRequest) (*pluginv1.RequestRuleFormResponse, error) {
	plugin, err := a.systems.Rules(ctx, system.Owner)
	if err != nil {
		return nil, err
	}
	return askRuleForm(ctx, plugin, req)
}

func askRuleForm(ctx context.Context, plugin RulePlugin, req *pluginv1.RequestRuleFormRequest) (*pluginv1.RequestRuleFormResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, ruleFormTimeout)
	defer cancel()
	response, err := plugin.RuleForm(ctx, req)
	if err == nil {
		err = contract.ValidateRuleForm(response)
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %w", requestsystem.ErrPluginFailed, err)
	}
	return response, nil
}

// check tidies a rule and answers a requests.ValidationError when it cannot be
// saved. The plugin has the last word on what it sets, but is not asked again
// about the saved values: a rule can be renamed or turned off while a server it
// names is down or gone.
func (a *RuleAdmin) check(ctx context.Context, system *System, rule *rules.Rule, saved map[string]any, locale string) error {
	return checkRule(ctx, system, rule, saved, locale, a.form)
}

type ruleForm func(context.Context, *System, *pluginv1.RequestRuleFormRequest) (*pluginv1.RequestRuleFormResponse, error)

func checkRule(ctx context.Context, system *System, rule *rules.Rule, saved map[string]any, locale string, form ruleForm) error {
	fields := map[string]string{}
	rule.Name = strings.TrimSpace(rule.Name)
	if rule.Name == "" {
		fields["name"] = "Give the rule a name."
	} else if utf8.RuneCountInString(rule.Name) > maxRuleName {
		fields["name"] = fmt.Sprintf("Keep the name to %d characters.", maxRuleName)
	}
	rule.Conditions = rule.Conditions.Normalized()
	rule.Conditions.Validate(rule.MediaType, fields)
	if rule.Conditions.Empty() {
		fields["conditions"] = "Add at least one condition."
	}
	if err := checkValues(ctx, system, rule, saved, locale, fields, form); err != nil {
		return err
	}
	if len(fields) > 0 {
		return &mediarequests.ValidationError{FieldErrors: fields}
	}
	return nil
}

func checkValues(ctx context.Context, system *System, rule *rules.Rule, saved map[string]any, locale string, fields map[string]string, form ruleForm) error {
	const values = "values"
	kept := map[string]any{}
	for id, value := range rule.Values {
		if !unset(value) {
			kept[id] = value
		}
	}
	rule.Values = kept
	if len(kept) == 0 {
		fields[values] = "Choose what the rule does."
		return nil
	}
	if reflect.DeepEqual(kept, saved) {
		return nil
	}
	if !slices.Contains(system.MediaTypes, rule.MediaType) {
		fields["media_type"] = "The request system does not take this kind of title."
		return nil
	}
	sent, problem := formValues(kept)
	if problem != "" {
		fields[values] = problem
		return nil
	}
	answer, err := form(ctx, system, &pluginv1.RequestRuleFormRequest{MediaType: rule.MediaType, Values: sent, BeforeSave: true, Locale: locale})
	if err != nil {
		return err
	}
	for id, value := range sent.GetFields() {
		at := slices.IndexFunc(answer.GetForm().GetFields(), func(field *pluginv1.RequestField) bool {
			return field.GetId() == id && field.GetType() != "info"
		})
		if at < 0 {
			fields[values+"."+id] = "This setting is not available."
		} else if problem := choiceProblem(answer.GetForm().GetFields()[at], value, func(string) bool { return true }); problem != "" {
			fields[values+"."+id] = problem
		}
	}
	for id, problem := range answer.GetFieldErrors() {
		fields[values+"."+id] = problem
	}
	return nil
}

// formValues puts values in the plugin's terms, or says why they cannot be.
func formValues(values map[string]any) (*structpb.Struct, string) {
	out, err := structpb.NewStruct(values)
	if err != nil {
		return nil, "A value is not one a form field can have."
	}
	return out, ""
}

// unset reports a value that sets nothing, as an emptied field sends it.
func unset(value any) bool {
	list, isList := value.([]any)
	return value == nil || value == "" || isList && len(list) == 0
}

// PreviewedRule is what a rule makes of a title.
type PreviewedRule struct {
	rules.Rule
	// Unmet are the conditions the title fails, by field name. A rule that is
	// on applies when there are none.
	Unmet []string
}

// RulePreview is what the rules make of a title.
type RulePreview struct {
	Facts conditions.Facts
	Rules []PreviewedRule
	// Outcomes are what a request would get, in the plugin's words. Described
	// is false when it did not say.
	Outcomes  []*pluginv1.RequestRuleOutcome
	Described bool
}

// Preview shows what would happen if the account asked for the title now. 0
// is nobody in particular.
func (a *RuleAdmin) Preview(ctx context.Context, title *pluginv1.RequestTitle, requester int, locale string) (*RulePreview, error) {
	system, err := a.active(ctx)
	if err != nil {
		return nil, err
	}
	if !slices.Contains(system.MediaTypes, title.GetMediaType()) {
		return nil, ErrUnsupported
	}
	out := &RulePreview{}
	if out.Facts, err = a.facts(ctx, system, title, locale); err != nil {
		return nil, err
	}
	all, err := a.store.List(ctx, system.Owner, title.GetMediaType())
	if err != nil {
		return nil, err
	}
	for _, rule := range all {
		out.Rules = append(out.Rules, PreviewedRule{Rule: rule, Unmet: rule.Conditions.Unmet(out.Facts, requester)})
	}
	ctx, cancel := context.WithTimeout(ctx, describeRulesTimeout)
	defer cancel()
	described, err := a.describe(ctx, system, title.GetMediaType(), rules.Matching(all, out.Facts, requester), locale)
	if err != nil {
		slog.WarnContext(ctx, "previewing request rules without the outcome", "component", "requests", "plugin_id", system.Owner.PluginID, "error", err)
		return out, nil
	}
	out.Outcomes, out.Described = described.GetOutcomes(), true
	return out, nil
}

func (a *RuleAdmin) facts(ctx context.Context, system *System, title *pluginv1.RequestTitle, locale string) (conditions.Facts, error) {
	if requestsystem.LooksUp(title.GetMediaType()) {
		key := titleKey(title)
		return a.titles.TitleFacts(ctx, key.MediaType, key.TMDBID)
	}
	match, err := lookUp(ctx, a.systems, system, title, locale)
	if err != nil {
		return conditions.Facts{}, err
	}
	return *statedFacts(match.GetTitle(), match.GetContentRating()), nil
}
