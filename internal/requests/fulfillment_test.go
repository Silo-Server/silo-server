package requests

import (
	"context"
	"testing"

	v1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"google.golang.org/grpc"

	"github.com/Silo-Server/silo-server/internal/metadata/tmdb"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

type samplePlanner struct {
	v1.RequestFulfillmentClient
	variants []*v1.FulfillmentVariant
}

func (p samplePlanner) DescribeConnection(context.Context, *v1.DescribeConnectionRequest, ...grpc.CallOption) (*v1.DescribeConnectionResponse, error) {
	return &v1.DescribeConnectionResponse{DisplayName: "Orders", Revision: "1", MediaTypes: []string{"movie", "series"}, Variants: p.variants}, nil
}
func (p samplePlanner) ValidateDestination(context.Context, *v1.ValidateDestinationRequest, ...grpc.CallOption) (*v1.ValidateDestinationResponse, error) {
	return &v1.ValidateDestinationResponse{}, nil
}
func (p samplePlanner) Plan(_ context.Context, r *v1.PlanRequest, _ ...grpc.CallOption) (*v1.PlanResponse, error) {
	out := &v1.PlanResponse{}
	for _, a := range r.Actions {
		out.Jobs = append(out.Jobs, &v1.FulfillmentJob{Key: a.Id, ActionIds: []string{a.Id}, VariantId: a.VariantId, ConnectionId: a.ConnectionId})
	}
	return out, nil
}
func TestAutomaticPlan(t *testing.T) {
	for _, ids := range [][]string{{"manual"}, {"original", "dub"}} {
		p := samplePlanner{}
		for _, id := range ids {
			p.variants = append(p.variants, &v1.FulfillmentVariant{Id: id, Label: id, IsDefault: true})
		}
		p.variants = append(p.variants, &v1.FulfillmentVariant{Id: "extra", Label: "Extra", Is_4K: true})
		jobs, err := planDestination(t.Context(), p, Request{ID: "r", MediaType: MediaTypeMovie}, Integration{ID: "library", CapabilityID: "orders"}, nil, true)
		if err != nil || len(jobs) != len(ids) {
			t.Fatalf("default jobs: %v %v", jobs, err)
		}
		for i, j := range jobs {
			if j.Variant != ids[i] || j.Quality != "" {
				t.Fatalf("unexpected job: %+v", j)
			}
		}
	}
}

type orderProvider struct {
	*fakeRouterProvider
	samplePlanner
}

func (p orderProvider) FulfillmentClient(context.Context, int, string) (v1.RequestFulfillmentClient, error) {
	return p.samplePlanner, nil
}
func (p orderProvider) RouterFeatures(context.Context, int, string) (RouterFeatures, error) {
	return RouterFeatures{FulfillmentRevision: 1}, nil
}
func TestPreviewPlannedOrders(t *testing.T) {
	st := newFakeStore()
	st.integrations = []Integration{routerInst("desk")}
	svc := newTestServiceWithTMDB(st, &fakeTMDBClient{detail: &tmdb.MediaDetail{ID: 550}})
	svc.SetEntitlementResolver(fixedCeiling{q: "2160p"})
	svc.SetRouterProvider(orderProvider{&fakeRouterProvider{}, samplePlanner{variants: []*v1.FulfillmentVariant{{Id: "order", Label: "Manual order", IsDefault: true}}}})
	activation := &previewActivationStore{fakeStore: st, settings: RoutingSettings{Mode: RoutingAdvanced, PlanSeries: true}}
	svc.store = activation
	got, err := svc.PreviewRoute(t.Context(), Viewer{IsAdmin: true}, MediaTypeMovie, 550, 1)
	if err != nil || len(got.Jobs) != 0 || len(got.Tiers) != 2 {
		t.Fatalf("dormant preview = %+v, %v", got, err)
	}
	activation.settings.PlanMovies = true
	got, err = svc.PreviewRoute(t.Context(), Viewer{IsAdmin: true}, MediaTypeMovie, 550, 1)
	if err != nil || len(got.Jobs) != 1 || got.Jobs[0].Variant != "Manual order" || len(st.targets) != 0 {
		t.Fatalf("preview = %+v, %v", got, err)
	}
}

type lostReply struct {
	samplePlanner
	sends int
}

func (p *lostReply) Submit(context.Context, *v1.SubmitRequest, ...grpc.CallOption) (*v1.SubmitResponse, error) {
	p.sends++
	return nil, context.DeadlineExceeded
}
func (p *lostReply) GetStatus(_ context.Context, r *v1.GetStatusRequest, _ ...grpc.CallOption) (*v1.GetStatusResponse, error) {
	return &v1.GetStatusResponse{Results: []*v1.FulfillmentResult{{TargetId: r.Operations[0].TargetId, ExternalId: "ticket", Outcome: v1.FulfillmentOutcome_FULFILLMENT_OUTCOME_ACCEPTED, Status: "completed"}}}, nil
}

type recoverProvider struct {
	orderProvider
	client *lostReply
}

func (p recoverProvider) FulfillmentClient(context.Context, int, string) (v1.RequestFulfillmentClient, error) {
	return p.client, nil
}

func enableOrderRequests(t *testing.T, repo *Repository) {
	t.Helper()
	if _, err := repo.pool.Exec(t.Context(), `
		CREATE TABLE request_settings (LIKE public.request_settings INCLUDING ALL);
		INSERT INTO request_settings(id,requests_enabled) VALUES(true,true)`); err != nil {
		t.Fatal(err)
	}
}

func TestPreparedOrderAccessDatabase(t *testing.T) {
	ctx := t.Context()
	repo, pool := lifecycleTestRepository(t)
	enableOrderRequests(t, repo)
	if _, err := pool.Exec(ctx, `INSERT INTO request_integrations(id,installation_id,capability_id,enabled,revision)
		VALUES ('desk',1,'desk',true,9)`); err != nil {
		t.Fatal(err)
	}
	in, err := repo.GetIntegration(ctx, "desk")
	if err != nil {
		t.Fatal(err)
	}
	fc := &fulfillContext{integrations: []Integration{*in}}
	for i, tc := range []struct {
		name      string
		configure func(*Service)
		hold      bool
	}{
		{"profile blocked", func(s *Service) {
			s.SetProfileStores(profileBlockStores{profiles: map[string]*userstore.Profile{"profile": {RequestsBlocked: true}}})
		}, false},
		{"rating restricted", func(s *Service) { s.SetEntitlementResolver(ratedCeiling{rating: "PG"}) }, false},
		{"disabled account", func(s *Service) { s.SetUserRepository(requestUserRepo{user: &models.User{ID: 1}}) }, false},
		{"profile lookup failed", func(s *Service) { s.SetProfileStores(profileBlockStores{err: context.DeadlineExceeded}) }, true},
		{"no account loader", func(s *Service) { s.SetUserRepository(nil) }, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := insertLifecycleRequest(t, repo, tc.name, 1, 100+i, StatusQueued)
			job, err := repo.CreateTarget(ctx, samplePreparedOrder(t, req, in))
			if err != nil {
				t.Fatal(err)
			}
			svc := NewService(repo, &certTMDBClient{certs: map[int]string{req.TMDBID: "R"}}, nil)
			client := &lostReply{}
			svc.SetRouterProvider(recoverProvider{orderProvider{&fakeRouterProvider{}, client.samplePlanner}, client})
			svc.SetUserRepository(requestUserRepo{user: &models.User{ID: 1, Enabled: true}})
			tc.configure(svc)
			err = svc.processOrder(ctx, repo, *req, fc, job)
			want := dispatchRejected
			if tc.hold {
				want = dispatchPrepared
			}
			targets, readErr := repo.ListTargets(ctx, req.ID)
			if readErr != nil || len(targets) != 1 {
				t.Fatalf("expected one order, got %d: %v", len(targets), readErr)
			}
			if (err != nil) != tc.hold || client.sends != 0 || targets[0].Dispatch != want || targets[0].Attempt != 0 {
				t.Fatalf("want %s without a write, got %s attempt=%d sends=%d err=%v", want, targets[0].Dispatch, targets[0].Attempt, client.sends, err)
			}
		})
	}
}

func TestLostReplyDatabase(t *testing.T) {
	repo, _ := lifecycleTestRepository(t)
	enableOrderRequests(t, repo)
	ctx := t.Context()
	req := insertLifecycleRequest(t, repo, "recovery", 1, 101, StatusApproved)
	client := &lostReply{samplePlanner: samplePlanner{variants: []*v1.FulfillmentVariant{{Id: "order", Label: "Manual order", IsDefault: true}}}}
	svc := NewService(repo, nil, nil)
	svc.SetUserRepository(requestUserRepo{})
	svc.SetRouterProvider(recoverProvider{orderProvider{&fakeRouterProvider{}, client.samplePlanner}, client})
	svc.SetEntitlementResolver(fixedCeiling{q: "1080p"})
	fc := &fulfillContext{integrations: []Integration{routerInst("desk")}, activation: RoutingSettings{PlanMovies: true}}
	fc.integrations[0].PluginID = "sample.desk"
	got, err := svc.submitApprovedRequest(ctx, *req, Viewer{}, fc)
	if err != nil || client.sends != 1 {
		t.Fatalf("submission: %v sends %d", err, client.sends)
	}
	fc.activation.PlanMovies = false
	// Revocation prevents new orders but must allow lookup after a lost reply.
	svc.SetProfileStores(profileBlockStores{})
	fc.integrations[0].InstallationID = new(2)
	fc.integrations[0].PluginID = "different"
	if _, err = svc.reconcileRequest(ctx, *got, fc, false); err == nil {
		t.Fatal("unrelated plugin could poll old operation")
	}
	fc.integrations[0].PluginID = "sample.desk"
	if _, err = svc.reconcileRequest(ctx, *got, fc, false); err != nil {
		t.Fatal(err)
	}
	jobs, err := repo.ListTargets(ctx, req.ID)
	if err != nil || len(jobs) != 1 || jobs[0].ExternalID != "ticket" || jobs[0].Status != StatusQueued || client.sends != 1 {
		t.Fatalf("recovered %+v sends %d err %v", jobs, client.sends, err)
	}
}

func TestUHDPlanRequiresMatchingFile(t *testing.T) {
	p := samplePlanner{variants: []*v1.FulfillmentVariant{{Id: "high", Label: "4K", Is_4K: true, IsDefault: true}}}
	dest := Integration{ID: "films", CapabilityID: "orders"}
	req := Request{ID: "r", MediaType: MediaTypeMovie}
	jobs, err := planDestination(t.Context(), p, req, dest, nil, true)
	if err != nil || len(jobs) != 1 || jobs[0].Quality != Quality2160p {
		t.Fatalf("UHD evidence missing: %v %v", jobs, err)
	}
	if _, err = planDestination(t.Context(), p, req, dest, nil, false); err == nil {
		t.Fatal("4K not authorized")
	}
}

func TestOrderedPlanPreview(t *testing.T) {
	st := newFakeStore()
	st.integrations = []Integration{routerInst("desk")}
	st.routes = []Route{{ID: "first", MediaType: MediaTypeMovie, Enabled: true, Actions: []RouteAction{{Slot: "original", Skip: true}}}, {ID: "fallback-movie", MediaType: MediaTypeMovie, Enabled: true, IsFallback: true, Actions: []RouteAction{{Slot: "original", IntegrationID: "desk", VariantID: "original", Required: true}, {Slot: "dub", IntegrationID: "desk", VariantID: "dub", Required: true}}}}
	svc := newTestServiceWithTMDB(st, &fakeTMDBClient{detail: &tmdb.MediaDetail{ID: 550}})
	svc.SetRouterProvider(orderProvider{&fakeRouterProvider{}, samplePlanner{variants: []*v1.FulfillmentVariant{{Id: "original", Label: "Original"}, {Id: "dub", Label: "Dub"}}}})
	activation := &previewActivationStore{fakeStore: st, settings: RoutingSettings{Mode: RoutingAdvanced, PlanSeries: true}}
	svc.store = activation
	got, err := svc.PreviewRoute(t.Context(), Viewer{IsAdmin: true}, MediaTypeMovie, 550, 1)
	if err == nil || got != nil {
		t.Fatalf("dormant preview = %+v, %v", got, err)
	}
	activation.settings.PlanMovies = true
	got, err = svc.PreviewRoute(t.Context(), Viewer{IsAdmin: true}, MediaTypeMovie, 550, 1)
	if err != nil || len(got.Jobs) != 1 || got.Jobs[0].Variant != "Dub" {
		t.Fatalf("preview = %+v, %v", got, err)
	}
	st.routes[0].Enabled = false
	got, err = svc.PreviewRoute(t.Context(), Viewer{IsAdmin: true}, MediaTypeMovie, 550, 1)
	if err != nil || len(got.Jobs) != 2 {
		t.Fatalf("two variants: %+v, %v", got, err)
	}
}

func TestActionsPreserveLegacyFallback(t *testing.T) {
	st := newFakeStore()
	st.integrations = []Integration{routerInst("desk")}
	st.routes = []Route{{ID: "first", MediaType: MediaTypeMovie, Enabled: true, Actions: []RouteAction{{Slot: "uhd", Skip: true}}}, {ID: "fallback-movie", MediaType: MediaTypeMovie, Enabled: true, IsFallback: true, HD: RouteDestination{IntegrationID: "desk"}}}
	svc := newTestServiceWithTMDB(st, &fakeTMDBClient{detail: &tmdb.MediaDetail{ID: 550}})
	svc.SetRouterProvider(orderProvider{&fakeRouterProvider{}, samplePlanner{variants: []*v1.FulfillmentVariant{{Id: "regular", Label: "Standard", IsDefault: true}}}})
	svc.store = &previewActivationStore{fakeStore: st, settings: RoutingSettings{Mode: RoutingAdvanced, PlanMovies: true}}
	got, err := svc.PreviewRoute(t.Context(), Viewer{IsAdmin: true}, MediaTypeMovie, 550, 1)
	if err != nil || len(got.Jobs) != 1 || got.Jobs[0].Variant != "Standard" {
		t.Fatalf("lost fallback: %+v, %v", got, err)
	}
}

func TestPlanCannotExposeCredential(t *testing.T) {
	p := samplePlanner{variants: []*v1.FulfillmentVariant{{Id: "ticket", Label: "leaked sample-key", IsDefault: true}}}
	dest := Integration{ID: "films", CapabilityID: "orders", APIKeyRef: "sample-key"}
	req := Request{ID: "r", MediaType: MediaTypeMovie}
	if _, err := planDestination(t.Context(), p, req, dest, nil, true); err == nil {
		t.Fatal("credential reflected into public label")
	}
}

type invalidPreset struct{ samplePlanner }

func (p invalidPreset) ValidateDestination(context.Context, *v1.ValidateDestinationRequest, ...grpc.CallOption) (*v1.ValidateDestinationResponse, error) {
	return &v1.ValidateDestinationResponse{FieldErrors: map[string]string{"folder": "incompatible"}}, nil
}

type presetProvider struct{ orderProvider }

func (p presetProvider) FulfillmentClient(context.Context, int, string) (v1.RequestFulfillmentClient, error) {
	return invalidPreset{p.samplePlanner}, nil
}
func TestRuleRejectsUnavailablePreset(t *testing.T) {
	st := newFakeStore()
	st.integrations = []Integration{routerInst("desk")}
	svc := newTestService(st)
	svc.SetRouterProvider(presetProvider{orderProvider{&fakeRouterProvider{}, samplePlanner{variants: []*v1.FulfillmentVariant{{Id: "ticket", Label: "Ticket", IsDefault: true}}}}})
	r := Route{Name: "Default", MediaType: MediaTypeMovie, IsFallback: true, Actions: []RouteAction{{Slot: "standard", VariantID: "ticket", IntegrationID: "desk", Required: true}}}
	if err := svc.validateRoute(t.Context(), &r); err == nil {
		t.Fatal("rule saved despite plugin rejecting the effective destination")
	}
}

func TestSeriesPlannerKeepsAutomaticScope(t *testing.T) {
	for _, tc := range []struct {
		name      string
		seasons   []int
		available bool
		want      bool
	}{
		{"automatic", nil, false, true}, {"explicit", []int{1}, false, false}, {"partial library", nil, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := newFakeStore()
			p := &fakePresence{}
			if tc.available {
				p = severanceInLibrary()
			}
			svc := seasonService(st, p)
			req, err := svc.CreateRequest(t.Context(), testViewer(1), CreateRequestInput{MediaType: MediaTypeSeries, TMDBID: 95396, Title: "Series", Seasons: tc.seasons})
			if err != nil {
				t.Fatal(err)
			}
			planner := samplePlanner{variants: []*v1.FulfillmentVariant{{Id: "series", Label: "Series", IsDefault: true}}}
			_, err = planDestination(t.Context(), planner, *req, routerInst("desk"), nil, false)
			if (err == nil) != tc.want {
				t.Fatalf("whole-series plan: %v", err)
			}
		})
	}
}

type scanDuringPlan struct {
	samplePlanner
	library *fakePresence
}

func (p scanDuringPlan) Plan(ctx context.Context, in *v1.PlanRequest, opts ...grpc.CallOption) (*v1.PlanResponse, error) {
	// The scanner discovers one version after submission has been claimed.
	found := severanceInLibrary()
	p.library.available = found.available
	p.library.seasons = found.seasons
	p.library.seasons[fakePresenceContentID(MediaTypeSeries, 95396)][2] = SeasonCounts{Have: 10, Aired: 10}
	return p.samplePlanner.Plan(ctx, in, opts...)
}

func TestCreateDoesNotExposeUnverifiedSeasonAsAvailable(t *testing.T) {
	st := newFakeStore()
	st.settings.GlobalAutoApprovalEnabled = true
	st.integrations = []Integration{routerInst("desk")}
	library := &fakePresence{}
	svc := seasonService(st, library)
	svc.store = &previewActivationStore{fakeStore: st, settings: RoutingSettings{Mode: RoutingAdvanced, PlanSeries: true}}
	planner := scanDuringPlan{samplePlanner: samplePlanner{variants: []*v1.FulfillmentVariant{{Id: "uhd", Label: "4K", Is_4K: true, IsDefault: true}}}, library: library}
	svc.SetRouterProvider(groupingProvider{orderProvider{&fakeRouterProvider{}, planner.samplePlanner}, planner})
	req, err := svc.CreateRequest(t.Context(), testViewer(1), CreateRequestInput{MediaType: MediaTypeSeries, TMDBID: 95396, Title: "Severance", TVDBID: new(123)})
	if err != nil || req.Status != StatusQueued || req.State() == StateAvailable {
		t.Fatalf("before 4K verification: %v %v", req, err)
	}
}
