package requests

import (
	"cmp"
	"context"
	"errors"
	"testing"

	v1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/fulfillment"
	"google.golang.org/grpc"
)

type roleRouter struct {
	*optionPlanner
	profileKey     string
	dropFolderRole bool
	replaceResult  bool
	approverOnly   bool
}

func (r *roleRouter) DescribeConnection(ctx context.Context, req *v1.DescribeConnectionRequest, opts ...grpc.CallOption) (*v1.DescribeConnectionResponse, error) {
	if req.Host == nil || req.Action != nil && req.Action.ResultId != "original" {
		return nil, errPlanUnavailable
	}
	d, err := r.optionPlanner.DescribeConnection(ctx, req, opts...)
	if err != nil {
		return nil, err
	}
	key := cmp.Or(r.profileKey, "preset")
	d.RequesterFields[0].Key = key
	d.RequesterFields[1].Key = "shelf"
	d.RequesterFields[1].Options[0].Label = "Private films"
	d.RouteFields = []*v1.AdminFormField{d.RequesterFields[0]}
	d.FieldRoles = map[string]string{key: fulfillment.FieldRoleProfile, "shelf": fulfillment.FieldRoleFolder}
	if r.approverOnly {
		d.RequesterFields = d.RequesterFields[1:]
	}
	if req.Action != nil && r.dropFolderRole {
		delete(d.FieldRoles, "shelf")
	}
	if req.Action != nil && r.replaceResult {
		d.Variants = []*v1.FulfillmentVariant{{Id: "regular", ResultId: "different"}}
	}
	return d, nil
}

func (*roleRouter) ValidateDestination(_ context.Context, req *v1.ValidateDestinationRequest, _ ...grpc.CallOption) (*v1.ValidateDestinationResponse, error) {
	if req.Host == nil || req.Action.GetResultId() != "original" {
		return nil, errPlanUnavailable
	}
	return &v1.ValidateDestinationResponse{}, nil
}

func TestDeclaredFieldRoles(t *testing.T) {
	s, st, p := optionFixture()
	r := &roleRouter{optionPlanner: p}
	p.variants[0].ResultId = "original"
	s.SetRouterProvider(resultProvider{groupingProvider{orderProvider{&fakeRouterProvider{}, p.samplePlanner}, r}})
	st.integrations = st.integrations[:1]
	st.routes[0].Actions = st.routes[0].Actions[:1]
	in := &st.integrations[0]
	in.RequestOptions = map[string]string{"preset": choiceBoth, "shelf": choiceRequester}
	ctx := t.Context()
	d, err := s.DescribeIntegration(ctx, routeAdmin, *in, MediaTypeMovie)
	if err != nil || len(d.ProfileCatalogs) != 1 {
		t.Fatalf("profile role missing from admin catalog: %+v %v", d, err)
	}
	in.ProfilePolicies = map[string]ProfilePolicy{"movie:regular": {Source: d.ProfileCatalogs[0].Source, Default: "9", Allowed: []string{"9"}}}
	a := &st.routes[0].Actions[0]
	a.Overrides = map[string]any{"preset": "7"}
	if s.validateRoute(ctx, &st.routes[0]) == nil {
		t.Fatal("route overrode the permitted profile")
	}
	a.Overrides["preset"] = "9"
	if err := s.validateRoute(ctx, &st.routes[0]); err != nil {
		t.Fatal(err)
	}
	viewer := Viewer{UserID: 1, ProfileID: "profile"}
	offer, err := s.RequesterOptions(ctx, viewer, MediaTypeMovie, 550)
	if err != nil || len(offer.Options) != 2 || !offer.Options[0].SingleProfile || offer.Options[0].Choices[0].Label != "Small" {
		t.Fatalf("profile policy ineffective: %+v %v", offer, err)
	}
	if got := offer.Options[1].Choices[1].Label; got != "Folder 2" {
		t.Fatalf("private folder label exposed: %q", got)
	}
	// A pending choice from a provider that treated preset as a generic
	// field cannot silently become the order's quality profile.
	old := Request{ID: "pending", MediaType: MediaTypeMovie, TMDBID: 550, RequestedByUserID: viewer.UserID, RequestedByProfileID: viewer.ProfileID}
	old.RequesterChoices = RequesterChoices{IntegrationID: in.ID, Choices: []RequesterChoice{{Key: "preset", Value: "9"}}}
	if _, _, err := s.selectOptions(ctx, old, viewer, false, "", nil); err == nil {
		t.Fatal("a legacy value changed roles without review")
	}
	r.dropFolderRole = true
	if _, err := s.RequesterOptions(ctx, viewer, MediaTypeMovie, 550); err == nil {
		t.Fatal("a dynamic option lookup dropped the declared folder role")
	}
	r.dropFolderRole, r.replaceResult = false, true
	if _, err := s.RequesterOptions(ctx, viewer, MediaTypeMovie, 550); err == nil {
		t.Fatal("a dynamic option lookup changed the requested result")
	}
	r.replaceResult, r.approverOnly = false, true
	d, err = s.DescribeIntegration(ctx, routeAdmin, *in, MediaTypeMovie)
	if err != nil || len(d.ProfileCatalogs) != 1 {
		t.Fatalf("approver-only profile has no admin policy catalog: %v", err)
	}
}

func TestProfilePolicyAfterProviderUpgrade(t *testing.T) {
	for capability, key := range map[string]string{"arr": "quality_profile_id", "seerr": "profile_id"} {
		t.Run(capability, func(t *testing.T) {
			s, st, p := optionFixtureFor("silo.requests." + capability)
			st.integrations, st.routes = st.integrations[:1], nil
			in := &st.integrations[0]
			in.CapabilityID = capability
			in.RequestOptions = map[string]string{key: choiceRequester}
			policy := ProfilePolicy{Source: profileSource(*in, p.version), Default: "9", Allowed: []string{"9"}}
			in.ProfilePolicies = map[string]ProfilePolicy{"movie:regular": policy}

			// The same downstream server now publishes results and field roles.
			p.variants[0].ResultId = "original"
			r := &roleRouter{optionPlanner: p, profileKey: key}
			s.SetRouterProvider(resultProvider{groupingProvider{orderProvider{&fakeRouterProvider{}, p.samplePlanner}, r}})
			ctx := t.Context()
			desc, err := s.DescribeIntegration(ctx, routeAdmin, *in, MediaTypeMovie)
			if err != nil || !desc.acceptsProfilePolicy("movie:regular", policy) {
				t.Errorf("unchanged profile restriction cannot be saved: %v", err)
			}
			viewer := Viewer{UserID: 1, ProfileID: "viewer"}
			offer, err := s.RequesterOptions(ctx, viewer, MediaTypeMovie, 550)
			if err != nil || len(offer.Options) != 1 || !offer.Options[0].SingleProfile || offer.Options[0].Choices[0].Label != "Small" {
				t.Errorf("lost the saved profile restriction: %+v, %v", offer.Options, err)
			}
			r.profileKey = "preset"
			if _, err := s.RequesterOptions(ctx, viewer, MediaTypeMovie, 550); !errors.Is(err, errStaleOptions) {
				t.Fatalf("profile policy transferred to a different field: %v", err)
			}
		})
	}
}

func TestProfileSelectionPolicy(t *testing.T) {
	s, st, p := optionFixture()
	ctx := t.Context()
	viewer := Viewer{UserID: 1, ProfileID: "profile"}
	old, err := s.RequesterOptions(ctx, viewer, MediaTypeMovie, 550)
	if err != nil {
		t.Fatal(err)
	}
	st.integrations[0].ProfilePolicies = map[string]ProfilePolicy{"movie:regular": {Allowed: []string{"9"}, Default: "9", Source: profileSource(st.integrations[0], p.version)}}
	offer, err := s.RequesterOptions(ctx, viewer, MediaTypeMovie, 550)
	if err != nil || len(offer.Options) != 4 {
		t.Fatalf("offer %+v %v", offer, err)
	}
	first := offer.Options[0]
	if !first.SingleProfile || len(first.Choices) != 1 || first.Choices[0].Label != "Small" || first.Default != first.Choices[0].Value || len(offer.Options[2].Choices) != 2 {
		t.Fatalf("wrong selection scope: %+v", offer.Options)
	}
	input := fightClubInput
	input.OptionsOffer = old.Token
	input.Options = map[string]string{old.Options[0].Key: old.Options[0].Default}
	if _, err := s.CreateRequest(ctx, viewer, input); err == nil {
		t.Fatal("old unrestricted profile accepted")
	}
	req, err := s.CreateRequest(ctx, viewer, fightClubInput)
	if err != nil {
		t.Fatal(err)
	}
	admin := Viewer{UserID: 2, IsAdmin: true}
	approval, err := s.ApproverOptions(ctx, admin, req.ID)
	if err != nil || len(approval.Options) != 2 || !approval.Options[0].SingleProfile {
		t.Fatalf("unrestricted approval %+v %v", approval, err)
	}
	if _, err := s.Approve(ctx, admin, req.ID); err != nil {
		t.Fatal(err)
	}
	if p.jobs["private-west"] != "9" || p.jobs["private-east"] != "" {
		t.Fatalf("default bypass: %v", p.jobs)
	}
}

func TestProfilePolicySave(t *testing.T) {
	s, st, p := optionFixture()
	ctx := t.Context()
	admin := Viewer{UserID: 1, IsAdmin: true}
	in := st.integrations[0]
	d, err := s.DescribeIntegration(ctx, admin, in, MediaTypeMovie)
	if err != nil || len(d.ProfileCatalogs) != 1 {
		t.Fatalf("catalog: %v %v", d, err)
	}
	c := d.ProfileCatalogs[0]
	if c.MediaType != "movie" || c.VariantID != "regular" || len(c.Profiles) != 2 || c.Default != "7" || c.Source == "" {
		t.Fatalf("invalid catalog: %+v", c)
	}
	in.ProfilePolicies = map[string]ProfilePolicy{}
	for _, invalid := range []ProfilePolicy{
		{Allowed: []string{"9"}, Default: "7", Source: c.Source},
		{Allowed: []string{"9", "9"}, Default: "9", Source: c.Source},
		{Allowed: []string{"7", "32"}, Default: "7", Source: c.Source},
		{Allowed: []string{"7"}, Default: "7", Source: "stale"},
	} {
		in.ProfilePolicies["movie:regular"] = invalid
		if _, err := s.UpdateIntegration(ctx, admin, in); err == nil {
			t.Fatalf("accepted invalid list %+v", invalid)
		}
	}
	in.ProfilePolicies["movie:regular"] = ProfilePolicy{Allowed: []string{"9"}, Default: "9", Source: c.Source}
	if _, err := s.UpdateIntegration(ctx, admin, in); err != nil {
		t.Fatal(err)
	}
	p.version = "different server with same profile IDs"
	if _, err := s.RequesterOptions(ctx, Viewer{UserID: 1, ProfileID: "profile"}, MediaTypeMovie, 550); err == nil {
		t.Fatal("reused profile on changed destination")
	}
}

func TestRouteProfileRestrictions(t *testing.T) {
	s, st, p := optionFixture()
	ctx := t.Context()
	admin := Viewer{UserID: 1, IsAdmin: true}
	for i := range st.integrations {
		st.integrations[i].RequestOptions = nil
	}
	west := st.integrations[0]
	source := profileSource(west, p.version)
	rule := &st.routes[0]
	rule.Actions[0].ProfilePolicy = &ProfilePolicy{Allowed: []string{"9"}, Default: "9", Source: source}
	if err := s.validateRoute(ctx, rule); err != nil {
		t.Fatal(err)
	}
	req, err := s.CreateRequest(ctx, Viewer{UserID: 1, ProfileID: "profile"}, fightClubInput)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Approve(ctx, admin, req.ID); err != nil {
		t.Fatal(err)
	}
	if p.jobs["private-west"] != "9" || p.jobs["private-east"] != "" {
		t.Fatalf("locked rule bypassed: %v", p.jobs)
	}
	west.ProfilePolicies = map[string]ProfilePolicy{"movie:regular": {Allowed: []string{"7"}, Default: "7", Source: source}}
	if _, err := s.UpdateIntegration(ctx, admin, west); err == nil {
		t.Fatal("server disabled the route default")
	}
	st.integrations[0] = west
	if err := s.validateRoute(ctx, rule); err == nil {
		t.Fatal("route widened the server list")
	}
	rule.Actions[0].ProfilePolicy = nil
	rule.Actions[0].Overrides = map[string]any{"profile_id": 9}
	if _, err := s.UpdateIntegration(ctx, admin, west); err == nil {
		t.Fatal("server retained a conflicting override")
	}
	fc, err := s.newFulfillContext(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = s.planOrders(ctx, *req, fc); err == nil {
		t.Fatal("replanning bypassed the server restriction")
	}
}

func TestProfilePolicyActionSource(t *testing.T) {
	s, st, p := optionFixture()
	ctx := t.Context()
	rule := &st.routes[0]
	west := st.integrations[0]
	p.alternateSource = true
	west.ProfilePolicies = map[string]ProfilePolicy{"movie:regular": {Allowed: []string{"7"}, Default: "7", Source: profileSource(west, p.version)}}
	st.integrations[0] = west
	rule.Actions[0].Overrides = map[string]any{"backend": "same"}
	if err := s.validateRoute(ctx, rule); err != nil {
		t.Fatalf("same server on rule save: %v", err)
	}
	// Existing rows identify their owner. The editor sends only the
	// installation and capability, so it must use the installed identity.
	other := west
	other.PluginID = "example.other"
	if err := s.checkProfileSource(ctx, other, rule.MediaType, rule.Actions[0]); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("probed an inconsistent owner: %v", err)
	}
	west.PluginID = ""
	if _, err := s.UpdateIntegration(ctx, routeAdmin, west); err != nil {
		t.Fatalf("same server on integration save: %v", err)
	}
	rule.Actions[0].Overrides = map[string]any{"backend": "other"}
	requireSourceError := func(err error) {
		t.Helper()
		var validation *ValidationError
		if !errors.As(err, &validation) || validation.FieldErrors["profile_policies"] == "" {
			t.Fatalf("expected profile source validation error, got %v", err)
		}
	}
	requireSourceError(s.validateRoute(ctx, rule))
	_, err := s.UpdateIntegration(ctx, routeAdmin, west)
	requireSourceError(err)
}

func TestRestrictedAutomaticSubmissionWaitsForPlanning(t *testing.T) {
	s, st, p := optionFixture()
	ctx := t.Context()
	st.integrations = st.integrations[:1]
	in := &st.integrations[0]
	in.RequestOptions = nil
	in.ProfilePolicies = map[string]ProfilePolicy{"movie:regular": {Allowed: []string{"9"}, Default: "9", Source: profileSource(*in, p.version)}}
	st.routes = nil
	req, err := s.CreateRequest(ctx, Viewer{UserID: 1, ProfileID: "profile"}, fightClubInput)
	if err != nil {
		t.Fatal(err)
	}
	approved, err := st.SavePending(ctx, *req, StatusApproved, routeAdmin, req.RequesterChoices, false)
	if err != nil {
		t.Fatal(err)
	}
	activation := s.store.(*previewActivationStore)
	activation.settings.PlanMovies = false
	if change, err := s.reconcileRequest(ctx, *approved, nil, false); err != nil || change != reconcileSkipped {
		t.Fatalf("restriction bypassed via legacy routing: %v %v", change, err)
	}
	activation.settings.PlanMovies = true
	if change, err := s.reconcileRequest(ctx, *approved, nil, false); err != nil || change != reconcileSubmitted || p.jobs[in.ID] != "9" {
		t.Fatalf("resumed with wrong policy: %v %v %+v", change, err, p.jobs)
	}
}

func TestPendingVersionCanRecoverAfterProfileRestriction(t *testing.T) {
	s, st, p := versionsFixture()
	ctx := t.Context()
	v := Viewer{UserID: 1, ProfileID: "profile"}
	got, err := s.RequesterOptions(ctx, v, MediaTypeMovie, 550)
	if err != nil || len(got.Versions) != 3 {
		t.Fatalf("offers: %v %v", got, err)
	}
	offer := got.Versions[1]
	input := fightClubInput
	input.Intent = &CreateVersionIntent{Version: 1, Selection: "uhd", Offer: offer.Token}
	input.Options = map[string]string{offer.Options[0].Key: offer.Options[0].Default}
	req, err := s.CreateRequest(ctx, v, input)
	if err != nil {
		t.Fatal(err)
	}
	st.routes[0].Actions[1].ProfilePolicy = &ProfilePolicy{Allowed: []string{"9"}, Default: "9", Source: profileSource(st.integrations[1], p.version)}
	st.routes[0].Revision++
	if _, err = s.Approve(ctx, routeAdmin, req.ID); err == nil {
		t.Fatal("approved a removed profile")
	}
	approval, err := s.ApproverOptions(ctx, routeAdmin, req.ID)
	if err != nil || len(approval.Options) != 1 || len(approval.Options[0].Choices) != 1 || !approval.ReviewRequired {
		t.Fatalf("cannot review expired profile: %+v %v", approval, err)
	}
	f := approval.Options[0]
	if _, err = s.ApproveWithOptions(ctx, routeAdmin, req.ID, approval.Token, map[string]string{f.Key: f.Choices[0].Value}); err != nil || p.jobs["private-east"] != "9" {
		t.Fatalf("updated approval: %v %v", p.jobs, err)
	}
}

func TestProfilePolicyRequiresActivePlanning(t *testing.T) {
	s, st, p := optionFixture()
	ctx := t.Context()
	activation := s.store.(*previewActivationStore)
	activation.settings.PlanMovies = false
	activation.settings.PlanSeries = true
	in := st.integrations[0]
	policy := ProfilePolicy{Allowed: []string{"7", "9"}, Default: "7", Source: profileSource(in, p.version)}
	in.ProfilePolicies = map[string]ProfilePolicy{"movie:regular": policy}
	reject := func(err error) {
		t.Helper()
		var v *ValidationError
		if !errors.As(err, &v) || v.FieldErrors["profile_policies"] == "" {
			t.Fatalf("expected profile validation while paused: %v", err)
		}
	}
	_, err := s.UpdateIntegration(ctx, routeAdmin, in)
	reject(err)
	_, err = s.CreateIntegration(ctx, routeAdmin, in)
	reject(err)
	activation.settings.PlanMovies = true
	if _, err := s.UpdateIntegration(ctx, routeAdmin, in); err != nil {
		t.Fatal(err)
	}
	activation.settings.PlanMovies = false
	in.Name = "Renamed"
	if _, err := s.UpdateIntegration(ctx, routeAdmin, in); err != nil {
		t.Fatalf("unchanged list: %v", err)
	}
	policy.Default = "9"
	in.ProfilePolicies = map[string]ProfilePolicy{"movie:regular": policy}
	_, err = s.UpdateIntegration(ctx, routeAdmin, in)
	reject(err)
	in.ProfilePolicies = nil
	if _, err := s.UpdateIntegration(ctx, routeAdmin, in); err != nil {
		t.Fatalf("old editor: %v", err)
	}
	in.ProfilePolicies = map[string]ProfilePolicy{}
	if _, err := s.UpdateIntegration(ctx, routeAdmin, in); err != nil {
		t.Fatalf("clear: %v", err)
	}
}

func TestPausedProfileRestrictionsOnlyHoldAffectedDestinations(t *testing.T) {
	st := routingStore(capturedFacts(RoutingFacts{Anime: true}))
	st.integrations[0].ProfilePolicies = map[string]ProfilePolicy{"movie:standard": {Allowed: []string{"7"}, Default: "7", Source: "west"}}
	s, router := newRoutedService(st)
	s.SetEntitlementResolver(fixedCeiling{q: "1080p"})
	ctx := t.Context()
	req := *st.requests["r1"]
	if _, err := s.submitApprovedRequest(ctx, req, Viewer{}, nil); err != nil || len(router.fulfillLog) != 1 || router.fulfillLog[0].conns[0].ID != "radarr-anime" {
		t.Fatalf("unrelated restriction stopped anime: %v %v", router.fulfillLog, err)
	}
	req.ID = "regular"
	req.RoutingFacts = capturedFacts(RoutingFacts{})
	req.IsAnime = false
	st.requests[req.ID] = &req
	if _, err := s.submitApprovedRequest(ctx, req, Viewer{}, nil); err != nil || len(router.fulfillLog) != 1 || st.requests[req.ID].SubmitAttempts != 0 {
		t.Fatalf("restricted fallback sent or consumed retry: %v %v", router.fulfillLog, err)
	}
}

func TestLegacyProfilePolicySource(t *testing.T) {
	for _, variant := range []string{legacyStandardSlot, versionUHD} {
		t.Run(variant, func(t *testing.T) {
			s, st, p := optionFixture()
			ctx := t.Context()
			p.alternateSource = true
			p.variants[0].Id = variant
			p.variants[0].Is_4K = variant == versionUHD
			west := st.integrations[0]
			west.ProfilePolicies = map[string]ProfilePolicy{"movie:" + variant: {Allowed: []string{"7"}, Default: "7", Source: profileSource(west, p.version)}}
			st.integrations[0] = west
			r := &st.routes[0]
			r.Actions = nil
			r.HD.IntegrationID = st.integrations[1].ID
			dest := &r.HD
			if variant == versionUHD {
				dest = &r.UHD
			}
			dest.IntegrationID = west.ID
			dest.Overrides = map[string]any{"backend": "same"}
			if err := s.validateRoute(ctx, r); err != nil {
				t.Fatalf("same source: %v", err)
			}
			dest.Overrides["backend"] = "other"
			if err := s.validateRoute(ctx, r); err == nil {
				t.Fatal("route allowed a different source")
			}
			if _, err := s.UpdateIntegration(ctx, routeAdmin, west); err == nil {
				t.Fatal("server allowed a different source")
			}
		})
	}
}

func TestDelegatedProfilePolicyDatabase(t *testing.T) {
	repo, pool := routerRebindRepository(t)
	ctx := t.Context()
	installRouterPlugin(t, pool, 1, "silo.requests.seerr", "seerr")
	insertRouterServer(t, repo, "primary", "seerr", 1)
	insertRouterServer(t, repo, "second", "seerr", 1)
	if _, err := pool.Exec(ctx, `INSERT INTO request_routing(mode,plan_movies) VALUES ('advanced',true)`); err != nil {
		t.Fatal(err)
	}
	in, err := repo.GetIntegration(ctx, "second")
	if err != nil {
		t.Fatal(err)
	}
	in.PluginConfig = map[string]any{"is_4k": true, "supports_4k": true}
	if _, err = repo.UpdateIntegrationConditional(ctx, *in, -1); err != nil {
		t.Fatal(err)
	}
	in.ProfilePolicies = map[string]ProfilePolicy{"movie:uhd": {Allowed: []string{"7"}, Default: "7", Source: "second"}}
	for _, mode := range []RoutingMode{RoutingStandard, RoutingAdvanced} {
		if _, err := repo.UpdateRoutingModeConditional(ctx, mode, -1); err != nil {
			t.Fatal(err)
		}
		var validation *ValidationError
		if _, err := repo.UpdateIntegrationConditional(ctx, *in, -1); !errors.As(err, &validation) {
			t.Errorf("accepted a restricted destination under %s delegation: %v", mode, err)
		}
	}
	route := Route{ID: "fallback-movie", Name: "Default", MediaType: MediaTypeMovie, Enabled: true, IsFallback: true, HD: RouteDestination{IntegrationID: "primary"}, UHD: RouteDestination{IntegrationID: "second"}}
	if _, err := repo.SaveRouteConditional(ctx, route, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.UpdateIntegrationConditional(ctx, *in, -1); err != nil {
		t.Fatalf("explicit routing: %v", err)
	}
	if _, err := repo.UpdateRoutingModeConditional(ctx, RoutingStandard, -1); err == nil {
		t.Fatal("delegation resumed with profile restrictions")
	}
	// Removing the sole Radarr also removes its fallback. That must not
	// return the remaining Seerr connections to delegated routing.
	installRouterPlugin(t, pool, 2, "silo.requests.arr", "arr")
	radarr, err := repo.SaveIntegrationWithDefaults(ctx, Integration{ID: "radarr", Name: "Radarr", Enabled: true, CapabilityID: "arr", InstallationID: new(2), PluginConfig: map[string]any{"service_kind": "radarr"}}, true)
	if err != nil {
		t.Fatal(err)
	}
	route.HD.IntegrationID = radarr.ID
	route.UHD = RouteDestination{}
	if _, err := repo.SaveRouteConditional(ctx, route, -1); err != nil {
		t.Fatal(err)
	}
	var validation *ValidationError
	if err := repo.DeleteIntegrationConditional(ctx, radarr.ID, radarr.Revision); !errors.As(err, &validation) {
		t.Fatalf("removed the last explicit destination: %v", err)
	}
	if saved, err := repo.GetRoute(ctx, route.ID); err != nil || saved.HD.IntegrationID != radarr.ID {
		t.Fatalf("fallback not restored: %+v %v", saved, err)
	}
	in.ProfilePolicies = map[string]ProfilePolicy{}
	if _, err := repo.UpdateIntegrationConditional(ctx, *in, -1); err != nil {
		t.Fatal(err)
	}
	if err := repo.DeleteIntegration(ctx, radarr.ID); err != nil {
		t.Fatalf("unrestricted delegation should be possible: %v", err)
	}

}
