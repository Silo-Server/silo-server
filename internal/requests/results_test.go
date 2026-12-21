package requests

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"testing"

	v1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/fulfillment"
	"google.golang.org/grpc"

	"github.com/Silo-Server/silo-server/internal/catalog"
)

type resultProvider struct{ groupingProvider }

func (resultProvider) RouterFeatures(context.Context, int, string) (RouterFeatures, error) {
	return RouterFeatures{FulfillmentRevision: 1, SupportsResults: true}, nil
}

type resultPlanner struct{ samplePlanner }

func (p resultPlanner) DescribeConnection(ctx context.Context, in *v1.DescribeConnectionRequest, opts ...grpc.CallOption) (*v1.DescribeConnectionResponse, error) {
	if in.Host == nil {
		return nil, errors.New("host did not negotiate results")
	}
	return p.samplePlanner.DescribeConnection(ctx, in, opts...)
}

func (p resultPlanner) ValidateDestination(_ context.Context, in *v1.ValidateDestinationRequest, _ ...grpc.CallOption) (*v1.ValidateDestinationResponse, error) {
	return &v1.ValidateDestinationResponse{}, fulfillment.ValidateAction(in.Host, in.Action)
}

func (p resultPlanner) Plan(_ context.Context, in *v1.PlanRequest, _ ...grpc.CallOption) (*v1.PlanResponse, error) {
	out := new(v1.PlanResponse)
	for _, a := range in.Actions {
		for _, v := range p.variants {
			if a.VariantId == v.Id {
				out.Jobs = append(out.Jobs, fulfillment.SingleJob(a, v))
			}
		}
	}
	return out, fulfillment.ValidatePlan(in, out)
}

func TestBindProviderResults(t *testing.T) {
	st := newFakeStore()
	desk := routerInst("desk")
	desk.CapabilityID, desk.PluginID = "library", "example.desk"
	st.integrations = []Integration{desk}
	st.routes = []Route{{ID: "fallback-movie", MediaType: MediaTypeMovie, IsFallback: true, Enabled: true, Actions: []RouteAction{
		// The rule kept its original slot name after a change of variant.
		{Slot: legacyStandardSlot, IntegrationID: desk.ID, VariantID: "original", Required: true},
	}}}
	s := newTestService(st)
	s.store = &previewActivationStore{fakeStore: st, settings: RoutingSettings{Mode: RoutingAdvanced, PlanMovies: true}}
	s.SetEntitlementResolver(fixedCeiling{q: "2160p"})
	v := &v1.FulfillmentVariant{Id: "original", ResultId: "film-ja", IsDefault: true, Attributes: &v1.FulfillmentAttributes{Height: 4320, AudioLanguage: "ja"}}
	p := resultPlanner{samplePlanner{variants: []*v1.FulfillmentVariant{v}}}
	s.SetRouterProvider(resultProvider{groupingProvider{orderProvider{&fakeRouterProvider{}, p.samplePlanner}, p}})
	ctx := t.Context()
	req := Request{RequestedByUserID: 1, MediaType: MediaTypeMovie, TMDBID: 550}
	choices, _, err := s.selectOptions(ctx, req, Viewer{UserID: 1}, false, "", nil)
	if err != nil || len(choices.RequiredResults) != 1 || choices.RequiredResults[0].ResultID != "film-ja" {
		t.Fatalf("automatic order lost its binding before approval: %+v, %v", choices, err)
	}
	req.RequesterChoices, req.ID = choices, "ticket"
	fc, err := s.newFulfillContext(ctx)
	if err != nil {
		t.Fatal(err)
	}
	jobs, planned, err := s.planOrders(ctx, req, fc)
	if err != nil || !planned || len(jobs) != 1 {
		t.Fatalf("4320p plan: %+v, %v", jobs, err)
	}
	if choices.AutomaticVersion != versionUHD || selectionVersion(&Request{Targets: jobs}) != choices.AutomaticVersion {
		t.Error("the 4320p job conflicts with its automatic reservation")
	}
	var saved plannedJob
	if err := json.Unmarshal(jobs[0].Job, &saved); err != nil || saved.Job.GetResultId() != v.ResultId || !fulfillment.EqualRequirements(saved.Job.Attributes, v.Attributes) {
		t.Fatalf("wrong result frozen: %+v, %v", saved, err)
	}
	v.Attributes.AudioLanguage = "fr"
	if _, _, err = s.planOrders(ctx, req, fc); !errors.Is(err, errStaleOptions) {
		t.Fatalf("changed the approved language: %v", err)
	}
	v.Attributes.Edition = "extended"
	if _, _, err = s.planOrders(ctx, Request{MediaType: MediaTypeMovie}, fc); err == nil {
		t.Fatal("plan depends on unverifiable edition")
	}
	if _, _, err := s.selectOptions(ctx, Request{RequestedByUserID: 1, MediaType: MediaTypeMovie, TMDBID: 550}, Viewer{UserID: 1}, false, "", nil); err == nil {
		t.Error("recorded an automatic request without the missing provider requirements")
	}
}

func TestIndependentResultSelection(t *testing.T) {
	st := newFakeStore()
	desk := routerInst("desk")
	st.integrations = []Integration{desk}
	st.settings.VersionPolicy = &VersionPolicy{Standard: VersionRule{Allowed: new(true)}}
	s := newTestService(st)
	s.store = &previewActivationStore{fakeStore: st, settings: RoutingSettings{Mode: RoutingAdvanced, PlanMovies: true}}
	v := &v1.FulfillmentVariant{Id: "default", Label: "Original", ResultId: "original", IsDefault: true, Attributes: &v1.FulfillmentAttributes{Height: 1080}}
	p := resultPlanner{samplePlanner{variants: []*v1.FulfillmentVariant{v}}}
	s.SetRouterProvider(resultProvider{groupingProvider{orderProvider{&fakeRouterProvider{}, p.samplePlanner}, p}})
	viewer := Viewer{UserID: 1, ProfileID: "viewer"}
	for _, allowed := range []bool{false, true} {
		v.Requestable = allowed
		offer, err := s.RequesterOptions(t.Context(), viewer, MediaTypeMovie, 550)
		if err != nil || offer.AutomaticUnavailable || (len(offer.Versions) > 0) != allowed {
			t.Errorf("independent selection allowed=%t: automatic unavailable=%t versions=%d err=%v", allowed, offer.AutomaticUnavailable, len(offer.Versions), err)
		}
	}
	// A lower resolution satisfies the legacy Standard tier but does not
	// establish that this provider's exact result is already available.
	files := &selectionCatalog{hd: true}
	files.rows = []catalog.ExternalIDMatchRow{{QueryTMDBID: "550", MediaID: "movie", MatchedProvider: "tmdb"}}
	s.presence = &CatalogPresence{items: files}
	offer, err := s.RequesterOptions(t.Context(), viewer, MediaTypeMovie, 550)
	if err != nil || len(offer.Versions) != 1 {
		t.Fatalf("missing 1080p upgrade: %+v, %v", offer, err)
	}
	input := fightClubInput
	input.Intent = &CreateVersionIntent{Version: 1, Selection: legacyStandardSlot, Offer: offer.Versions[0].Token}
	if _, err := s.CreateRequest(t.Context(), viewer, input); err != nil {
		t.Fatalf("could not request the missing resolution: %v", err)
	}
}

func TestPendingResultVerification(t *testing.T) {
	req := Request{ID: "show", MediaType: MediaTypeSeries, TMDBID: 550, Status: StatusApproved, Outcome: OutcomeActive, Seasons: []int{1},
		SeasonProgress: []SeasonProgress{{Season: 1, SeasonCounts: SeasonCounts{Have: 1, Aired: 1}}}}
	raw := []byte(`{"required_results":[{"plugin_id":"example.desk","capability_id":"library","result_id":"special","attributes":{"future_attribute":"special"}}]}`)
	if err := json.Unmarshal(raw, &req.RequesterChoices); err != nil {
		t.Fatal(err)
	}
	if req.State() == StateAvailable {
		t.Error("season counts alone satisfied a result before planning")
	}
	if stored, err := json.Marshal(req.RequesterChoices); err != nil || !bytes.Contains(stored, []byte("future_attribute")) {
		t.Errorf("lost the original requirement on update: %s, %v", stored, err)
	}
	if sameResults(req.RequesterChoices.RequiredResults, []resultRequirement{{PluginID: "example.desk", CapabilityID: "library", ResultID: "special"}}) {
		t.Error("an unknown requirement became unrestricted on replan")
	}
}

func TestPickProviderResult(t *testing.T) {
	st := newFakeStore()
	// An imported policy must not pair unrelated results such as languages.
	st.settings.ForceDualQuality = true
	in := routerInst("desk")
	in.PluginID, in.CapabilityID = "example.library", "languages"
	in.Name = "French dub" // A connection may be named after the result it supplies.
	st.integrations = []Integration{in}
	s := newTestService(st)
	s.store = &previewActivationStore{fakeStore: st, settings: RoutingSettings{Mode: RoutingStandard, PlanMovies: true}}
	original := &v1.FulfillmentVariant{Id: "original", ResultId: "ja", Label: "Original", Requestable: true, IsDefault: true, Attributes: &v1.FulfillmentAttributes{Height: 1080, AudioLanguage: "ja"}}
	dub := &v1.FulfillmentVariant{Id: "dub", ResultId: "fr", Label: "French dub", Requestable: true, Attributes: &v1.FulfillmentAttributes{Height: 1080, AudioLanguage: "fr"}}
	p := resultPlanner{samplePlanner{variants: []*v1.FulfillmentVariant{original, dub}}}
	s.SetRouterProvider(resultProvider{groupingProvider{orderProvider{&fakeRouterProvider{}, p.samplePlanner}, p}})
	ctx := t.Context()
	viewer := Viewer{UserID: 1, ProfileID: "viewer"}
	ja, fr := resultRef(in, original.ResultId), resultRef(in, dub.ResultId)
	grants := map[string]VersionRule{
		ja: {Allowed: new(true), RequireApproval: new(false)},
		fr: {Allowed: new(true), RequireApproval: new(true)},
	}
	st.settings.VersionPolicy = &VersionPolicy{Results: grants}
	offers := func(count int) []VersionOffer {
		t.Helper()
		got, err := s.RequesterOptions(ctx, viewer, MediaTypeMovie, 550)
		if err != nil || len(got.Versions) != count {
			t.Fatalf("want %d independent results, got %+v, %v", count, got.Versions, err)
		}
		return got.Versions
	}
	versions := offers(2)
	if versions[0].Selection != ja || versions[0].RequiresApproval || versions[1].Selection != fr || versions[1].ResultLabel != "French dub" || !versions[1].RequiresApproval {
		t.Fatalf("wrong version policy: %+v", versions)
	}
	// User-defined slot names do not turn a language into a paired tier.
	s.store.(*previewActivationStore).settings.Mode = RoutingAdvanced
	st.routes = []Route{{ID: "fallback-movie", MediaType: MediaTypeMovie, Enabled: true, IsFallback: true, Actions: []RouteAction{
		{Slot: legacyStandardSlot, IntegrationID: in.ID, VariantID: original.Id, Required: true},
	}}}
	if named := offers(1); named[0].Selection != ja {
		t.Fatalf("lost named language choice: %+v", named)
	}
	s.store.(*previewActivationStore).settings.Mode = RoutingStandard
	st.routes = nil
	input := fightClubInput
	input.Intent = &CreateVersionIntent{Version: 2, Selection: fr, Offer: versions[1].Token}
	dub.Requestable = false
	if _, err := s.CreateRequest(ctx, viewer, input); !errors.Is(err, errUnavailableVersion) {
		t.Fatalf("withdrew offer after discovery: %v", err)
	}
	dub.Requestable = true
	dub.Attributes.AudioLanguage = "de"
	if _, err := s.CreateRequest(ctx, viewer, input); !errors.Is(err, errUnavailableVersion) {
		t.Fatalf("changed the language on a stale offer: %v", err)
	}
	dub.Attributes.AudioLanguage = "fr"
	req, err := s.CreateRequest(ctx, viewer, input)
	if err != nil || req.Status != StatusPending || len(req.RequesterChoices.RequiredResults) != 1 || req.RequesterChoices.RequiredResults[0].ResultID != "fr" {
		t.Fatalf("wrong order: %+v, %v", req, err)
	}
	fc, err := s.newFulfillContext(ctx)
	if err != nil {
		t.Fatal(err)
	}
	jobs, planned, err := s.planOrders(ctx, *req, fc)
	if err != nil || !planned || len(jobs) != 1 || jobs[0].Variant != "French dub" {
		t.Fatalf("explicit order was replaced by the default: %+v, %v", jobs, err)
	}
	delete(grants, fr)
	if !errors.Is(s.recheckRequestAccess(ctx, *req), errUnavailableVersion) {
		t.Fatal("revoked result permission still permitted dispatch")
	}
}

type tierResultPlanner struct{ resultPlanner }

func (p tierResultPlanner) DescribeConnection(ctx context.Context, in *v1.DescribeConnectionRequest, opts ...grpc.CallOption) (*v1.DescribeConnectionResponse, error) {
	d, err := p.resultPlanner.DescribeConnection(ctx, in, opts...)
	if err != nil {
		return nil, err
	}
	if in.Connection.Config.GetFields()[configIs4K].GetBoolValue() {
		d.Variants = d.Variants[1:]
	} else {
		d.Variants = d.Variants[:1]
	}
	return d, nil
}

func TestForcedPairOnOneConnection(t *testing.T) {
	st := newFakeStore()
	in := routerInst("desk")
	in.CapabilityID, in.PluginID = "seerr", "silo.requests.seerr"
	in.PluginConfig = map[string]any{configSupports4K: true}
	st.integrations = []Integration{in}
	st.settings.ForceDualQuality = true
	s := newTestService(st)
	s.store = &previewActivationStore{fakeStore: st, settings: RoutingSettings{Mode: RoutingStandard, PlanMovies: true}}
	p := resultPlanner{samplePlanner{variants: []*v1.FulfillmentVariant{
		{Id: "first", ResultId: "one", Label: "Standard", Requestable: true, IsDefault: true, Attributes: &v1.FulfillmentAttributes{MaxHeight: 2159}},
		{Id: "second", ResultId: "two", Label: "4K", Requestable: true, IsDefault: true, Attributes: &v1.FulfillmentAttributes{Height: 2160}},
	}}}
	s.SetRouterProvider(resultProvider{groupingProvider{orderProvider{&fakeRouterProvider{}, p.samplePlanner}, p}})
	hd, uhd := resultRef(in, "one"), resultRef(in, "two")
	rules := map[string]VersionRule{uhd: {Allowed: new(true)}, hd: {Allowed: new(true), RequireApproval: new(true)}}
	st.settings.VersionPolicy = &VersionPolicy{Results: rules}
	ctx := t.Context()
	viewer := Viewer{UserID: 1, ProfileID: "viewer"}
	options, err := s.RequesterOptions(ctx, viewer, MediaTypeMovie, 550)
	if err != nil || len(options.Versions) != 2 {
		t.Fatalf("missing paired choices: %v %+v", err, options.Versions)
	}
	if len(options.Profiles) != 2 || options.Profiles[0].Version != legacyStandardSlot || options.Profiles[1].Version != versionUHD {
		t.Errorf("automatic profiles lack tier labels: %+v", options.Profiles)
	}
	for _, offer := range options.Versions {
		if !offer.RequiresApproval || len(offer.Includes) != 1 {
			t.Errorf("lost mandatory companion or review: %+v", offer)
		}
	}
	rules[hd] = VersionRule{Allowed: new(false)}
	if got, err := s.RequesterOptions(ctx, viewer, MediaTypeMovie, 550); err != nil || len(got.Versions) != 0 {
		t.Errorf("bypassed companion denial: %+v %v", got.Versions, err)
	}
	st.settings.ForceDualQuality = false
	if got, err := s.RequesterOptions(ctx, viewer, MediaTypeMovie, 550); err != nil || len(got.Versions) != 1 || got.Versions[0].Selection != uhd || len(got.Versions[0].Includes) != 0 {
		t.Errorf("independent result unavailable: %+v %v", got.Versions, err)
	}
	s.store.(*previewActivationStore).settings.Mode = RoutingAdvanced
	st.routes = []Route{
		{ID: "other-user", MediaType: MediaTypeMovie, Enabled: true, Conditions: RouteConditions{RequesterUserIDs: []int{999}},
			Actions: []RouteAction{{Slot: legacyStandardSlot, IntegrationID: in.ID, VariantID: "first", Required: true}}},
		{ID: "fallback-movie", MediaType: MediaTypeMovie, Enabled: true, IsFallback: true,
			HD: RouteDestination{IntegrationID: in.ID}, UHD: RouteDestination{IntegrationID: in.ID}},
	}
	if got, err := s.RequesterOptions(ctx, viewer, MediaTypeMovie, 550); err != nil || len(got.Versions) != 1 || got.Versions[0].Selection != uhd {
		t.Errorf("another account's actions changed the fallback: %+v %v", got.Versions, err)
	}
	st.settings.ForceDualQuality = true
	req := Request{MediaType: MediaTypeMovie, TMDBID: 550, RequestedByUserID: viewer.UserID, RequestedByProfileID: viewer.ProfileID, Source: SourceDirect}
	choices, _, err := s.selectOptions(ctx, req, viewer, false, "", nil)
	if err != nil || len(choices.RequiredResults) != 2 {
		t.Errorf("unrelated rule made a forced fallback optional: %+v %v", choices.RequiredResults, err)
	}
	rules[hd] = VersionRule{Allowed: new(true)}
	st.routes = []Route{{ID: "fallback-movie", MediaType: MediaTypeMovie, Enabled: true, IsFallback: true,
		Actions: []RouteAction{{Slot: legacyStandardSlot, IntegrationID: in.ID, VariantID: "first", Required: true}, {Slot: versionUHD, Skip: true}}}}
	if got, err := s.RequesterOptions(ctx, viewer, MediaTypeMovie, 550); err != nil || len(got.Versions) != 0 {
		t.Errorf("offered a forced pair without its second tier: %+v %v", got.Versions, err)
	}
	other := in
	other.ID = "other"
	st.integrations = append(st.integrations, other)
	st.routes[0].Actions[1] = RouteAction{Slot: versionUHD, IntegrationID: other.ID, VariantID: "first", Required: true}
	if got, err := s.RequesterOptions(ctx, viewer, MediaTypeMovie, 550); err != nil || len(got.Versions) != 0 {
		t.Errorf("accepted two Standard copies as a forced pair: %+v %v", got.Versions, err)
	}
}

func TestIndependentTierResults(t *testing.T) {
	for _, mode := range []RoutingMode{RoutingStandard, RoutingAdvanced} {
		t.Run(string(mode), func(t *testing.T) { testTierResults(t, mode) })
	}
}

func testTierResults(t *testing.T, mode RoutingMode) {
	st := newFakeStore()
	st.integrations = []Integration{routerInst("west"), routerInst("east")}
	for i := range st.integrations {
		st.integrations[i].PluginID = "silo.requests.arr"
		st.integrations[i].PluginConfig = map[string]any{configServiceKind: kindRadarr, configIs4K: i == 1}
	}
	st.routes = []Route{{ID: "fallback-movie", MediaType: MediaTypeMovie, Enabled: true, IsFallback: true,
		HD: RouteDestination{IntegrationID: "west"}, UHD: RouteDestination{IntegrationID: "east"}}}
	p := tierResultPlanner{resultPlanner{samplePlanner{variants: []*v1.FulfillmentVariant{
		{Id: "standard", ResultId: "standard", Label: "Standard", Requestable: true, IsDefault: true, Attributes: &v1.FulfillmentAttributes{MaxHeight: 2159}},
		{Id: "uhd", ResultId: "uhd", Label: "4K", Requestable: true, IsDefault: true, Attributes: &v1.FulfillmentAttributes{Height: 2160}},
	}}}}
	s := newTestService(st)
	s.store = &previewActivationStore{fakeStore: st, settings: RoutingSettings{Mode: mode, PlanMovies: true}}
	s.SetRouterProvider(resultProvider{groupingProvider{orderProvider{&fakeRouterProvider{}, p.samplePlanner}, p}})
	s.SetEntitlementResolver(fixedCeiling{q: "720p"})
	ctx := t.Context()
	viewer := Viewer{UserID: 1, ProfileID: "viewer"}
	hd, uhd := resultRef(st.integrations[0], "standard"), resultRef(st.integrations[1], "uhd")
	grants := map[string]VersionRule{uhd: {Allowed: new(true), RequireApproval: new(true)}}
	st.settings.VersionPolicy = &VersionPolicy{Results: grants}
	offers := func() []VersionOffer {
		t.Helper()
		got, err := s.RequesterOptions(ctx, viewer, MediaTypeMovie, 550)
		if err != nil {
			t.Fatal(err)
		}
		return got.Versions
	}
	st.settings.ForceDualQuality = true
	if got := offers(); len(got) != 0 {
		t.Errorf("forced pair offered without permission for Standard: %+v", got)
	}
	grants[hd] = VersionRule{Allowed: new(true)}
	if got := offers(); len(got) != 2 || len(got[0].Includes) != 1 || !got[0].RequiresApproval || len(got[1].Includes) != 1 {
		t.Errorf("forced pair lost a required companion or review: %+v", got)
	}
	st.integrations[0].Enabled = false
	st.routes[0].HD = RouteDestination{}
	if got := offers(); len(got) != 0 {
		t.Errorf("offered half of a forced pair: %+v", got)
	}
	st.integrations[0].Enabled = true
	st.routes[0].HD = RouteDestination{IntegrationID: "west"}
	st.settings.ForceDualQuality = false
	delete(grants, hd)
	got := offers()
	if len(got) != 1 || got[0].Selection != uhd || len(got[0].Includes) != 0 {
		t.Fatalf("4K should be independently requestable: %+v", got)
	}
	input := fightClubInput
	input.Intent = &CreateVersionIntent{Version: 2, Selection: uhd, Offer: got[0].Token}
	req, err := s.CreateRequest(ctx, viewer, input)
	if err != nil || req.Status != StatusPending {
		t.Fatalf("4K selection: %+v, %v", req, err)
	}
	fc, err := s.newFulfillContext(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if jobs, _, err := s.planOrders(ctx, *req, fc); err != nil || len(jobs) != 1 || jobs[0].IntegrationID != "east" || jobs[0].Quality != Quality2160p {
		t.Fatalf("wrong 4K order: %+v, %v", jobs, err)
	}
}

func TestRoutedResultPolicy(t *testing.T) {
	st := newFakeStore()
	in := routerInst("desk")
	in.PluginID, in.CapabilityID = "example.desk", "tickets"
	st.integrations = []Integration{in}
	st.routes = []Route{{ID: "r", Enabled: true, IsFallback: true, MediaType: MediaTypeMovie, Actions: []RouteAction{
		{Slot: "original", VariantID: "original", IntegrationID: in.ID, Required: true},
		{Slot: "dub", VariantID: "dub", IntegrationID: in.ID, ExplicitOnly: true},
	}}}
	s := newTestService(st)
	s.store = &previewActivationStore{fakeStore: st, settings: RoutingSettings{Mode: RoutingAdvanced, PlanMovies: true}}
	original := &v1.FulfillmentVariant{Id: "original", ResultId: "original", Label: "Original", IsDefault: true}
	dub := &v1.FulfillmentVariant{Id: "dub", ResultId: "dub", Label: "Dub", Requestable: true}
	p := resultPlanner{samplePlanner{variants: []*v1.FulfillmentVariant{original, dub}}}
	s.SetRouterProvider(resultProvider{groupingProvider{orderProvider{&fakeRouterProvider{}, p.samplePlanner}, p}})
	ctx := t.Context()
	if err := s.validateRoute(ctx, &st.routes[0]); err != nil {
		t.Errorf("rejected a selectable custom action: %v", err)
	}
	access := map[string]VersionRule{resultRef(in, dub.ResultId): {Allowed: new(true)}}
	st.settings.VersionPolicy = &VersionPolicy{Results: access}
	viewer := Viewer{UserID: 1, ProfileID: "viewer"}
	if offer, err := s.RequesterOptions(ctx, viewer, MediaTypeMovie, 550); err != nil || len(offer.Versions) != 0 {
		t.Fatal("offered a version without permission for its companion")
	}
	access[resultRef(in, original.ResultId)] = VersionRule{Allowed: new(true), RequireApproval: new(true)}
	got, err := s.RequesterOptions(ctx, viewer, MediaTypeMovie, 550)
	if err != nil || len(got.Versions) != 1 || !got.Versions[0].RequiresApproval || len(got.Versions[0].Includes) != 1 || got.Versions[0].Includes[0] != "Original" {
		t.Fatalf("required companion: %+v, %v", got.Versions, err)
	}
	dub.Requestable = false
	if err := s.validateRoute(ctx, &st.routes[0]); err == nil {
		t.Error("accepted a non-requestable variant as explicit-only")
	}
	// An alternate route can name the same result as the mandatory
	// default. An explicit pick should create only the required order.
	dub.Requestable, original.Requestable = true, true
	dub.ResultId = original.ResultId
	actions := st.routes[0].Actions
	actions[0], actions[1] = actions[1], actions[0]
	aliases, err := s.RequesterOptions(ctx, viewer, MediaTypeMovie, 550)
	if err != nil || len(aliases.Versions) != 1 || aliases.Versions[0].ResultLabel != "Original" {
		t.Fatalf("alias shadowed the required default: %+v, %v", aliases.Versions, err)
	}
	input := fightClubInput
	input.Intent = &CreateVersionIntent{Version: 2, Selection: aliases.Versions[0].Selection, Offer: aliases.Versions[0].Token}
	req, err := s.CreateRequest(ctx, viewer, input)
	if err != nil {
		t.Fatal(err)
	}
	fc, err := s.newFulfillContext(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if jobs, _, err := s.planOrders(ctx, *req, fc); err != nil || len(jobs) != 1 {
		t.Fatalf("duplicate work for an alias: %d jobs, %v", len(jobs), err)
	}
}

func TestUnrelatedProviderFields(t *testing.T) {
	s, st, _ := optionFixtureFor("example.unrelated")
	in := &st.integrations[0]
	d, err := s.DescribeIntegration(t.Context(), routeAdmin, *in, MediaTypeMovie)
	if err != nil || len(d.ProfileCatalogs) != 0 {
		t.Fatalf("unrelated profile_id became a policy field: %+v, %v", d, err)
	}
}

type resultOrders struct {
	resultPlanner
	keys      []string
	loseReply bool
}

func (p *resultOrders) Submit(_ context.Context, req *v1.SubmitRequest, _ ...grpc.CallOption) (*v1.SubmitResponse, error) {
	op := req.Operations[0]
	p.keys = append(p.keys, op.OperationKey)
	if !req.AcceptsNoWrite || req.Host == nil || fulfillment.ValidateSubmission(req) != nil {
		return nil, errors.New("missing result negotiation")
	}
	if p.loseReply {
		return nil, context.DeadlineExceeded
	}
	r := &v1.FulfillmentResult{TargetId: op.TargetId}
	if len(p.keys) == 1 {
		r.Outcome, r.NoWrite = v1.FulfillmentOutcome_FULFILLMENT_OUTCOME_RETRYABLE, true
	} else {
		r.Outcome, r.ExternalId, r.OwnerBinding = v1.FulfillmentOutcome_FULFILLMENT_OUTCOME_ACCEPTED, "external", []byte("journal")
	}
	return &v1.SubmitResponse{Results: []*v1.FulfillmentResult{r}}, nil
}

func (p *resultOrders) Plan(ctx context.Context, req *v1.PlanRequest, opts ...grpc.CallOption) (*v1.PlanResponse, error) {
	plan, err := p.resultPlanner.Plan(ctx, req, opts...)
	for _, job := range plan.GetJobs() {
		job.Recovery = &v1.FulfillmentRecovery{OwnerBinding: []byte("journal")}
	}
	return plan, err
}

func TestBoundOrderRecoveryDatabase(t *testing.T) {
	repo, pool := lifecycleTestRepository(t)
	enableOrderRequests(t, repo)
	ctx := t.Context()
	s := NewService(repo, nil, nil)
	s.SetUserRepository(requestUserRepo{})
	s.SetEntitlementResolver(fixedCeiling{q: "1080p"})
	client := &resultOrders{resultPlanner: resultPlanner{samplePlanner{variants: []*v1.FulfillmentVariant{{Id: "ticket", ResultId: "any", IsDefault: true}}}}}
	router := groupingProvider{orderProvider{&fakeRouterProvider{}, client.samplePlanner}, client}
	s.SetRouterProvider(resultProvider{router})
	req := insertLifecycleRequest(t, repo, "bound", 1, 550, StatusApproved)
	if _, err := pool.Exec(ctx, `INSERT INTO request_routing(mode,plan_movies) VALUES ('advanced',true);
		INSERT INTO request_integrations(id,name,enabled,installation_id,plugin_id,capability_id,revision)
		VALUES ('desk','Desk',true,1,'example.library','tickets',1)`); err != nil {
		t.Fatal(err)
	}
	fc, err := s.newFulfillContext(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.submitApprovedRequest(ctx, *req, Viewer{}, fc); err != nil {
		t.Fatal(err)
	}
	target := func() Target {
		t.Helper()
		rows, err := repo.ListTargets(ctx, req.ID)
		if err != nil || len(rows) != 1 {
			t.Fatalf("targets: %d, %v", len(rows), err)
		}
		return rows[0]
	}
	first := target()
	if first.Dispatch != dispatchPrepared || first.Attempt != 1 || len(client.keys) != 1 {
		t.Fatalf("no-write refusal: dispatch=%s attempt=%d submissions=%d", first.Dispatch, first.Attempt, len(client.keys))
	}
	if _, err := pool.Exec(ctx, "UPDATE media_request_targets SET retry_after=now() WHERE id=$1", first.ID); err != nil {
		t.Fatal(err)
	}
	// An installation that lost the feature cannot receive a stripped order.
	s.SetRouterProvider(router)
	retry := func() error {
		return s.processOrder(ctx, repo, *req, &fulfillContext{integrations: fc.integrations}, target())
	}
	if err := retry(); err == nil || target().Attempt != 1 || len(client.keys) != 1 {
		t.Fatal("dispatched through an incompatible installation")
	}
	s.SetRouterProvider(resultProvider{router})
	if err := retry(); err != nil {
		t.Fatal(err)
	}
	accepted := target()
	if accepted.Dispatch != dispatchAccepted || accepted.ExternalID != "external" || len(client.keys) != 2 || client.keys[0] != client.keys[1] {
		t.Fatalf("retry lost operation identity: dispatch=%s attempts=%d", accepted.Dispatch, accepted.Attempt)
	}

	// A terminal failure ends the operation. Exercise both a frozen retry
	// after removal and a replan after an administrator confirms rejection.
	admin := Viewer{IsAdmin: true, UserID: 1}
	reopen := func(prior Target, dispatch string) Target {
		t.Helper()
		if _, err := s.Retry(ctx, admin, req.ID); err != nil {
			t.Fatal(err)
		}
		got := target()
		if got.ID != prior.ID || got.Dispatch != dispatch || got.Attempt != prior.Attempt+1 || got.OperationKey != client.keys[len(client.keys)-1] || got.OperationKey == prior.OperationKey {
			t.Errorf("retry of %s: dispatch=%s attempt=%d keys=%v", prior.Dispatch, got.Dispatch, got.Attempt, client.keys)
		}
		checkArchivedOrder(t, repo, prior)
		return got
	}
	if err := repo.observeOperation(ctx, accepted, dispatchRejected, StatusFailed, accepted.ExternalID, "removed"); err != nil {
		t.Fatal(err)
	}
	client.loseReply = true
	uncertain := reopen(accepted, dispatchUncertain)
	if _, err := s.ConfirmOrderRejection(ctx, admin, req.ID, uncertain.ID, uncertain.Attempt); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, "UPDATE request_integrations SET revision=revision+1"); err != nil {
		t.Fatal(err)
	}
	client.loseReply = false
	reopen(uncertain, dispatchAccepted)
	if err := repo.observeOperation(ctx, uncertain, dispatchAccepted, StatusQueued, "late", ""); err != nil || target().ExternalID != "external" {
		t.Fatalf("late observation replaced the new order: %v", err)
	}
}

func checkArchivedOrder(t *testing.T, repo *Repository, prior Target) {
	t.Helper()
	var archived bool
	err := repo.pool.QueryRow(t.Context(), `SELECT previous_attempts @> jsonb_build_array(jsonb_build_object(
		'attempt',$2::int,'outcome','rejected','operation_key',$3::text,'external_id',$4::text))
		FROM media_request_targets WHERE id=$1`, prior.ID, prior.Attempt, prior.OperationKey, prior.ExternalID).Scan(&archived)
	if err != nil || !archived {
		t.Fatalf("lost prior operation: %v", err)
	}
}
