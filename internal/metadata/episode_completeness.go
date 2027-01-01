package metadata

import (
	"context"
	"strings"
	"time"

	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/providerid"
	"github.com/Silo-Server/silo-server/internal/titleutil"
)

const EpisodeRecentStillWindow = 45 * 24 * time.Hour

func pluginEpisodeIDs(installation int, capability string, ids map[string]string) models.EpisodeProviderIDs {
	id := strings.TrimSpace(ids[capability])
	if installation <= 0 || !providerid.IsCustomEpisodeID(capability, id) {
		return nil
	}
	return models.EpisodeProviderIDs{models.EpisodeProviderKey(installation, capability): {capability: id}}
}

// SetLocalEpisodeIDs records only the extra IDs from a sidecar that names
// this episode. Keep the source distinct from a plugin with the same ID type.
func (e *EpisodeResult) SetLocalEpisodeIDs(capability string) {
	var extra map[string]string
	for k, id := range e.ProviderIDs {
		if providerid.IsCustomEpisodeID(k, id) {
			if extra == nil {
				extra = make(map[string]string)
			}
			extra[k] = id
		}
	}
	if len(extra) > 0 {
		e.customIDs = models.EpisodeProviderIDs{models.EpisodeProviderKey(0, capability): extra}
	}
}

func episodeHasProviderMatch(ep *models.Episode) bool {
	if ep == nil || strings.EqualFold(strings.TrimSpace(ep.MetadataSource), "scanner_fallback") {
		return false
	}
	// A missing title is stored as "Episode N". A custom ID alone must
	// not turn that placeholder into a completed episode.
	return ep.HasCatalogID() || ep.CustomMatch && !titleutil.IsNumberedEpisodeTitle(ep.Title, ep.EpisodeNumber)
}

// LoadEpisodeMatches marks the episodes a plugin's or an NFO's own ID matches.
// Call it on episodes read from repo before EpisodeHasActionableMetadataDebt,
// which otherwise takes them for unmatched. Ordinary reads skip its query.
func LoadEpisodeMatches(ctx context.Context, repo any, episodes ...*models.Episode) error {
	loader, ok := repo.(interface {
		LoadCustomMatches(ctx context.Context, episodes []*models.Episode, eligible func(manifest []byte) bool) error
	})
	if !ok {
		return nil
	}
	return loader.LoadCustomMatches(ctx, episodes, func(manifest []byte) bool {
		return providerEligibleForFallback(manifest, "episode")
	})
}

// EpisodeHasActionableMetadataDebt returns true when another provider refresh
// can reasonably be expected to improve the episode metadata. Load ep's matches
// first (LoadEpisodeMatches).
func EpisodeHasActionableMetadataDebt(ep *models.Episode, now time.Time) bool {
	if ep == nil {
		return false
	}
	if strings.TrimSpace(ep.Title) == "" {
		return true
	}
	if strings.EqualFold(strings.TrimSpace(ep.MetadataSource), "scanner_fallback") {
		return true
	}
	if !episodeHasProviderMatch(ep) {
		return true
	}
	recentOrUndated := ep.AirDate == nil || !ep.AirDate.Before(now.Add(-EpisodeRecentStillWindow))
	// "TBA"/"TBD" is only a likely placeholder while the episode is undated or
	// recent; an older provider-matched episode can genuinely carry that title.
	if recentOrUndated && titleutil.IsProvisionalEpisodeTitle(ep.Title) {
		return true
	}
	if ep.AirDate != nil && recentOrUndated && strings.TrimSpace(ep.StillPath) == "" {
		return true
	}
	return false
}
