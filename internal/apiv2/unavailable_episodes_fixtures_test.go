package apiv2

import (
	"context"
	"net/http"
	"testing"

	"github.com/Silo-Server/silo-server/internal/config"
)

type catalogSettingValues map[string]string

func (v catalogSettingValues) Get(_ context.Context, key string) (string, error) { return v[key], nil }

func unavailableEpisodesFixtureCases() []fixtureCase {
	viewer := with(bearer(memberToken), "X-Profile-Id", "p-owner")
	problem := "#/components/schemas/Problem"
	return []fixtureCase{
		{name: "get_unavailable_episodes_capability_ok", operationID: "getUnavailableEpisodesCapability",
			scenario: "The capability document a client reads before listing a season's episodes that have no file.",
			method:   http.MethodGet, path: "/api/v2/capabilities/unavailable-episodes", headers: viewer,
			status: http.StatusOK, assertHeaders: []string{"Content-Type", "Cache-Control"}, schema: "#/components/schemas/UnavailableEpisodesCapability"},
		{name: "get_unavailable_episodes_capability_authentication_required", operationID: "getUnavailableEpisodesCapability",
			scenario: "The capability document without a credential.",
			method:   http.MethodGet, path: "/api/v2/capabilities/unavailable-episodes",
			status: http.StatusUnauthorized, assertHeaders: []string{"Content-Type", "Cache-Control"}, schema: problem},
		{name: "list_catalog_item_unavailable_episodes_ok", operationID: "listCatalogItemUnavailableEpisodes",
			scenario: "A season's dated episodes with no file: one aired and missing, one still to air. They carry no files.",
			method:   http.MethodGet, path: "/api/v2/catalog/items/series:signal-harbor-S01/unavailable-episodes", headers: viewer,
			status: http.StatusOK, assertHeaders: []string{"Content-Type", "Cache-Control"}, schema: "#/components/schemas/EpisodeCollection"},
		{name: "list_catalog_item_unavailable_episodes_not_found", operationID: "listCatalogItemUnavailableEpisodes",
			scenario: "A season the viewer cannot see, or that does not exist, answers 404 like the season's episode list.",
			method:   http.MethodGet, path: "/api/v2/catalog/items/series:hidden-S01/unavailable-episodes", headers: viewer,
			status: http.StatusNotFound, assertHeaders: []string{"Content-Type", "Cache-Control"}, schema: problem},
		{name: "list_catalog_item_unavailable_episodes_authentication_required", operationID: "listCatalogItemUnavailableEpisodes",
			scenario: "The list without a credential.",
			method:   http.MethodGet, path: "/api/v2/catalog/items/series:signal-harbor-S01/unavailable-episodes",
			status: http.StatusUnauthorized, assertHeaders: []string{"Content-Type", "Cache-Control"}, schema: problem},
		{name: "list_catalog_item_unavailable_seasons_ok", operationID: "listCatalogItemUnavailableSeasons",
			scenario: "A series' seasons with no file, split at the viewer's local date: a missing season and an upcoming one.",
			method:   http.MethodGet, path: "/api/v2/catalog/items/series:signal-harbor/unavailable-seasons?today=2025-01-18", headers: viewer,
			status: http.StatusOK, assertHeaders: []string{"Content-Type", "Cache-Control"}, schema: "#/components/schemas/UnavailableSeasonCollection"},
		{name: "list_catalog_item_unavailable_seasons_not_found", operationID: "listCatalogItemUnavailableSeasons",
			scenario: "A series the viewer cannot see, or that does not exist, answers 404 like its season list.",
			method:   http.MethodGet, path: "/api/v2/catalog/items/series:hidden/unavailable-seasons", headers: viewer,
			status: http.StatusNotFound, assertHeaders: []string{"Content-Type", "Cache-Control"}, schema: problem},
		{name: "list_catalog_item_unavailable_seasons_invalid_today", operationID: "listCatalogItemUnavailableSeasons",
			scenario: "A today the server cannot use as a date.",
			method:   http.MethodGet, path: "/api/v2/catalog/items/series:signal-harbor/unavailable-seasons?today=0000-01-01", headers: viewer,
			status: http.StatusUnprocessableEntity, assertHeaders: []string{"Content-Type", "Cache-Control"}, schema: problem},
		{name: "list_catalog_item_unavailable_seasons_empty_today_while_off", operationID: "listCatalogItemUnavailableSeasons",
			scenario: "An empty today is malformed, also while an administrator has turned the feature off.",
			deps: func(_ *testing.T, deps *Dependencies) {
				deps.CatalogSettings = catalogSettingValues{config.CatalogShowUnavailableEpisodesSettingKey: "false"}
			},
			method: http.MethodGet, path: "/api/v2/catalog/items/series:signal-harbor/unavailable-seasons?today=", headers: viewer,
			status: http.StatusUnprocessableEntity, assertHeaders: []string{"Content-Type", "Cache-Control"}, schema: problem},
		{name: "list_catalog_item_unavailable_seasons_authentication_required", operationID: "listCatalogItemUnavailableSeasons",
			scenario: "The list without a credential.",
			method:   http.MethodGet, path: "/api/v2/catalog/items/series:signal-harbor/unavailable-seasons",
			status: http.StatusUnauthorized, assertHeaders: []string{"Content-Type", "Cache-Control"}, schema: problem},
		{name: "get_catalog_item_request_state_requestable", operationID: "getCatalogItemRequestState",
			scenario: "A season the viewer can request: the answer carries the createRequest body for exactly that season.",
			method:   http.MethodGet, path: "/api/v2/catalog/items/series:signal-harbor-S01/request-state", headers: viewer,
			status: http.StatusOK, assertHeaders: []string{"Content-Type", "Cache-Control"}, schema: "#/components/schemas/CatalogItemRequestState"},
		{name: "get_catalog_item_request_state_requested", operationID: "getCatalogItemRequestState",
			scenario: "A season someone else's active request already covers: the viewer did not make it and does not follow it yet, so the card can offer following it by tmdb_id.",
			method:   http.MethodGet, path: "/api/v2/catalog/items/series:signal-harbor-S02/request-state", headers: viewer,
			status: http.StatusOK, assertHeaders: []string{"Content-Type", "Cache-Control"}, schema: "#/components/schemas/CatalogItemRequestState"},
		{name: "get_catalog_item_request_state_not_found", operationID: "getCatalogItemRequestState",
			scenario: "A season the viewer cannot see, or that does not exist.",
			method:   http.MethodGet, path: "/api/v2/catalog/items/series:hidden-S01/request-state", headers: viewer,
			status: http.StatusNotFound, assertHeaders: []string{"Content-Type", "Cache-Control"}, schema: problem},
		{name: "get_catalog_item_request_state_invalid_library_id", operationID: "getCatalogItemRequestState",
			scenario: "A library_id that is not a positive integer identifier.",
			method:   http.MethodGet, path: "/api/v2/catalog/items/series:signal-harbor-S01/request-state?library_id=abc", headers: viewer,
			status: http.StatusUnprocessableEntity, assertHeaders: []string{"Content-Type", "Cache-Control"}, schema: problem},
		{name: "get_catalog_item_request_state_authentication_required", operationID: "getCatalogItemRequestState",
			scenario: "The request state without a credential.",
			method:   http.MethodGet, path: "/api/v2/catalog/items/series:signal-harbor-S01/request-state",
			status: http.StatusUnauthorized, assertHeaders: []string{"Content-Type", "Cache-Control"}, schema: problem},
	}
}
