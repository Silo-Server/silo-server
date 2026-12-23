package portal_test

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"

	"google.golang.org/protobuf/types/known/structpb"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"

	mediarequests "github.com/Silo-Server/silo-server/internal/requests"
	"github.com/Silo-Server/silo-server/internal/requests/conditions"
	"github.com/Silo-Server/silo-server/internal/requestsystem"
	"github.com/Silo-Server/silo-server/internal/requestsystem/portal"
	"github.com/Silo-Server/silo-server/internal/requestsystem/rules"
)

func ruleIDs(got []*pluginv1.RequestRule) (out []string) {
	for _, rule := range got {
		out = append(out, rule.GetId())
	}
	return out
}

func movieRule(id string, narrow conditions.Conditions) rules.Rule {
	return rules.Rule{ID: id, MediaType: "movie", Name: id, Enabled: true, Conditions: narrow, Values: map[string]any{"server": id}}
}

// Every action that can order something carries the rules that match its title
// and the person who asked for it, whoever acts now.
func TestActionsCarryTheMatchingRules(t *testing.T) {
	anime := movieRule("anime", conditions.Conditions{Anime: new(true)})
	mine := movieRule("mine", conditions.Conditions{RequesterUserIDs: []int{requester}})
	deciders := movieRule("deciders", conditions.Conditions{RequesterUserIDs: []int{approver}})
	off := movieRule("off", conditions.Conditions{Anime: new(true)})
	off.Enabled = false
	music := movieRule("music", conditions.Conditions{YearFrom: 1})
	music.MediaType = "music"
	start := func(with ...rules.Rule) (*desk, *portal.Service) {
		d, s := newDesk()
		d.system.SupportsRules, d.rules = true, with
		return d, s
	}
	act := func(s *portal.Service, account int, action portal.Action) error {
		_, err := s.Act(t.Context(), viewer(account, "one"), action)
		return err
	}
	ask := portal.Action{ID: "create", Kind: create, MediaType: "movie", TMDBID: 1}
	decide := portal.Action{ID: "approve", Kind: approve, RecordID: "r1"}

	d, s := start(mine, off, music, deciders, anime)
	d.facts = &conditions.Facts{Anime: true}
	preview := ask
	preview.Preview = true
	if err := errors.Join(act(s, requester, ask), act(s, requester, preview)); err != nil {
		t.Fatal(err)
	}
	for _, req := range []*pluginv1.RequestActionRequest{d.acted[0], d.asked[0]} {
		if got := ruleIDs(req.GetRules()); !slices.Equal(got, []string{"mine", "anime"}) {
			t.Errorf("a request came with %v", got)
		}
	}
	if got := d.acted[0].GetRules()[1]; got.GetName() != "anime" || got.GetValues().AsMap()["server"] != "anime" || d.acted[0].GetTitleFacts().GetSeriesStatus() != "ended" {
		t.Errorf("sent %v", d.acted[0])
	}
	if d.factsRead != 0 || d.source.Facts == nil || !d.source.Facts.Anime {
		t.Errorf("%d lookups of a title that was just looked up; kept %+v", d.factsRead, d.source.Facts)
	}
	// Later the request goes by what it was made with, whatever TMDB says now.
	d.kept, d.facts = d.source.Facts, nil
	if err := act(s, approver, decide); err != nil {
		t.Fatal(err)
	}
	if got := ruleIDs(d.acted[1].GetRules()); !slices.Equal(got, []string{"mine", "anime"}) || d.factsRead != 0 {
		t.Errorf("an approval came with %v after %d lookups", got, d.factsRead)
	}

	// One from before its facts were kept is looked up. Without them it might
	// match, so nothing is ordered. What takes a request back goes through.
	d.kept, d.facts, d.acted = nil, &conditions.Facts{Anime: true}, nil
	if err := act(s, approver, decide); err != nil || !slices.Equal(ruleIDs(d.acted[0].GetRules()), []string{"mine", "anime"}) {
		t.Errorf("approval of an older request = %v, %v", d.acted, err)
	}
	d.facts, d.acted = nil, nil
	if err := act(s, approver, decide); !errors.Is(err, mediarequests.ErrTitleUnavailable) || len(d.acted) != 0 {
		t.Errorf("approval without facts = %v, %v", d.acted, err)
	}
	if err := act(s, requester, portal.Action{ID: "cancel", Kind: cancel, RecordID: "r1"}); err != nil || len(d.acted) != 1 {
		t.Errorf("cancel without facts = %v", err)
	}
	// They are not asked for without a rule, or when the plugin takes none.
	d, s = start(off, music)
	if err := act(s, approver, decide); err != nil || len(d.acted[0].GetRules()) != 0 || d.factsRead != 0 {
		t.Errorf("approval without a rule = %v, %v, %d lookups", d.acted, err, d.factsRead)
	}
	d, s = start(anime)
	d.system.SupportsRules = false
	if err := act(s, approver, decide); err != nil || len(d.acted[0].GetRules()) != 0 {
		t.Errorf("a plugin without rules got %v, %v", d.acted, err)
	}
}

// Of a title Silo does not look up, rules see what the plugin said when it was
// found, also once it is requested.
func TestRulesOfOtherTypes(t *testing.T) {
	d, s := newDesk()
	d.system.MediaTypes, d.system.SupportsRules = []string{"music"}, true
	title := &pluginv1.RequestTitle{MediaType: "music", ExternalIds: map[string]string{"musicbrainz": "1"}, Name: "Album", Year: 1984}
	d.finds = []*pluginv1.RequestTitleMatch{{Title: title, ContentRating: "PG"}}
	d.records[0].Title, d.rating = title, "PG"
	for id, narrow := range map[string]conditions.Conditions{
		"eighties": {YearFrom: 1980, YearTo: 1989, MaxContentRating: "PG"}, "new": {YearFrom: 2000}, "tame": {MaxContentRating: "G"},
	} {
		rule := movieRule(id, narrow)
		rule.MediaType = "music"
		d.rules = append(d.rules, rule)
	}
	for _, action := range []portal.Action{
		{ID: "create", Kind: create, MediaType: "music", ExternalIDs: title.GetExternalIds()}, {ID: "approve", Kind: approve, RecordID: "r1"},
	} {
		d.acted = nil
		d.holds[approver] = []string{"request", "request.approve"}
		if _, err := s.Act(t.Context(), viewer(approver, "one"), action); err != nil {
			t.Fatal(err)
		}
		if got := ruleIDs(d.acted[0].GetRules()); !slices.Equal(got, []string{"eighties"}) || d.factsRead != 0 {
			t.Errorf("%s came with %v", action.ID, got)
		}
	}
}

// office is a desk with the administrator's side of the rules, and a plugin
// whose rules choose a server.
type office struct {
	*desk
	saved   []rules.Rule
	answer  *pluginv1.RequestRuleFormResponse
	down    error
	checked *pluginv1.RequestRuleFormRequest
}

func newOffice() (*office, *portal.RuleAdmin) {
	d, _ := newDesk()
	d.system.SupportsRules, d.system.MediaTypes = true, []string{"movie", "music"}
	d.system.MediaTypeNames = map[string]string{"music": "Music"}
	o := &office{desk: d, answer: &pluginv1.RequestRuleFormResponse{Form: &pluginv1.RequestForm{Fields: []*pluginv1.RequestField{
		{Id: "server", Type: "select", Label: "Server", Options: []*pluginv1.RequestFieldOption{{Value: "a", Label: "A"}}},
		{Id: "tags", Type: "multiselect", Label: "Tags", Options: []*pluginv1.RequestFieldOption{{Value: "1", Label: "One"}}},
		{Id: "skip", Type: "toggle", Label: "No 4K"}, {Id: "note", Type: "info", Label: "Note"},
	}}}}
	return o, portal.NewRuleAdmin(o, o, d)
}

func (o *office) Rules(context.Context, requestsystem.Owner) (portal.RulePlugin, error) {
	return o, o.down
}
func (o *office) RuleForm(_ context.Context, req *pluginv1.RequestRuleFormRequest) (*pluginv1.RequestRuleFormResponse, error) {
	o.checked = req
	return o.answer, nil
}
func (o *office) DescribeRules(_ context.Context, req *pluginv1.DescribeRequestRulesRequest) (*pluginv1.DescribeRequestRulesResponse, error) {
	out := &pluginv1.DescribeRequestRulesResponse{}
	for _, rule := range req.GetRules() {
		out.Rules = append(out.Rules, &pluginv1.RequestRuleSummary{Summary: req.GetMediaType() + " to " + rule.GetName()})
	}
	out.Outcomes = []*pluginv1.RequestRuleOutcome{{Label: "Standard", Detail: strings.Join(ruleIDs(req.GetRules()), ",")}}
	return out, nil
}
func (o *office) Get(_ context.Context, _ requestsystem.Owner, id string) (*rules.Rule, error) {
	at := slices.IndexFunc(o.rules, func(rule rules.Rule) bool { return rule.ID == id })
	if at < 0 {
		return nil, rules.ErrNotFound
	}
	return &o.rules[at], nil
}
func (o *office) Create(_ context.Context, _ requestsystem.Owner, rule rules.Rule) (*rules.Rule, error) {
	o.saved = append(o.saved, rule)
	return &rule, nil
}
func (o *office) Update(ctx context.Context, owner requestsystem.Owner, rule rules.Rule, _ int64) (*rules.Rule, error) {
	return o.Create(ctx, owner, rule)
}
func (o *office) Delete(context.Context, requestsystem.Owner, string, int64) error { return nil }
func (o *office) Reorder(context.Context, requestsystem.Owner, string, []string) error {
	return nil
}

// A rule is stored only when Silo and the plugin both take it, and says what is
// wrong with it by field.
func TestRulesAreCheckedBeforeTheyAreSaved(t *testing.T) {
	good := func() rules.Rule {
		return rules.Rule{MediaType: "movie", Name: " Anime ", Conditions: conditions.Conditions{Anime: new(true)}, Values: map[string]any{"server": "a", "tags": []any{}, "skip": false}}
	}
	for name, tc := range map[string]struct {
		change func(*rules.Rule, *office)
		want   []string
	}{
		"good":                       {func(*rules.Rule, *office) {}, nil},
		"no name":                    {func(r *rules.Rule, _ *office) { r.Name = " " }, []string{"name"}},
		"another type":               {func(r *rules.Rule, _ *office) { r.MediaType = "series" }, []string{"media_type"}},
		"no condition":               {func(r *rules.Rule, _ *office) { r.Conditions = conditions.Conditions{} }, []string{"conditions"}},
		"a condition nobody can say": {func(r *rules.Rule, _ *office) { r.MediaType = "music" }, []string{"conditions"}},
		"nothing set":                {func(r *rules.Rule, _ *office) { r.Values = map[string]any{"server": "", "tags": []any{}} }, []string{"values"}},
		"unknown setting":            {func(r *rules.Rule, _ *office) { r.Values["folder"] = "/x" }, []string{"values.folder"}},
		"a note is no setting":       {func(r *rules.Rule, _ *office) { r.Values["note"] = "x" }, []string{"values.note"}},
		"a server not offered":       {func(r *rules.Rule, _ *office) { r.Values["server"] = "b" }, []string{"values.server"}},
		"the plugin refuses":         {func(_ *rules.Rule, o *office) { o.answer.FieldErrors = map[string]string{"server": "Marked 4K."} }, []string{"values.server"}},
	} {
		for _, update := range []bool{false, true} {
			o, admin := newOffice()
			rule := good()
			tc.change(&rule, o)
			o.rules = []rules.Rule{{ID: "r", MediaType: rule.MediaType}}
			var err error
			if update {
				rule.ID = "r"
				_, err = admin.Update(t.Context(), rule, 1, "de")
			} else {
				_, err = admin.Create(t.Context(), rule, "de")
			}
			var got []string
			if invalid, ok := errors.AsType[*mediarequests.ValidationError](err); ok {
				got = slices.Sorted(maps.Keys(invalid.FieldErrors))
			} else if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			if !slices.Equal(got, tc.want) || (len(o.saved) == 0) != (len(tc.want) > 0) {
				t.Errorf("%s (update %v): errors at %v, saved %v", name, update, got, o.saved)
			}
			if tc.want != nil {
				continue
			}
			if saved := o.saved[0]; saved.Name != "Anime" || !maps.Equal(saved.Values, map[string]any{"server": "a", "skip": false}) {
				t.Errorf("saved %+v", saved)
			}
			if !o.checked.GetBeforeSave() || o.checked.GetLocale() != "de" || o.checked.GetMediaType() != "movie" {
				t.Errorf("the plugin was asked %v", o.checked)
			}
		}
	}

	o, admin := newOffice()
	o.down = portal.ErrUnavailable
	if _, err := admin.Create(t.Context(), good(), ""); !errors.Is(err, portal.ErrUnavailable) || len(o.saved) != 0 {
		t.Errorf("without the plugin: %v, saved %v", err, o.saved)
	}
}

// A rule can be renamed or turned off while the server it names is down: its
// saved values are not put to the plugin again.
func TestUnchangedValuesAreNotCheckedAgain(t *testing.T) {
	o, admin := newOffice()
	o.answer.FieldErrors = map[string]string{"server": "It does not answer."}
	rule := rules.Rule{ID: "r", MediaType: "movie", Name: "Anime", Enabled: true, Conditions: conditions.Conditions{Anime: new(true)}, Values: map[string]any{"server": "a", "tags": []any{"1"}}}
	o.rules = []rules.Rule{rule}

	off := rule
	off.Enabled, off.Values = false, map[string]any{"server": "a", "tags": []any{"1"}, "folder": ""}
	if _, err := admin.Update(t.Context(), off, 1, ""); err != nil || len(o.saved) != 1 || o.saved[0].Enabled || o.checked != nil {
		t.Fatalf("turned off: %v, saved %v, asked %v", err, o.saved, o.checked)
	}
	o.system.MediaTypes = []string{"music"} // the last server for movies is gone
	if _, err := admin.Update(t.Context(), off, 1, ""); err != nil || len(o.saved) != 2 {
		t.Fatalf("turned off without its media type: %v", err)
	}
	changed := rule
	changed.Values = map[string]any{"server": "a"}
	if _, err := admin.Update(t.Context(), changed, 1, ""); err == nil || len(o.saved) != 2 {
		t.Fatalf("new values were saved unchecked: %v", err)
	}
}

// The list says what each rule does. It still loads while the plugin is down,
// and tells of a system that takes no rules instead of failing.
func TestRuleList(t *testing.T) {
	o, admin := newOffice()
	music := movieRule("records", conditions.Conditions{YearFrom: 1})
	music.MediaType = "music"
	o.rules = []rules.Rule{movieRule("one", conditions.Conditions{YearFrom: 1}), movieRule("two", conditions.Conditions{YearFrom: 1}), music}
	list, err := admin.List(t.Context(), "")
	if err != nil || !list.Supported || !list.Described || len(list.MediaTypes) != 2 || list.MediaTypes[1].Name != "Music" ||
		!slices.Equal(list.MediaTypes[1].Conditions, conditions.Kinds("music")) {
		t.Fatalf("list = %+v, %v", list, err)
	}
	for i, want := range []string{"movie to one", "movie to two", "music to records"} {
		if list.Rules[i].Summary != want {
			t.Errorf("rule %d: %q, want %q", i, list.Rules[i].Summary, want)
		}
	}
	// Rules outlive the last server for their titles. The plugin is not asked
	// about a type it does not take.
	o.system.MediaTypes = []string{"music"}
	if list, err = admin.List(t.Context(), ""); err != nil || !list.Described || len(list.MediaTypes) != 2 || !list.MediaTypes[0].Requestable ||
		list.MediaTypes[1].MediaType != "movie" || list.MediaTypes[1].Requestable || len(list.Rules) != 3 || list.Rules[0].Summary != "" || list.Rules[2].Summary == "" {
		t.Errorf("with movies gone: %+v, %v", list, err)
	}
	o.down = portal.ErrUnavailable
	if list, err = admin.List(t.Context(), ""); err != nil || !list.Supported || list.Described || len(list.Rules) != 3 {
		t.Errorf("without the plugin: %+v, %v", list, err)
	}
	o.system.SupportsRules = false
	if list, err = admin.List(t.Context(), ""); err != nil || list.Supported {
		t.Errorf("a system without rules: %+v, %v", list, err)
	}
	if _, err := admin.Get(t.Context(), "one"); !errors.Is(err, portal.ErrNoRules) {
		t.Errorf("a rule of a system without rules: %v", err)
	}
	o.system = nil
	if list, err = admin.List(t.Context(), ""); err != nil || list.Supported {
		t.Errorf("the built-in system: %+v, %v", list, err)
	}
}

// Trying a title shows why each rule fails, and asks the plugin about the rules
// that apply, not about one that is off.
func TestRulePreview(t *testing.T) {
	o, admin := newOffice()
	off := movieRule("off", conditions.Conditions{YearFrom: 1990})
	off.Enabled = false
	o.rules = []rules.Rule{movieRule("anime", conditions.Conditions{Anime: new(true), YearFrom: 1990}), off, movieRule("sams", conditions.Conditions{RequesterUserIDs: []int{requester}})}
	o.facts = &conditions.Facts{Year: 1995}
	title := &pluginv1.RequestTitle{MediaType: "movie", ExternalIds: map[string]string{"tmdb": "1"}}
	got, err := admin.Preview(t.Context(), title, requester, "")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got.Rules[0].Unmet, []string{"anime"}) || len(got.Rules[1].Unmet) != 0 || len(got.Rules[2].Unmet) != 0 || got.Outcomes[0].GetDetail() != "sams" || !got.Described {
		t.Errorf("preview = %+v", got)
	}
	if got, err = admin.Preview(t.Context(), title, 0, ""); err != nil || !slices.Equal(got.Rules[2].Unmet, []string{"requester_user_ids"}) {
		t.Errorf("preview for nobody = %+v, %v", got, err)
	}
	o.down = portal.ErrUnavailable
	if got, err = admin.Preview(t.Context(), title, 0, ""); err != nil || got.Described || len(got.Rules) != 3 {
		t.Errorf("preview without the plugin = %+v, %v", got, err)
	}
	o.facts = nil
	if _, err = admin.Preview(t.Context(), title, 0, ""); !errors.Is(err, mediarequests.ErrTitleUnavailable) {
		t.Errorf("preview without facts = %v", err)
	}
}

func TestRuleFormTakesTheValuesSoFar(t *testing.T) {
	o, admin := newOffice()
	if _, err := admin.Form(t.Context(), "movie", map[string]any{"server": "a"}, "de"); err != nil {
		t.Fatal(err)
	}
	if o.checked.GetBeforeSave() || o.checked.GetValues().GetFields()["server"].GetStringValue() != "a" {
		t.Errorf("asked %v", o.checked)
	}
	if _, err := admin.Form(t.Context(), "series", nil, ""); !errors.Is(err, portal.ErrUnsupported) {
		t.Errorf("a type the plugin does not take: %v", err)
	}
	o.answer = &pluginv1.RequestRuleFormResponse{Form: &pluginv1.RequestForm{Fields: []*pluginv1.RequestField{{Id: "x", Type: "toggle", Label: "X", DefaultValue: structpb.NewStringValue("?")}}}}
	if _, err := admin.Form(t.Context(), "movie", nil, ""); !errors.Is(err, requestsystem.ErrPluginFailed) {
		t.Errorf("a form no client can use: %v", err)
	}
}
