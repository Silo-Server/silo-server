package requests

import (
	"context"
	"testing"

	v1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"google.golang.org/grpc"

	"github.com/Silo-Server/silo-server/internal/metadata/tmdb"
)

type defaultConnectionPlanner struct {
	samplePlanner
}

func (p defaultConnectionPlanner) DescribeConnection(ctx context.Context, r *v1.DescribeConnectionRequest, opts ...grpc.CallOption) (*v1.DescribeConnectionResponse, error) {
	d, err := p.samplePlanner.DescribeConnection(ctx, r, opts...)
	d.SupportsDelegation = r.Connection.Config.AsMap()["explicit_only"] != true
	if r.Connection.Config.AsMap()["different"] == true {
		d.Variants = []*v1.FulfillmentVariant{{Id: "regular", Label: "Regular", IsDefault: true, Attributes: &v1.FulfillmentAttributes{AudioLanguage: "fr"}}}
	}
	return d, err
}

func (p defaultConnectionPlanner) ValidateDestination(_ context.Context, r *v1.ValidateDestinationRequest, _ ...grpc.CallOption) (*v1.ValidateDestinationResponse, error) {
	if r.Action.ConnectionId == "" && r.Connection.Config.AsMap()["missing_default"] == true {
		return &v1.ValidateDestinationResponse{FieldErrors: map[string]string{"default": "No provider default configured."}}, nil
	}
	return &v1.ValidateDestinationResponse{}, nil
}

func (p defaultConnectionPlanner) Plan(_ context.Context, r *v1.PlanRequest, _ ...grpc.CallOption) (*v1.PlanResponse, error) {
	out := new(v1.PlanResponse)
	for _, a := range r.Actions {
		for _, c := range r.Connections {
			if a.ConnectionId == c.Id || a.ConnectionId == "" && c.Config.AsMap()["preferred"] == true {
				out.Jobs = append(out.Jobs, &v1.FulfillmentJob{Key: c.Id, ActionIds: []string{a.Id}, VariantId: a.VariantId, ConnectionId: c.Id})
			}
		}
	}
	return out, nil
}

func TestDelegatedPreviewChoosesOneProviderDefault(t *testing.T) {
	st := newFakeStore()
	st.integrations = []Integration{routerInst("films"), routerInst("other")}
	st.integrations[1].PluginConfig = map[string]any{"preferred": true}
	svc := newTestServiceWithTMDB(st, &fakeTMDBClient{detail: &tmdb.MediaDetail{ID: 550}})
	svc.store = &previewActivationStore{fakeStore: st, settings: RoutingSettings{Mode: RoutingAdvanced, PlanMovies: true}}
	p := defaultConnectionPlanner{samplePlanner{variants: []*v1.FulfillmentVariant{{Id: "regular", Label: "Regular", IsDefault: true}}}}
	svc.SetRouterProvider(groupingProvider{orderProvider{&fakeRouterProvider{}, p.samplePlanner}, p})
	preview := func() (*RoutePreview, error) {
		return svc.PreviewRoute(t.Context(), routeAdmin, MediaTypeMovie, 550, 1)
	}
	if got, err := preview(); err != nil || len(got.Jobs) != 1 || got.Jobs[0].IntegrationID != "other" {
		t.Fatalf("plugin default: %+v %v", got, err)
	}

	for _, key := range []string{"preferred", "explicit_only", "different", "missing_default"} {
		st.integrations[0].PluginConfig = map[string]any{key: true}
		if _, err := preview(); err == nil {
			t.Fatalf("unexpected delegation with %s", key)
		}
	}
	st.integrations[0] = routerInstOn("films", 2)
	if _, err := preview(); err == nil {
		t.Fatal("delegation crossed owners")
	}
}
