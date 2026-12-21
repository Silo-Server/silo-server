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
		{Slot: versionUHD, IntegrationID: desk.ID, VariantID: "original", Required: true},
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

type resultOrders struct {
	resultPlanner
	keys []string
}

func (p *resultOrders) Submit(_ context.Context, req *v1.SubmitRequest, _ ...grpc.CallOption) (*v1.SubmitResponse, error) {
	op := req.Operations[0]
	p.keys = append(p.keys, op.OperationKey)
	if !req.AcceptsNoWrite || req.Host == nil || fulfillment.ValidateSubmission(req) != nil {
		return nil, errors.New("missing result negotiation")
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
	in := routerInst("desk")
	in.PluginID = "example.library"
	fc := &fulfillContext{integrations: []Integration{in}, activation: RoutingSettings{PlanMovies: true}}
	_, err := s.submitApprovedRequest(ctx, *req, Viewer{}, fc)
	if err != nil {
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
		return s.processOrder(ctx, repo, *req, &fulfillContext{integrations: []Integration{in}}, target())
	}
	if err := retry(); err == nil || target().Attempt != 1 || len(client.keys) != 1 {
		t.Fatal("dispatched through an incompatible installation")
	}
	s.SetRouterProvider(resultProvider{router})
	if err := retry(); err != nil {
		t.Fatal(err)
	}
	if got := target(); got.Dispatch != dispatchAccepted || got.ExternalID != "external" || len(client.keys) != 2 || client.keys[0] != client.keys[1] {
		t.Fatalf("retry lost operation identity: dispatch=%s attempts=%d", got.Dispatch, got.Attempt)
	}
}
