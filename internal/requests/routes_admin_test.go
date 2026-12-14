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

// A server of another plugin (Seerr) has no 4K switch of ours and takes both
// versions, so routing can send it either.
func TestRoutesSendEitherVersionToSelfRoutedServers(t *testing.T) {
	store := routingStore(RoutingFacts{})
	seerr := routerInst("seerr")
	seerr.CapabilityID, seerr.PluginConfig = "seerr", map[string]any{}
	seerr.SupportedMediaTypes = []string{"movie"}
	store.integrations = append(store.integrations, seerr)
	svc := newTestServiceWithTMDB(store, &fakeTMDBClient{})

	route := Route{MediaType: MediaTypeMovie, Name: "Anime", Enabled: true,
		Conditions: RouteConditions{Anime: boolPtr(true)},
		HD:         RouteDestination{IntegrationID: "seerr"}, UHD: RouteDestination{IntegrationID: "seerr"}}
	if err := svc.validateRoute(context.Background(), &route); err != nil {
		t.Fatalf("Seerr for both versions: %v", err)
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
