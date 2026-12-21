package requests

import (
	"errors"
	"testing"

	v1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
)

func TestVersionPolicyInheritance(t *testing.T) {
	settings := Settings{RequestsEnabled: true, GlobalAutoApprovalEnabled: true, VersionPolicy: &VersionPolicy{Standard: VersionRule{Allowed: new(true)}, UHD: VersionRule{Allowed: new(true), RequireApproval: new(true)}}}
	group := &GroupLimit{VersionPolicy: &VersionPolicy{UHD: VersionRule{Allowed: new(false)}}}
	account := &UserLimit{VersionPolicy: &VersionPolicy{UHD: VersionRule{Allowed: new(true)}}}
	p := LayeredPolicy(settings, true, group, nil, false)
	if p.Versions.UHD.Allowed || !p.Versions.Standard.Allowed || p.Versions.Standard.RequireApproval {
		t.Fatalf("group overrides: %+v", p)
	}
	p = LayeredPolicy(settings, true, group, account, false)
	if !p.Versions.UHD.Allowed || !p.Versions.UHD.RequireApproval || !p.AutoApprove {
		t.Fatalf("account overrides: %+v", p)
	}
}

const (
	originalRef = "result-04010fea5c12d404dfddd93420261007"
	dubRef      = "result-24010fea5c12d404dfddd93420261007"
)

func TestResultPolicyInheritance(t *testing.T) {
	server := Settings{RequestsEnabled: true, GlobalAutoApprovalEnabled: true, VersionPolicy: &VersionPolicy{
		Results: map[string]VersionRule{
			originalRef: {Allowed: new(true), RequireApproval: new(false)},
			dubRef:      {Allowed: new(true)},
		},
	}}
	group := &GroupLimit{ApprovalMode: ApprovalModeManual, VersionPolicy: &VersionPolicy{
		Results: map[string]VersionRule{dubRef: {Allowed: new(false)}},
	}}
	v := LayeredPolicy(server, true, group, nil, false).Versions
	if !v.hasResults() || !v.Results[originalRef].RequireApproval || v.Results[dubRef].Allowed {
		t.Fatalf("manual approval and blocked dub: %+v", v.Results)
	}
	account := &UserLimit{VersionPolicy: &VersionPolicy{Results: map[string]VersionRule{
		originalRef: {RequireApproval: new(false)},
		dubRef:      {Allowed: new(true)},
	}}}
	v = LayeredPolicy(server, true, group, account, false).Versions
	if v.Results[originalRef] != (versionAccess{Allowed: true}) || v.Results[dubRef] != (versionAccess{Allowed: true, RequireApproval: true}) {
		t.Fatalf("independent account overrides: %+v", v.Results)
	}
	v = LayeredPolicy(Settings{}, true, nil, account, false).Versions
	if v.Results[originalRef].Allowed || !v.Results[dubRef].RequireApproval {
		t.Fatalf("new results must inherit ordinary approval without implicitly granting access: %+v", v.Results)
	}
}

func TestResultPolicyRequiresOpaqueKeys(t *testing.T) {
	s := newTestService(newFakeStore())
	bad := Settings{GlobalWindowDays: 7, VersionPolicy: &VersionPolicy{Results: map[string]VersionRule{"French dub": {Allowed: new(true)}}}}
	_, err := s.UpdateSettings(t.Context(), Viewer{IsAdmin: true}, bad)
	if e, ok := errors.AsType[*ValidationError](err); !ok || e.FieldErrors["version_policy.results"] == "" {
		t.Fatalf("saved a label as an authorization key: %v", err)
	}
}

func TestVersionPolicyDatabase(t *testing.T) {
	r := editorTestRepository(t)
	ctx := t.Context()
	p := &VersionPolicy{UHD: VersionRule{Allowed: new(true)}, Results: map[string]VersionRule{dubRef: {Allowed: new(false)}}}
	_, err := r.UpdateSettingsConditional(ctx, Settings{RequestsEnabled: true, VersionPolicy: p}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = r.UpdateSettings(ctx, Settings{RequestsEnabled: true}); err != nil {
		t.Fatal(err)
	}
	got, err := r.GetSettings(ctx)
	if err != nil || got.VersionPolicy == nil || got.VersionPolicy.UHD.Allowed == nil || !*got.VersionPolicy.UHD.Allowed {
		t.Fatalf("older edit lost policy: %+v %v", got, err)
	}
	if _, err = r.UpsertUserLimit(ctx, UserLimit{UserID: 1, LimitMode: LimitModeInherit, ApprovalMode: ApprovalModeInherit, VersionPolicy: p}); err != nil {
		t.Fatal(err)
	}
	u, err := r.GetUserLimit(ctx, 1)
	if err != nil || u.VersionPolicy == nil || u.VersionPolicy.UHD.Allowed == nil || !*u.VersionPolicy.UHD.Allowed {
		t.Fatalf("user policy: %+v %v", u, err)
	}
	if _, err = r.pool.Exec(ctx, "CREATE TABLE access_groups(id bigint PRIMARY KEY); INSERT INTO access_groups VALUES (2); CREATE TABLE request_group_limits (LIKE public.request_group_limits INCLUDING ALL)"); err != nil {
		t.Fatal(err)
	}
	if _, err = r.UpsertGroupLimitConditional(ctx, GroupLimit{GroupID: 2, LimitMode: LimitModeInherit, ApprovalMode: ApprovalModeInherit, VersionPolicy: p}, 0); err != nil {
		t.Fatal(err)
	}
	g, err := r.GetGroupLimit(ctx, 2)
	if err != nil || g.VersionPolicy == nil || g.VersionPolicy.UHD.Allowed == nil || !*g.VersionPolicy.UHD.Allowed {
		t.Fatalf("group policy: %+v %v", g, err)
	}

	// Editors that only understand tiers can clear them without dropping a
	// result restriction and unexpectedly inheriting a broader grant.
	got.VersionPolicy, u.VersionPolicy, g.VersionPolicy = &VersionPolicy{}, &VersionPolicy{}, &VersionPolicy{}
	got, err = r.UpdateSettingsConditional(ctx, got, got.Revision)
	if err != nil {
		t.Fatal(err)
	}
	u, err = r.UpsertUserLimitConditional(ctx, *u, u.Revision)
	if err != nil {
		t.Fatal(err)
	}
	g, err = r.UpsertGroupLimitConditional(ctx, *g, g.Revision)
	if err != nil {
		t.Fatal(err)
	}
	for layer, saved := range map[string]*VersionPolicy{"server": got.VersionPolicy, "user": u.VersionPolicy, "group": g.VersionPolicy} {
		if blocked := saved.Results[dubRef].Allowed; blocked == nil || *blocked || saved.UHD.Allowed != nil {
			t.Errorf("%s tier edit lost the result block or kept the tier: %+v", layer, saved)
		}
	}
	got.VersionPolicy.Results = map[string]VersionRule{}
	got, err = r.UpdateSettingsConditional(ctx, got, got.Revision)
	if err != nil || len(got.VersionPolicy.Results) != 0 {
		t.Fatalf("clearing result rules: %+v %v", got.VersionPolicy, err)
	}
}

func versionsFixture() (*Service, *fakeStore, *optionPlanner) {
	s, st, p := optionFixture()
	st.settings.VersionPolicy = &VersionPolicy{Standard: VersionRule{Allowed: new(true), RequireApproval: new(false)}, UHD: VersionRule{Allowed: new(true), RequireApproval: new(true)}}
	st.routes[0].Actions = []RouteAction{{Slot: "standard", IntegrationID: "private-west", VariantID: "regular", Required: true}, {Slot: "uhd", IntegrationID: "private-east", VariantID: "4k", ExplicitOnly: true}}
	p.variants = append(p.variants, &v1.FulfillmentVariant{Id: "4k", Label: "Ultra", Is_4K: true})
	s.SetEntitlementResolver(fixedCeiling{q: "720p"})
	return s, st, p
}

func TestExplicitVersionOffers(t *testing.T) {
	s, st, _ := versionsFixture()
	ctx := t.Context()
	v := Viewer{UserID: 1, ProfileID: "profile"}
	got, err := s.RequesterOptions(ctx, v, MediaTypeMovie, 550)
	if err != nil || len(got.Options) != 2 || len(got.Versions) != 3 {
		t.Fatalf("automatic standard, three exact choices: %+v %v", got, err)
	}
	for i, version := range got.Versions {
		if version.Selection != []string{"standard", "uhd", "both"}[i] || version.RequiresApproval != (i > 0) || version.Token == "" || len(version.Options) != []int{2, 2, 4}[i] {
			t.Fatalf("choice %d: %+v", i, version)
		}
	}
	st.routes[0].Actions[1] = RouteAction{Slot: "uhd", Skip: true}
	got, err = s.RequesterOptions(ctx, v, MediaTypeMovie, 550)
	if err != nil || len(got.Versions) != 1 || got.Versions[0].Selection != "standard" {
		t.Fatalf("skipped 4K: %+v %v", got, err)
	}
}

func TestCreateExactVersion(t *testing.T) {
	for i, tc := range []struct {
		selection          string
		approval           bool
		orders             int
		profileDestination string
	}{
		{selection: "standard", orders: 1, profileDestination: "private-west"},
		{selection: "uhd", approval: true, orders: 1, profileDestination: "private-east"},
		{selection: "both", approval: true, orders: 2, profileDestination: "private-west"},
	} {
		t.Run(tc.selection, func(t *testing.T) {
			s, st, p := versionsFixture()
			ctx := t.Context()
			v := Viewer{UserID: 1, ProfileID: "profile"}
			got, err := s.RequesterOptions(ctx, v, MediaTypeMovie, 550)
			if err != nil || len(got.Versions) != 3 {
				t.Fatalf("offers: %+v %v", got, err)
			}
			o := got.Versions[i]
			input := fightClubInput
			input.Intent = &CreateVersionIntent{Version: 1, Selection: tc.selection, Offer: o.Token}
			input.OptionsOffer = o.Token
			input.Options = map[string]string{o.Options[0].Key: o.Options[0].Choices[1].Value}
			st.integrations[0].Revision++
			st.integrations[1].Revision++
			if _, err = s.CreateRequest(ctx, v, input); !errors.Is(err, errUnavailableVersion) {
				t.Fatalf("stale offer: %v", err)
			}
			st.integrations[0].Revision--
			st.integrations[1].Revision--
			req, err := s.CreateRequest(ctx, v, input)
			if err != nil || req.RequesterChoices.Intent == nil || req.RequesterChoices.Intent.Selection != tc.selection {
				t.Fatalf("create: %+v %v", req, err)
			}
			if tc.approval {
				if req.Status != StatusPending {
					t.Fatalf("bypassed approval: %v", req)
				}
				st.settings.VersionPolicy.UHD.Allowed = new(false)
				if _, err = s.Approve(ctx, Viewer{IsAdmin: true, UserID: 2}, req.ID); err == nil {
					t.Fatal("approved revoked 4K permission")
				}
				st.settings.VersionPolicy.UHD.Allowed = new(true)
				req, err = s.Approve(ctx, Viewer{IsAdmin: true, UserID: 2}, req.ID)
				if err != nil {
					t.Fatal(err)
				}
			}
			if req.Status != StatusQueued || len(p.jobs) != tc.orders || p.jobs[tc.profileDestination] != "9" {
				t.Fatalf("wrong orders: %+v %v", p.jobs, req.Status)
			}
		})
	}
}

func TestExactSeasonWaitsForEveryVersion(t *testing.T) {
	r := Request{MediaType: MediaTypeSeries, RequesterChoices: RequesterChoices{Intent: &VersionIntent{Selection: versionBoth}}, Status: StatusQueued, Seasons: []int{1}, SeasonProgress: []SeasonProgress{{Season: 1, SeasonCounts: SeasonCounts{Have: 1, Aired: 1}}}}
	if r.State() == StateAvailable {
		t.Fatal("ordinary season counts hid missing version")
	}
	r.Status = StatusCompleted
	if r.State() != StateAvailable {
		t.Fatal("verified versions missing")
	}
}

func TestMandatoryVersionCompanion(t *testing.T) {
	s, st, _ := versionsFixture()
	st.routes[0].Actions[1].ExplicitOnly = false
	st.routes[0].Actions[1].Required = true
	v := Viewer{UserID: 1, ProfileID: "profile"}
	got, err := s.RequesterOptions(t.Context(), v, MediaTypeMovie, 550)
	if err != nil || !got.AutomaticUnavailable || len(got.Versions) == 0 || got.Versions[0].Selection != "standard" || len(got.Versions[0].Includes) != 1 || got.Versions[0].Includes[0] != "uhd" || !got.Versions[0].RequiresApproval {
		t.Fatalf("missing required 4K companion: %+v %v", got, err)
	}
}

func TestLockedAutomaticVersion(t *testing.T) {
	s, st, p := versionsFixture()
	for i := range st.integrations {
		st.integrations[i].RequestOptions = nil
	}
	st.settings.GlobalAutoApprovalEnabled = true
	v := Viewer{UserID: 1, ProfileID: "profile"}
	ctx := t.Context()
	extra := &st.routes[0].Actions[1]
	extra.ExplicitOnly = false
	extra.Required = true
	got, err := s.RequesterOptions(ctx, v, MediaTypeMovie, 550)
	if err != nil || len(got.Versions) != 3 || !got.AutomaticUnavailable {
		t.Fatalf("required UHD cannot run under the automatic ceiling: %+v %v", got, err)
	}
	extra.Required = false
	extra.ExplicitOnly = true
	got, err = s.RequesterOptions(ctx, v, MediaTypeMovie, 550)
	if err != nil || got.AutomaticUnavailable || len(got.Options) != 0 || got.Token != "" {
		t.Fatalf("one-click default blocked: %+v %v", got, err)
	}
	p.jobs = nil
	req, err := s.CreateRequest(ctx, v, fightClubInput)
	if _, standard := p.jobs["private-west"]; err != nil || req.Status != StatusQueued || !standard || len(p.jobs) != 1 {
		t.Fatalf("automatic submission: %+v %v %v", req, p.jobs, err)
	}
	st.settings.VersionPolicy = nil
	p.jobs = nil
	got, err = s.RequesterOptions(ctx, v, MediaTypeMovie, 551)
	if err != nil || got.AutomaticUnavailable || len(got.Versions) != 0 || p.jobs != nil {
		t.Fatalf("ordinary request loaded version plans: %+v %v", got, err)
	}
}

func TestVersionApprovalPrecedence(t *testing.T) {
	server := Settings{RequestsEnabled: true, GlobalAutoApprovalEnabled: true, VersionPolicy: &VersionPolicy{
		Standard: VersionRule{Allowed: new(true), RequireApproval: new(false)},
		UHD:      VersionRule{Allowed: new(true), RequireApproval: new(true)},
	}}
	automaticStandard := &VersionPolicy{Standard: VersionRule{RequireApproval: new(false)}}
	for _, tc := range []struct {
		name                      string
		group                     *GroupLimit
		account                   *UserLimit
		standardManual, uhdManual bool
	}{
		{name: "group manual", group: &GroupLimit{ApprovalMode: ApprovalModeManual}, standardManual: true, uhdManual: true},
		{name: "account manual", account: &UserLimit{ApprovalMode: ApprovalModeManual}, standardManual: true, uhdManual: true},
		{name: "account manual over group version", group: &GroupLimit{VersionPolicy: automaticStandard}, account: &UserLimit{ApprovalMode: ApprovalModeManual}, standardManual: true, uhdManual: true},
		{name: "group automatic keeps explicit review", group: &GroupLimit{ApprovalMode: ApprovalModeAuto}, uhdManual: true},
		{name: "account automatic keeps explicit review", account: &UserLimit{ApprovalMode: ApprovalModeAuto}, uhdManual: true},
		{name: "same layer explicit exception", account: &UserLimit{ApprovalMode: ApprovalModeManual, VersionPolicy: automaticStandard}, uhdManual: true},
		{name: "narrower explicit exception", group: &GroupLimit{ApprovalMode: ApprovalModeManual}, account: &UserLimit{VersionPolicy: automaticStandard}, uhdManual: true},
		{name: "account overrides ordinary group setting", group: &GroupLimit{ApprovalMode: ApprovalModeManual}, account: &UserLimit{ApprovalMode: ApprovalModeAuto}, uhdManual: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := LayeredPolicy(server, true, tc.group, tc.account, false).Versions
			if v.Standard.RequireApproval != tc.standardManual || v.UHD.RequireApproval != tc.uhdManual {
				t.Fatalf("resolved version permissions: %+v", v)
			}
		})
	}
}

func TestVersionProfiles(t *testing.T) {
	s, st, _ := versionsFixture()
	st.integrations[0].RequestOptions = map[string]string{"profile_id": "requester"}
	st.integrations[1].RequestOptions = nil
	ctx := t.Context()
	v := Viewer{UserID: 1, ProfileID: "profile"}
	out, err := s.RequesterOptions(ctx, v, MediaTypeMovie, 550)
	if err != nil || len(out.Versions) != 3 {
		t.Fatalf("versions: %+v %v", out, err)
	}
	both := out.Versions[2]
	if len(both.Options) != 1 || both.Options[0].Destination != "Standard" {
		t.Fatalf("single editable field must identify which of the two copies it changes: %+v", both)
	}

	if len(both.Profiles) != 2 || both.Profiles[0].Version != "standard" || !both.Profiles[0].Editable ||
		both.Profiles[1] != (RequestProfile{Version: "uhd", Label: "Balanced"}) || both.Options[0].Version != "standard" {
		t.Fatalf("wrong profile for locked 4K copy: %+v", both)
	}

	input := fightClubInput
	input.Intent = &CreateVersionIntent{Version: 1, Selection: "both", Offer: both.Token}
	input.OptionsOffer = both.Token
	input.Options = map[string]string{both.Options[0].Key: both.Options[0].Choices[1].Value}
	req, err := s.CreateRequest(ctx, v, input)
	if err != nil {
		t.Fatal(err)
	}
	admin := Viewer{UserID: 2, IsAdmin: true}
	if len(req.RequesterChoices.Choices) != 1 || req.RequesterChoices.Choices[0].Version != "standard" {
		t.Fatalf("missing version in saved profile: %+v", req.RequesterChoices)
	}
	review, err := s.ApproverOptions(ctx, admin, req.ID)
	if err != nil || len(review.Options) != 0 || len(review.Profiles) != 2 || review.Profiles[0] != (RequestProfile{Version: "standard", Label: "Small", SelectedBy: "requester"}) || review.Profiles[1] != both.Profiles[1] {
		t.Fatalf("admin must see requester selection and locked profile: %+v %v", review, err)
	}
	edit, err := s.PendingOptions(ctx, v, req.ID)
	if err != nil || len(edit.Profiles) != 2 || !edit.Profiles[0].Editable || edit.Profiles[1] != both.Profiles[1] || len(edit.Options) != 1 || edit.Options[0].Default != edit.Options[0].Choices[1].Value {
		t.Fatalf("owner cannot edit the selected version: %+v %v", edit, err)
	}
}

func TestMandatoryProfiles(t *testing.T) {
	s, st, _ := versionsFixture()
	st.integrations[1].RequestOptions = nil
	st.routes[0].Actions[1].ExplicitOnly = false
	st.routes[0].Actions[1].Required = true
	s.SetEntitlementResolver(fixedCeiling{q: "2160p"})
	v := Viewer{UserID: 1, ProfileID: "profile"}
	out, err := s.RequesterOptions(t.Context(), v, MediaTypeMovie, 550)
	if err != nil || len(out.Versions) != 3 {
		t.Fatalf("missing versions: %+v %v", out, err)
	}
	for _, o := range []VersionOffer{out.Versions[0], {Options: out.Options, Profiles: out.Profiles}} {
		if len(o.Options) != 2 || o.Options[0].Version != "standard" || o.Options[1].Version != "standard" || len(o.Profiles) != 2 || o.Profiles[1].Label != "Balanced" {
			t.Fatalf("missing mandatory profiles: %+v", o)
		}
	}
}

func TestLockedProfileDisplayDoesNotAuthorizeOrExposeSettings(t *testing.T) {
	s, st, p := versionsFixture()
	st.integrations[0].RequestOptions = nil
	st.integrations[1].RequestOptions = nil
	st.integrations[0].Name = "Balanced"
	st.integrations[1].APIKeyRef = "Balanced"
	v := Viewer{UserID: 1, ProfileID: "profile"}
	out, err := s.RequesterOptions(t.Context(), v, MediaTypeMovie, 550)
	if err != nil || len(out.Versions) != 3 {
		t.Fatalf("locked versions: %+v %v", out, err)
	}
	both := out.Versions[2]
	if len(both.Profiles) != 2 || len(both.Options) != 0 || both.Profiles[0].Label != "" || both.Profiles[1].Label != "" {
		t.Fatalf("display leaked private setting: %+v", both)
	}
	p.offline = true
	refreshed, err := s.RequesterOptions(t.Context(), v, MediaTypeMovie, 550)
	if err != nil || len(refreshed.Versions) != 3 || refreshed.Versions[2].Token != both.Token {
		t.Fatalf("locked lookup changed authority: %+v %v", refreshed, err)
	}
}

func TestAutomaticLockedProfileOutage(t *testing.T) {
	s, st, provider := versionsFixture()
	st.settings.VersionPolicy = nil
	st.integrations[1].RequestOptions = nil
	st.routes[0].Actions[1].ExplicitOnly = false
	st.routes[0].Actions[1].Required = true
	s.SetEntitlementResolver(fixedCeiling{q: "2160p"})
	v := Viewer{UserID: 1, ProfileID: "profile"}
	out, err := s.RequesterOptions(t.Context(), v, MediaTypeMovie, 550)
	if err != nil || len(out.Options) != 2 || len(out.Profiles) != 2 {
		t.Fatalf("missing automatic pair: %+v %v", out, err)
	}
	provider.offlineConnection = st.integrations[1].ID
	input := fightClubInput
	input.OptionsOffer = out.Token
	input.Options = map[string]string{out.Options[0].Key: out.Options[0].Default}
	req, err := s.CreateRequest(t.Context(), v, input)
	if err != nil || req.Status != StatusPending {
		t.Fatalf("locked profile lookup invalidated selection: %+v %v", req, err)
	}
	review, err := s.ApproverOptions(t.Context(), Viewer{UserID: 2, IsAdmin: true}, req.ID)
	if err != nil || len(review.Profiles) != 2 || review.Profiles[1] != (RequestProfile{Version: "uhd"}) {
		t.Fatalf("missing server default: %+v %v", review, err)
	}
}

func TestStandardAutomaticProfiles(t *testing.T) {
	s, st, provider := versionsFixture()
	s.store.(*previewActivationStore).settings.Mode = RoutingStandard
	st.routes = nil
	st.settings.VersionPolicy = nil
	for i := range st.integrations {
		st.integrations[i].PluginID = "silo.requests.arr"
		st.integrations[i].PluginConfig = map[string]any{configServiceKind: kindRadarr, configIs4K: i == 1}
	}
	st.integrations[1].RequestOptions = nil
	v := Viewer{UserID: 1, ProfileID: "profile"}
	out, err := s.RequesterOptions(t.Context(), v, MediaTypeMovie, 550)
	if err != nil || len(out.Options) != 2 || len(out.Profiles) != 0 || out.Options[0].Version != "" {
		t.Fatalf("HD-only route advertised another copy: %+v %v", out, err)
	}
	st.settings.ForceDualQuality = true
	out, err = s.RequesterOptions(t.Context(), v, MediaTypeMovie, 550)
	if err != nil || len(out.Options) != 2 || len(out.Profiles) != 2 || out.Options[0].Version != "standard" || !out.Profiles[0].Editable || out.Profiles[1] != (RequestProfile{Version: "uhd", Label: "Balanced"}) {
		t.Fatalf("missing Standard routing profile pair: %+v %v", out, err)
	}
	provider.offlineConnection = st.integrations[1].ID
	input := fightClubInput
	input.OptionsOffer = out.Token
	input.Options = map[string]string{out.Options[0].Key: out.Options[0].Default}
	req, err := s.CreateRequest(t.Context(), v, input)
	if err != nil || len(req.RequesterChoices.Choices) != 1 || req.RequesterChoices.Choices[0].Version != "standard" {
		t.Fatalf("locked 4K should not affect the HD selection: %+v %v", req, err)
	}
}

func TestNoCompatibleProfile(t *testing.T) {
	s, st, provider := versionsFixture()
	v := Viewer{UserID: 1, ProfileID: "profile"}
	out, err := s.RequesterOptions(t.Context(), v, MediaTypeMovie, 550)
	if err != nil || len(out.Versions) != 3 {
		t.Fatalf("versions: %+v %v", out, err)
	}
	previous := out.Versions[1]
	provider.noProfilesFor = "4k"
	out, err = s.RequesterOptions(t.Context(), v, MediaTypeMovie, 550)
	if err != nil || len(out.Versions) != 1 || out.Versions[0].Selection != "standard" || out.AutomaticUnavailable {
		t.Fatalf("unusable 4K should not be offered: %+v %v", out, err)
	}
	input := fightClubInput
	input.Intent = &CreateVersionIntent{Version: 1, Selection: "uhd", Offer: previous.Token}
	if _, err := s.CreateRequest(t.Context(), v, input); !errors.Is(err, errUnavailableVersion) {
		t.Fatalf("expired 4K offer: %v", err)
	}
	provider.noProfilesFor = "regular"
	out, err = s.RequesterOptions(t.Context(), v, MediaTypeMovie, 550)
	if err != nil || !out.AutomaticUnavailable || len(out.Options) != 0 || len(out.Versions) != 1 || out.Versions[0].Selection != "uhd" {
		t.Fatalf("automatic unavailable: %+v %v", out, err)
	}
	st.integrations[0].RequestOptions = nil
	out, err = s.RequesterOptions(t.Context(), v, MediaTypeMovie, 550)
	if err != nil || len(out.Versions) != 3 || out.AutomaticUnavailable {
		t.Fatalf("locked fallback: %+v %v", out, err)
	}
}

func TestNoCompatibleProfileWithoutOffer(t *testing.T) {
	for _, source := range []Source{SourceDirect, SourceWatchlist} {
		t.Run(string(source), func(t *testing.T) {
			s, st, provider := versionsFixture()
			st.settings.GlobalAutoApprovalEnabled = true
			provider.noProfilesFor = "regular"
			input := fightClubInput
			input.Source = source
			req, err := s.CreateRequest(t.Context(), testViewer(1), input)
			if err != nil || req.Status != StatusPending || req.LastError != reviewChoices || len(req.Targets) != 0 || len(provider.jobs) != 0 {
				t.Fatalf("expected manual review without orders, got %+v, %v, jobs %v", req, err, provider.jobs)
			}
		})
	}
}
