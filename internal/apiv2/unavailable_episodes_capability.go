package apiv2

import (
	"context"
	"net/http"
	"strings"

	"github.com/Silo-Server/silo-server/internal/config"
)

// UnavailableEpisodesCapability reports that the server lists a season's
// episodes no library has a file for (listCatalogItemUnavailableEpisodes) and
// answers a season's request state (getCatalogItemRequestState);
// UnavailableSeasons says it also lists a series' seasons no library has a
// file for (listCatalogItemUnavailableSeasons).
type UnavailableEpisodesCapability struct {
	Capability
	UnavailableSeasons bool `json:"unavailable_seasons,omitempty" doc:"The server also lists a series' seasons no library has a file for (listCatalogItemUnavailableSeasons). Absent on servers that predate it, or while the capability state is disabled."`
}

// UnavailableEpisodesCapabilityOutput is the getUnavailableEpisodesCapability response.
type UnavailableEpisodesCapabilityOutput struct {
	Status       int
	ETag         string `header:"ETag"`
	CacheControl string `header:"Cache-Control"`
	Body         UnavailableEpisodesCapability
}

func registerUnavailableEpisodesCapability(reg *Registry) {
	Register(reg, withOrigins(viewerOperation(humaOp(http.MethodGet, Prefix+"/capabilities/unavailable-episodes", "getUnavailableEpisodesCapability", "catalog",
		"Whether the server lists a season's upcoming and missing episodes (listCatalogItemUnavailableEpisodes) and answers a season's request state (getCatalogItemRequestState), so season pages can show them among the episodes the library has; with unavailable_seasons, also a series' missing and upcoming seasons (listCatalogItemUnavailableSeasons). state is disabled while an administrator has turned the feature off (catalog.show_unavailable_episodes); the lists then answer nothing and the request state none.")), grantedCapability), reg.getUnavailableEpisodesCapability)
}

func (reg *Registry) getUnavailableEpisodesCapability(ctx context.Context, _ *CapabilityInput) (*UnavailableEpisodesCapabilityOutput, error) {
	if !reg.unavailableEpisodesShown(ctx) {
		return &UnavailableEpisodesCapabilityOutput{
			CacheControl: cacheControlPrivateNoCache,
			Body:         UnavailableEpisodesCapability{Capability: Capability{State: StateDisabled}},
		}, nil
	}
	return &UnavailableEpisodesCapabilityOutput{
		CacheControl: cacheControlPrivateNoCache,
		Body:         UnavailableEpisodesCapability{Capability: Capability{State: StateAvailable}, UnavailableSeasons: true},
	}, nil
}

// unavailableEpisodesShown reads catalog.show_unavailable_episodes, the
// administrator's switch for the whole feature. Only "false" turns it off; an
// unset value or a read failure keeps the default (on), since the switch only
// hides cards and protects nothing.
func (reg *Registry) unavailableEpisodesShown(ctx context.Context) bool {
	if reg.deps.CatalogSettings == nil {
		return true
	}
	value, err := reg.deps.CatalogSettings.Get(ctx, config.CatalogShowUnavailableEpisodesSettingKey)
	if err != nil {
		return true
	}
	return !strings.EqualFold(strings.TrimSpace(value), "false")
}
