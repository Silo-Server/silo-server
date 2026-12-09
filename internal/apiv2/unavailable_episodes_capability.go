package apiv2

import (
	"context"
	"net/http"
)

// UnavailableEpisodesCapability reports that the server lists a season's
// episodes no library has a file for (listCatalogItemUnavailableEpisodes) and
// answers a season's request state (getCatalogItemRequestState).
type UnavailableEpisodesCapability struct {
	Capability
}

// UnavailableEpisodesCapabilityOutput is the getUnavailableEpisodesCapability response.
type UnavailableEpisodesCapabilityOutput struct {
	Status       int
	ETag         string `header:"ETag"`
	CacheControl string `header:"Cache-Control"`
	Body         UnavailableEpisodesCapability
}

func registerUnavailableEpisodesCapability(reg *Registry) {
	Register(reg, viewerOperation(humaOp(http.MethodGet, Prefix+"/capabilities/unavailable-episodes", "getUnavailableEpisodesCapability", "catalog",
		"Whether the server lists a season's upcoming and missing episodes (listCatalogItemUnavailableEpisodes) and answers a season's request state (getCatalogItemRequestState), so season pages can show them among the episodes the library has.")), reg.getUnavailableEpisodesCapability)
}

func (reg *Registry) getUnavailableEpisodesCapability(context.Context, *CapabilityInput) (*UnavailableEpisodesCapabilityOutput, error) {
	return &UnavailableEpisodesCapabilityOutput{
		CacheControl: cacheControlPrivateNoCache,
		Body:         UnavailableEpisodesCapability{Capability: Capability{State: StateAvailable}},
	}, nil
}
