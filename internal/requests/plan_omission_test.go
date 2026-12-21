package requests

import (
	"context"
	"encoding/json"
	"testing"

	v1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"google.golang.org/grpc"

	"github.com/Silo-Server/silo-server/internal/metadata/tmdb"
)

type partialPlanner struct {
	samplePlanner
	reason string
}

func (p partialPlanner) Plan(_ context.Context, r *v1.PlanRequest, _ ...grpc.CallOption) (*v1.PlanResponse, error) {
	response := new(v1.PlanResponse)
	for _, a := range r.Actions {
		if a.VariantId == "dub" {
			response.Omissions = append(response.Omissions, &v1.FulfillmentOmission{ActionId: a.Id, Reason: &v1.FulfillmentDiagnostic{Code: "unavailable", Message: p.reason}})
			continue
		}
		response.Jobs = append(response.Jobs, &v1.FulfillmentJob{Key: a.Id, ConnectionId: a.ConnectionId, VariantId: a.VariantId, ActionIds: []string{a.Id}})
	}
	return response, nil
}

func TestOptionalOrdersInPreview(t *testing.T) {
	st := newFakeStore()
	st.integrations = []Integration{routerInst("films"), routerInstOn("language", 2)}
	st.routes = []Route{{ID: "fallback-movie", MediaType: MediaTypeMovie, Enabled: true, IsFallback: true, Actions: []RouteAction{
		{Slot: "original", IntegrationID: "films", VariantID: "original", Required: true},
		{Slot: "extra", IntegrationID: "language", VariantID: "dub"},
	}}}
	svc := newTestServiceWithTMDB(st, &fakeTMDBClient{detail: &tmdb.MediaDetail{ID: 550}})
	svc.store = &previewActivationStore{fakeStore: st, settings: RoutingSettings{Mode: RoutingAdvanced, PlanMovies: true}}
	p := &partialPlanner{samplePlanner: samplePlanner{variants: []*v1.FulfillmentVariant{{Id: "original", Label: "Original"}, {Id: "dub", Label: "French dub"}}}, reason: "No French audio available."}
	svc.SetRouterProvider(groupingProvider{orderProvider{&fakeRouterProvider{}, p.samplePlanner}, p})
	preview := func() (*RoutePreview, error) {
		return svc.PreviewRoute(t.Context(), routeAdmin, MediaTypeMovie, 550, 1)
	}
	for _, owner := range []int{2, 1} {
		st.integrations[1].InstallationID = new(owner)
		got, err := preview()
		if err != nil || len(got.Jobs) != 1 || len(got.Omissions) != 1 {
			t.Fatalf("owner %d: %+v %v", owner, got, err)
		}
		skipped := got.Omissions[0]
		if skipped.Variant != "French dub" || skipped.Reason != p.reason {
			t.Fatalf("unexpected omission: %+v", skipped)
		}
		var stored plannedJob
		if err := json.Unmarshal(got.Jobs[0].Job, &stored); err != nil || len(stored.Omissions) != 1 || stored.Omissions[0] != skipped {
			t.Fatalf("lost omission: %v", err)
		}
	}
	p.reason = st.integrations[0].APIKeyRef
	if _, err := preview(); err == nil {
		t.Fatal("omission exposed a sibling credential")
	}
	p.reason = "Unavailable"
	st.routes[0].Actions[1].Required = true
	if _, err := preview(); err == nil {
		t.Fatal("missing required job accepted")
	}
}

type mixedOwners struct{ groupingProvider }

func (p mixedOwners) RouterFeatures(_ context.Context, id int, _ string) (RouterFeatures, error) {
	if id == 2 {
		return RouterFeatures{}, nil
	}
	return RouterFeatures{FulfillmentRevision: 1}, nil
}

func TestNamedActionsIgnoreUnrelatedLegacyInstallation(t *testing.T) {
	st := newFakeStore()
	st.integrations = []Integration{routerInst("films"), routerInstOn("legacy", 2)}
	st.routes = []Route{{ID: "fallback-movie", MediaType: MediaTypeMovie, Enabled: true, IsFallback: true, Actions: []RouteAction{
		{Slot: "original", IntegrationID: "films", VariantID: "original", Required: true},
		{Slot: "extra", IntegrationID: "films", VariantID: "dub"},
	}}}
	svc := newTestServiceWithTMDB(st, &fakeTMDBClient{detail: &tmdb.MediaDetail{ID: 550}})
	svc.store = &previewActivationStore{fakeStore: st, settings: RoutingSettings{Mode: RoutingAdvanced, PlanMovies: true}}
	p := samplePlanner{variants: []*v1.FulfillmentVariant{{Id: "original", Label: "Original"}}}
	svc.SetRouterProvider(mixedOwners{groupingProvider{orderProvider{&fakeRouterProvider{}, p}, p}})
	got, err := svc.PreviewRoute(t.Context(), routeAdmin, MediaTypeMovie, 550, 1)
	if err != nil || len(got.Jobs) != 1 || len(got.Omissions) != 1 || got.Omissions[0].Reason == "" {
		t.Fatalf("missing offer was lost: %+v %v", got, err)
	}
	st.routes[0].Actions[0].IntegrationID = "legacy"
	if _, err := svc.PreviewRoute(t.Context(), routeAdmin, MediaTypeMovie, 550, 1); err == nil {
		t.Fatal("selected legacy owner bypassed the plan")
	}
}
