package requests

import (
	"context"
	"strings"
	"testing"

	v1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"google.golang.org/grpc"

	"github.com/Silo-Server/silo-server/internal/metadata/tmdb"
)

// Like Radarr, this service cannot place two orders for one title on the
// same physical backend, even with separate connections and quality profiles.
type singleCopyPlanner struct {
	samplePlanner
}

// Each destination accepts only its own preset, even for the same variant.
func (p singleCopyPlanner) ValidateDestination(_ context.Context, r *v1.ValidateDestinationRequest, _ ...grpc.CallOption) (*v1.ValidateDestinationResponse, error) {
	if r.Connection.Id != r.Action.ConnectionId || r.Action.Overrides.AsMap()["preset"] != "profile-"+r.Connection.Id {
		return &v1.ValidateDestinationResponse{FieldErrors: map[string]string{"preset": "unavailable"}}, nil
	}
	return &v1.ValidateDestinationResponse{}, nil
}

func (p singleCopyPlanner) Plan(ctx context.Context, r *v1.PlanRequest, opts ...grpc.CallOption) (*v1.PlanResponse, error) {
	endpoints := map[string]bool{}
	for _, c := range r.Connections {
		addr := strings.TrimRight(c.BaseUrl, "/")
		if endpoints[addr] {
			return nil, errPlanUnavailable
		}
		endpoints[addr] = true
	}
	return p.samplePlanner.Plan(ctx, r, opts...)
}

type groupingProvider struct {
	orderProvider
	planner v1.RequestFulfillmentClient
}

func (p groupingProvider) FulfillmentClient(context.Context, int, string) (v1.RequestFulfillmentClient, error) {
	return p.planner, nil
}

func TestPlanDetectsAliasedDestinations(t *testing.T) {
	for _, mode := range []string{"actions", "tiers"} {
		t.Run(mode, func(t *testing.T) {
			st := newFakeStore()
			first, second := routerInst("films"), routerInst("other")
			second.BaseURL = first.BaseURL + "/"
			st.integrations = []Integration{first, second}
			route := Route{ID: "fallback-movie", MediaType: MediaTypeMovie, IsFallback: true, Enabled: true}
			if mode == "actions" {
				route.Actions = []RouteAction{{Slot: "original", IntegrationID: first.ID, Overrides: map[string]any{"preset": "profile-" + first.ID}, VariantID: "regular", Required: true}, {Slot: "dub", IntegrationID: second.ID, Overrides: map[string]any{"preset": "profile-" + second.ID}, VariantID: "regular", Required: true}}
			} else {
				route.HD = RouteDestination{IntegrationID: first.ID, Overrides: map[string]any{"preset": "profile-" + first.ID}}
				route.UHD = RouteDestination{IntegrationID: second.ID, Overrides: map[string]any{"preset": "profile-" + second.ID}}
			}
			st.routes = []Route{route}
			svc := newTestServiceWithTMDB(st, &fakeTMDBClient{detail: &tmdb.MediaDetail{ID: 550}})
			svc.store = &previewActivationStore{fakeStore: st, settings: RoutingSettings{Mode: RoutingAdvanced, PlanMovies: true}}
			svc.SetEntitlementResolver(fixedCeiling{q: "2160p"})
			p := singleCopyPlanner{samplePlanner{variants: []*v1.FulfillmentVariant{{Id: "regular", Label: "Regular", IsDefault: true}, {Id: "premium", Label: "4K", Is_4K: true}}}}
			svc.SetRouterProvider(groupingProvider{orderProvider{&fakeRouterProvider{}, p.samplePlanner}, p})
			preview := func() (*RoutePreview, error) {
				return svc.PreviewRoute(t.Context(), Viewer{IsAdmin: true}, MediaTypeMovie, 550, 1)
			}
			if got, err := preview(); err == nil {
				t.Fatalf("two orders for one endpoint: %v", got)
			}
			st.integrations[1].BaseURL = "http://second.example"
			if got, err := preview(); err != nil || len(got.Jobs) != 2 {
				t.Fatalf("separate endpoints: %+v %v", got, err)
			}
		})
	}
}

type credentialEchoPlanner struct{ samplePlanner }

func (p credentialEchoPlanner) Plan(ctx context.Context, r *v1.PlanRequest, opts ...grpc.CallOption) (*v1.PlanResponse, error) {
	response, err := p.samplePlanner.Plan(ctx, r, opts...)
	if len(r.Connections) == 2 {
		response.Jobs[0].Label = r.Connections[1].ApiKey
	}
	return response, err
}

func TestPlanGroupWithholdsSiblingKeys(t *testing.T) {
	p := credentialEchoPlanner{samplePlanner{variants: []*v1.FulfillmentVariant{{Id: "regular", Label: "Regular", IsDefault: true}}}}
	svc := newTestService(newFakeStore())
	svc.SetRouterProvider(groupingProvider{orderProvider{&fakeRouterProvider{}, p.samplePlanner}, p})
	fc := &fulfillContext{integrations: []Integration{routerInst("films"), routerInst("other")}, routes: []Route{
		{ID: "fallback-movie", MediaType: MediaTypeMovie, IsFallback: true, Enabled: true, Actions: []RouteAction{
			{Slot: "original", IntegrationID: "films", VariantID: "regular", Required: true}, {Slot: "dub", IntegrationID: "other", VariantID: "regular", Required: true},
		}},
	}}
	request := Request{MediaType: MediaTypeMovie, TMDBID: 550}
	if _, _, err := svc.planOrders(t.Context(), request, fc); err == nil {
		t.Fatal("a job echoed another connection's credential")
	}
	fc.integrations[1].CapabilityID = "another-router"
	if jobs, _, err := svc.planOrders(t.Context(), request, fc); err != nil || len(jobs) != 2 {
		t.Fatalf("credentials crossed capability boundary: %v", err)
	}
	fc.integrations[1] = routerInstOn("other", 2)
	if jobs, _, err := svc.planOrders(t.Context(), request, fc); err != nil || len(jobs) != 2 {
		t.Fatalf("credentials crossed installation boundary: %v", err)
	}
}
