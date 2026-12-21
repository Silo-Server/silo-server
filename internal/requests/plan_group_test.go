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

// The old Standard route set anime numbering and suppressed the provider's
// extra preset. Enabling plans must not move shows to another folder or profile.
type importedSeriesPlanner struct {
	samplePlanner
	t *testing.T
}

func (p importedSeriesPlanner) Plan(ctx context.Context, r *v1.PlanRequest, opts ...grpc.CallOption) (*v1.PlanResponse, error) {
	if !r.Request.IsAnime {
		p.t.Error("planner missed the anime classification")
	}
	if r.Actions[0].Overrides.AsMap()["series_type"] != "anime" {
		p.t.Error("lost Standard's anime numbering")
	}
	if r.Connections[0].Config.AsMap()["anime_enabled"] != false {
		p.t.Error("a saved provider preset could replace Standard's folder and profile")
	}
	return p.samplePlanner.Plan(ctx, r, opts...)
}

type negotiatedSeriesPlanner struct{ resultPlanner }

func (p negotiatedSeriesPlanner) ValidateDestination(ctx context.Context, r *v1.ValidateDestinationRequest, opts ...grpc.CallOption) (*v1.ValidateDestinationResponse, error) {
	if len(r.Action.Overrides.GetFields()) != 0 || r.Connection.Config.AsMap()["anime_enabled"] != true {
		return nil, errPlanUnavailable
	}
	return p.resultPlanner.ValidateDestination(ctx, r, opts...)
}

func TestImportedStandardSeriesPlan(t *testing.T) {
	ctx := t.Context()
	st := newFakeStore()
	in := routerInst("shows")
	in.PluginID, in.CapabilityID = "silo.requests.arr", "arr"
	in.SupportedMediaTypes = []string{"series"}
	in.PluginConfig = map[string]any{"service_kind": "sonarr", "series_type": "standard", "anime_enabled": true}
	st.integrations = []Integration{in}
	st.settings.VersionPolicy = &VersionPolicy{Standard: VersionRule{Allowed: new(true), RequireApproval: new(false)}}
	detail := &tmdb.MediaDetail{ID: 34, MediaType: "series", TVDBID: 345, KeywordIDs: []int{animeKeywordID}}
	s := newTestServiceWithTMDB(st, &fakeTMDBClient{detail: detail})
	s.store = &previewActivationStore{fakeStore: st, settings: RoutingSettings{Mode: RoutingStandard, PlanSeries: true}}
	p := importedSeriesPlanner{samplePlanner{variants: []*v1.FulfillmentVariant{{Id: "standard", IsDefault: true}}}, t}
	s.SetRouterProvider(groupingProvider{orderProvider{&fakeRouterProvider{}, p.samplePlanner}, p})
	preview, err := s.PreviewRoute(ctx, routeAdmin, MediaTypeSeries, detail.ID, 1)
	if err != nil || !preview.Facts.Anime || len(preview.Jobs) != 1 {
		t.Fatalf("preview failed: %+v, %v", preview, err)
	}
	fc, err := s.newFulfillContext(ctx)
	if err != nil {
		t.Fatal(err)
	}
	req := Request{ID: "r", RequestedByUserID: 1, MediaType: MediaTypeSeries, TMDBID: detail.ID, TVDBID: &detail.TVDBID, RoutingFacts: preview.Facts, IsAnime: preview.Facts.Anime}
	for _, explicit := range []bool{false, true} {
		if explicit {
			req.RequesterChoices.Intent = &VersionIntent{Selection: legacyStandardSlot}
			_, intent, err := fc.versionActions(req)
			if err != nil {
				t.Fatal(err)
			}
			req.RequesterChoices.Intent = &intent
		}
		if jobs, planned, err := s.planOrders(ctx, req, fc); err != nil || !planned || len(jobs) != 1 {
			t.Fatalf("dispatch plan (explicit=%t): %d, %v", explicit, len(jobs), err)
		}
	}
	if in.PluginConfig["anime_enabled"] != true {
		t.Fatal("planning mutated the saved preset")
	}

	// The upgraded provider handles the preset itself. It rejects the
	// extra override that was necessary for the legacy planner.
	v := &v1.FulfillmentVariant{Id: "show", ResultId: "episode", IsDefault: true}
	next := negotiatedSeriesPlanner{resultPlanner{samplePlanner{variants: []*v1.FulfillmentVariant{v}}}}
	s.SetRouterProvider(resultProvider{groupingProvider{orderProvider{&fakeRouterProvider{}, next.samplePlanner}, next}})
	if got, err := s.PreviewRoute(ctx, routeAdmin, MediaTypeSeries, detail.ID, 1); err != nil || len(got.Jobs) != 1 {
		t.Fatalf("negotiated provider rejected a host override: %v", err)
	}
}
