package requests

import (
	"context"
	"errors"
	"testing"

	"github.com/Silo-Server/silo-server/internal/metadata/tmdb"
)

var routeAdmin = Viewer{UserID: 1, IsAdmin: true}

func TestRouteAdministrationRequiresAdmin(t *testing.T) {
	svc := newTestService(newFakeStore())
	member := Viewer{UserID: 2}
	if _, err := svc.ListRoutesAdmin(context.Background(), member); !errors.Is(err, ErrForbidden) {
		t.Fatalf("list: err = %v", err)
	}
	if _, err := svc.CreateRoute(context.Background(), member, Route{}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("create: err = %v", err)
	}
	if _, err := svc.PreviewRoute(context.Background(), member, MediaTypeMovie, 1, 0); !errors.Is(err, ErrForbidden) {
		t.Fatalf("preview: err = %v", err)
	}
}

func TestPreviewRoute(t *testing.T) {
	store := routingStore(RoutingFacts{})
	svc := newTestServiceWithTMDB(store, &fakeTMDBClient{detail: &tmdb.MediaDetail{ID: 129, KeywordIDs: []int{210024}}})

	preview, err := svc.PreviewRoute(context.Background(), routeAdmin, MediaTypeMovie, 129, 7)
	if err != nil {
		t.Fatalf("preview: %v", err)
	}
	if !preview.Facts.Anime || len(preview.Tiers) != 2 {
		t.Fatalf("preview = %+v", preview)
	}
	hd, uhd := preview.Tiers[0], preview.Tiers[1]
	if hd.RouteName != "Anime" || hd.IntegrationName != "radarr-anime" || uhd.RouteName != "Everything else" {
		t.Fatalf("tiers = %+v", preview.Tiers)
	}
}

// The older provider only offers a second order when it is enabled.
func TestRoutesSendEitherVersionToSelfRoutedServers(t *testing.T) {
	store := routingStore(RoutingFacts{})
	seerr := routerInst("seerr")
	seerr.PluginID, seerr.CapabilityID = "silo.requests.seerr", "seerr"
	seerr.PluginConfig = map[string]any{"supports_4k": true}
	seerr.SupportedMediaTypes = []string{"movie"}
	store.integrations = append(store.integrations, seerr)
	svc := newTestServiceWithTMDB(store, &fakeTMDBClient{})

	route := Route{MediaType: MediaTypeMovie, Name: "Anime", Enabled: true,
		Conditions: RouteConditions{Anime: boolPtr(true)},
		HD:         RouteDestination{IntegrationID: "seerr"}, UHD: RouteDestination{IntegrationID: "seerr"}}
	if err := svc.validateRoute(context.Background(), &route); err != nil {
		t.Fatalf("Seerr for both versions: %v", err)
	}
	delete(seerr.PluginConfig, "supports_4k")
	if err := svc.validateRoute(t.Context(), &route); err == nil {
		t.Fatal("saved a 4K destination on a server that cannot accept it")
	}
	conns, _, _, err := svc.resolveRouterConnections(t.Context(), &fulfillContext{integrations: []Integration{seerr}}, MediaTypeMovie)
	if err != nil || len(conns) != 1 || routerQualityConfigured(Quality2160p, conns) {
		t.Fatalf("unconfigured 4K request would be submitted: %v", err)
	}
}

func TestLegacyRouteOwnershipDatabase(t *testing.T) {
	repo, pool := routerRebindRepository(t)
	ctx := t.Context()
	installRouterPlugin(t, pool, 1, "example.desk", "arr")
	installRouterPlugin(t, pool, 2, "silo.requests.arr", "arr")
	desk := Integration{ID: "desk", Name: "Desk", Enabled: true, InstallationID: new(1), CapabilityID: "arr",
		SupportedMediaTypes: []string{"series"}, PluginConfig: map[string]any{"service_kind": "radarr"}}
	if _, err := repo.SaveIntegrationWithDefaults(ctx, desk, true); err != nil {
		t.Fatal(err)
	}
	if routes, err := repo.ListRoutes(ctx); err != nil || len(routes) != 0 {
		t.Fatalf("private fields created routing rules: %+v %v", routes, err)
	}
	legacy := Integration{ID: "films", Name: "Films", Enabled: true, InstallationID: new(2), CapabilityID: "arr",
		SupportedMediaTypes: []string{"movie"}, PluginConfig: map[string]any{"service_kind": "radarr"}}
	if _, err := repo.SaveIntegrationWithDefaults(ctx, legacy, true); err != nil {
		t.Fatal(err)
	}
	fallback, err := repo.GetRoute(ctx, FallbackRouteID(MediaTypeMovie))
	if err != nil || fallback.HD.IntegrationID != legacy.ID {
		t.Fatalf("legacy fallback: %+v %v", fallback, err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO request_routing(mode,plan_movies) VALUES ('standard',true)`); err != nil {
		t.Fatal(err)
	}
	action := *fallback
	action.HD = RouteDestination{}
	action.Actions = []RouteAction{{Slot: "original", IntegrationID: legacy.ID, VariantID: "default", Required: true}}
	if _, err := repo.SaveRouteConditional(ctx, action, fallback.Revision); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.UpdateRoutingModeConditional(ctx, RoutingAdvanced, -1); err != nil {
		t.Fatal(err)
	}
	if rule, err := repo.GetRoute(ctx, fallback.ID); err != nil || len(rule.Actions) != 1 || rule.HD.IntegrationID != "" {
		t.Fatalf("reactivated action rule acquired a tier destination: %+v %v", rule, err)
	}
	fallback.Actions = []RouteAction{}
	if _, err := repo.SaveRouteConditional(ctx, *fallback, -1); err != nil {
		t.Fatal(err)
	}
	// Editor payloads omit plugin_id. The repository must still enforce
	// the actual destination's constraints under the routing lock.
	legacy.PluginConfig["service_kind"] = "sonarr"
	if _, err := repo.UpdateIntegrationConditional(ctx, legacy, -1); err == nil {
		t.Fatal("changed a routed movie destination to the wrong provider media")
	}
	if err := repo.DeleteIntegration(ctx, legacy.ID); err != nil {
		t.Fatalf("unrelated private field kept a sole fallback in use: %v", err)
	}
	desk.SupportedMediaTypes = []string{"movie"}
	desk.PluginConfig["service_kind"] = "ticket"
	if _, err := repo.UpdateIntegrationConditional(ctx, desk, -1); err != nil {
		t.Fatal(err)
	}
	legacy.PluginConfig["service_kind"] = "radarr"
	if _, err := repo.SaveIntegrationWithDefaults(ctx, legacy, true); err != nil {
		t.Fatal(err)
	}
	if routes, err := repo.ListRoutes(ctx); err != nil || len(routes) != 0 {
		t.Fatalf("existing movie provider was silently replaced: %+v %v", routes, err)
	}
}

func TestRouteActionsDatabase(t *testing.T) {
	repo, pool := routerRebindRepository(t)
	ctx := t.Context()
	installRouterPlugin(t, pool, 1, "desk", "orders")
	insertRouterServer(t, repo, "dest", "orders", 1)
	r := Route{ID: "fallback-movie", Name: "Default", MediaType: MediaTypeMovie, Enabled: true, IsFallback: true, Actions: []RouteAction{{Slot: "original", IntegrationID: "dest", VariantID: "standard", Required: true}}}
	if _, err := pool.Exec(ctx, `INSERT INTO request_routing(mode,plan_series) VALUES ('advanced',true)`); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.SaveRouteConditional(ctx, r, 0); err == nil {
		t.Fatal("saved movie actions while only series plans were active")
	}
	if _, err := pool.Exec(ctx, `UPDATE request_routing SET plan_movies=true`); err != nil {
		t.Fatal(err)
	}
	got, err := repo.SaveRouteConditional(ctx, r, 0)
	if err != nil || len(got.Actions) != 1 || got.Actions[0].VariantID != "standard" {
		t.Fatalf("round trip: %+v %v", got, err)
	}
	server, err := repo.GetIntegration(ctx, "dest")
	if err != nil {
		t.Fatal(err)
	}
	server.SupportedMediaTypes = []string{"series"}
	if _, err = repo.UpdateIntegrationConditional(ctx, *server, -1); err == nil {
		t.Fatal("an action destination stopped accepting its routed media type")
	}
	got.Actions = nil
	if _, err = repo.SaveRouteConditional(ctx, *got, got.Revision); !errors.Is(err, ErrStaleRevision) {
		t.Fatalf("legacy edit: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE request_routing SET mode='standard',plan_movies=false`); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.UpdateRoutingModeConditional(ctx, RoutingAdvanced, -1); err == nil {
		t.Fatal("resumed dormant action rules after a pause")
	}
}

type previewActivationStore struct {
	*fakeStore
	RoutingModeStore
	settings RoutingSettings
}

func (s *previewActivationStore) GetRoutingSettings(context.Context) (RoutingSettings, error) {
	return s.settings, nil
}
