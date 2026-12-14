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

func TestVersionPolicyDatabase(t *testing.T) {
	r := editorTestRepository(t)
	ctx := t.Context()
	p := &VersionPolicy{UHD: VersionRule{Allowed: new(true)}}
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
