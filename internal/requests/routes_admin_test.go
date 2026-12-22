package requests

import (
	"context"
	"errors"
	"testing"

	"github.com/Silo-Server/silo-server/internal/metadata/tmdb"
)

var routeAdmin = Viewer{UserID: 1, IsAdmin: true}

// fakeRouteStore adds the route writes the administration calls make.
type fakeRouteStore struct{ *fakeStore }

func (f fakeRouteStore) GetRoute(_ context.Context, id string) (*Route, error) {
	for _, route := range f.routes {
		if route.ID == id {
			return &route, nil
		}
	}
	return nil, ErrNotFound
}

func (f fakeRouteStore) SaveRouteConditional(_ context.Context, route Route, _ int64) (*Route, error) {
	return &route, nil
}

func (f fakeRouteStore) DeleteRouteConditional(context.Context, string, int64) error { return nil }

func (f fakeRouteStore) ReorderRoutes(context.Context, MediaType, []string) error { return nil }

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
	svc := newTestService(store)
	svc.store = fakeRouteStore{store}

	route := Route{MediaType: MediaTypeMovie, Name: "Anime", Enabled: true,
		Conditions: RouteConditions{Anime: boolPtr(true)},
		HD:         RouteDestination{IntegrationID: "seerr"}, UHD: RouteDestination{IntegrationID: "seerr"}}
	if _, err := svc.CreateRoute(context.Background(), routeAdmin, route); err != nil {
		t.Fatalf("Seerr for both versions: %v", err)
	}
}

// Routing facts hold networks for series and studios for movies, so the other
// pairs are refused, except one a saved rule already has: switching that rule
// off sends its conditions back.
func TestRouteConditionsFitTheMediaType(t *testing.T) {
	const saved = "saved"
	for _, tc := range []struct {
		name       string
		id         string
		mediaType  MediaType
		conditions RouteConditions
		refused    string
	}{
		{name: "network on a movie rule", mediaType: MediaTypeMovie, conditions: RouteConditions{NetworkIDs: []int{49}}, refused: "conditions.network_ids"},
		{name: "excluded network on a movie rule", mediaType: MediaTypeMovie, conditions: RouteConditions{ExcludeNetworkIDs: []int{49}}, refused: "conditions.exclude_network_ids"},
		{name: "studio on a series rule", mediaType: MediaTypeSeries, conditions: RouteConditions{CompanyIDs: []int{3}}, refused: "conditions.company_ids"},
		{name: "excluded studio on a series rule", mediaType: MediaTypeSeries, conditions: RouteConditions{ExcludeCompanyIDs: []int{3}}, refused: "conditions.exclude_company_ids"},
		{name: "studio on a movie rule", mediaType: MediaTypeMovie, conditions: RouteConditions{CompanyIDs: []int{3}}},
		{name: "saved network kept", id: saved, conditions: RouteConditions{NetworkIDs: []int{49, 213}}},
		{name: "saved network changed", id: saved, conditions: RouteConditions{NetworkIDs: []int{49, 50}}, refused: "conditions.network_ids"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := routingStore(RoutingFacts{})
			store.routes = append(store.routes, Route{ID: saved, MediaType: MediaTypeMovie, Name: "HBO", Enabled: true,
				SkipUHD: true, Conditions: RouteConditions{NetworkIDs: []int{49, 213}}, Revision: 1},
				Route{ID: FallbackRouteID(MediaTypeSeries), MediaType: MediaTypeSeries, Name: "Everything else", Enabled: true,
					IsFallback: true, HD: RouteDestination{IntegrationID: "sonarr-hd"}})
			svc := newTestService(store)
			svc.store = fakeRouteStore{store}

			route := Route{ID: tc.id, MediaType: tc.mediaType, Name: "HBO", SkipUHD: true, Conditions: tc.conditions}
			var err error
			if tc.id == "" {
				_, err = svc.CreateRoute(context.Background(), routeAdmin, route)
			} else {
				_, err = svc.UpdateRouteConditional(context.Background(), routeAdmin, route, 1)
			}
			if tc.refused == "" {
				if err != nil {
					t.Fatalf("err = %v, want the rule saved", err)
				}
				return
			}
			refused, ok := errors.AsType[*ValidationError](err)
			if !ok || len(refused.FieldErrors) != 1 || refused.FieldErrors[tc.refused] == "" {
				t.Fatalf("err = %#v, want only %s refused", err, tc.refused)
			}
		})
	}
}
