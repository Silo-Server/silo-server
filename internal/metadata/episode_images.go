package metadata

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
)

// FetchEpisodeImages lists the still each episode provider in the library's
// chain offers for one episode. The plugin protocol has no per-episode
// gallery, so a provider contributes the one still its episode metadata
// carries. Providers can number a show differently, so a provider the episode
// has a stored ID for (episodeIDs, keyed by provider slug) contributes the
// episode with that ID in seasonNumber; any other provider, the episode at
// seasonNumber and episodeNumber, the episode's numbers in the default order.
// Local sidecar providers are skipped: they read files beside the episode,
// which a picker request does not carry.
func (s *MetadataService) FetchEpisodeImages(ctx context.Context, providerIDs map[string]string, language string, folderID int, seasonNumber, episodeNumber int, episodeIDs map[string]string) ([]RemoteImage, map[string]string, error) {
	chain, err := s.resolveChainCached(ctx, folderID, "episode")
	if err != nil {
		return nil, nil, fmt.Errorf("resolving provider chain: %w", err)
	}
	var stills []RemoteImage
	providerErrors := make(map[string]string)
	seen := make(map[string]struct{})
	for _, p := range chain {
		ep, ok := p.(EpisodeProvider)
		if !ok {
			continue
		}
		if _, local := p.(IdentityHintProvider); local {
			continue
		}
		episodes, err := ep.GetEpisodes(ctx, EpisodesRequest{
			ProviderIDs:  providerIDs,
			SeasonNumber: seasonNumber,
			Language:     language,
		})
		if err != nil {
			slog.WarnContext(ctx, "fetch episode images: provider error", "component", "metadata",
				"provider", p.Slug(), "season", seasonNumber, "episode", episodeNumber, "error", err)
			providerErrors[p.Slug()] = err.Error()
			continue
		}
		storedID := episodeIDs[p.Slug()]
		for _, e := range episodes {
			url := strings.TrimSpace(e.StillPath)
			same := e.SeasonNumber == seasonNumber && e.EpisodeNumber == episodeNumber
			if storedID != "" {
				same = e.ProviderIDs[p.Slug()] == storedID
			}
			if !same || url == "" {
				continue
			}
			if _, dup := seen[url]; dup {
				continue
			}
			seen[url] = struct{}{}
			stills = append(stills, RemoteImage{ProviderID: p.Slug(), URL: url, Type: ImageStill})
		}
	}
	return stills, providerErrors, nil
}
