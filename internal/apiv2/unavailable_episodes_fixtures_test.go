package apiv2

import "net/http"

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
			method:   http.MethodGet, path: "/api/v2/catalog/items/series:severance-S01/unavailable-episodes", headers: viewer,
			status: http.StatusOK, assertHeaders: []string{"Content-Type", "Cache-Control"}, schema: "#/components/schemas/EpisodeCollection"},
		{name: "list_catalog_item_unavailable_episodes_not_found", operationID: "listCatalogItemUnavailableEpisodes",
			scenario: "A season the viewer cannot see, or that does not exist, answers 404 like the season's episode list.",
			method:   http.MethodGet, path: "/api/v2/catalog/items/series:hidden-S01/unavailable-episodes", headers: viewer,
			status: http.StatusNotFound, assertHeaders: []string{"Content-Type", "Cache-Control"}, schema: problem},
		{name: "list_catalog_item_unavailable_episodes_authentication_required", operationID: "listCatalogItemUnavailableEpisodes",
			scenario: "The list without a credential.",
			method:   http.MethodGet, path: "/api/v2/catalog/items/series:severance-S01/unavailable-episodes",
			status: http.StatusUnauthorized, assertHeaders: []string{"Content-Type", "Cache-Control"}, schema: problem},
	}
}
