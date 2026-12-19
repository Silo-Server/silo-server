package catalog

import (
	"context"
	"strings"

	"github.com/Silo-Server/silo-server/internal/models"
)

// LocalizeSectionItems localizes home and library section cards for the
// viewer in batches: movies, series and other media items through their item
// localizations, episode and season cards through their episode and season
// localizations. It returns
// clones in input order, because section items can come from a
// process-global cache and must never carry one profile's text, plus the
// language each card's description is still missing (the detail document's
// pending_translation_language rule), keyed by content ID.
func (s *DetailService) LocalizeSectionItems(ctx context.Context, items []*models.MediaItem, filter AccessFilter) ([]*models.MediaItem, map[string]string, error) {
	localized := make([]*models.MediaItem, len(items))
	pending := make(map[string]string)
	var media []*models.MediaItem
	var episodeIDs, seasonIDs []string
	for i, item := range items {
		localized[i] = cloneMediaItem(item)
		if item == nil || item.ContentID == "" {
			continue
		}
		switch item.Type {
		case recentTVTypeEpisode:
			episodeIDs = append(episodeIDs, item.ContentID)
		case playableTypeSeason:
			seasonIDs = append(seasonIDs, item.ContentID)
		default:
			media = append(media, item)
		}
	}

	if len(media) > 0 && s.itemLocRepo != nil {
		targets, locs, err := s.loadItemLocalizations(ctx, media, filter)
		if err != nil {
			return localized, pending, err
		}
		for i, item := range items {
			if item == nil || item.Type == recentTVTypeEpisode || item.Type == playableTypeSeason {
				continue
			}
			language, loc := targets[item.ContentID], locs[item.ContentID]
			localized[i] = keepSectionArtwork(s.localizeItemModelWith(item, language, loc), item)
			if language := pendingTranslationLanguageWith(item, language, loc); language != "" {
				pending[item.ContentID] = language
			}
		}
	}

	if len(episodeIDs) > 0 && s.episodeRepo != nil && s.episodeLocRepo != nil {
		episodes, err := s.episodeRepo.GetByIDs(ctx, episodeIDs)
		if err != nil {
			return localized, pending, err
		}
		localizedEpisodes, err := s.LocalizeEpisodeModels(ctx, episodes, filter)
		if err != nil {
			return localized, pending, err
		}
		byID := make(map[string]*models.Episode, len(localizedEpisodes))
		for _, episode := range localizedEpisodes {
			if episode != nil {
				byID[episode.ContentID] = episode
			}
		}
		for i, item := range items {
			if item == nil || item.Type != recentTVTypeEpisode {
				continue
			}
			episode := byID[item.ContentID]
			if episode == nil {
				continue
			}
			// An empty localized or base title keeps the card's own title.
			if title := strings.TrimSpace(episode.Title); title != "" {
				localized[i].Title = title
			}
			if strings.TrimSpace(episode.Overview) != "" {
				localized[i].Overview = episode.Overview
			}
			localized[i].MachineTranslatedFields = episode.MachineTranslatedFields
			if episode.PendingTranslationLanguage != "" {
				pending[item.ContentID] = episode.PendingTranslationLanguage
			}
		}
	}
	if len(seasonIDs) > 0 && s.seasonRepo != nil {
		if err := s.localizeSectionSeasons(ctx, items, localized, seasonIDs, filter); err != nil {
			return localized, pending, err
		}
	}
	return localized, pending, nil
}

// localizeSectionSeasons gives the season cards among items their title and
// overview in the viewer's language. The card's artwork stays the row's.
func (s *DetailService) localizeSectionSeasons(ctx context.Context, items, localized []*models.MediaItem, seasonIDs []string, filter AccessFilter) error {
	seasons, err := s.seasonRepo.GetByIDs(ctx, seasonIDs)
	if err != nil {
		return err
	}
	localizedSeasons, err := s.LocalizeSeasonModels(ctx, seasons, filter)
	if err != nil {
		return err
	}
	byID := make(map[string]*models.Season, len(localizedSeasons))
	for _, season := range localizedSeasons {
		if season != nil {
			byID[season.ContentID] = season
		}
	}
	for i, item := range items {
		if item == nil || item.Type != playableTypeSeason {
			continue
		}
		season := byID[item.ContentID]
		if season == nil {
			continue
		}
		// An untitled season keeps the card's own name (Season 2, Specials).
		if title := strings.TrimSpace(season.Title); title != "" {
			localized[i].Title = title
		}
		if strings.TrimSpace(season.Overview) != "" {
			localized[i].Overview = season.Overview
		}
		localized[i].MachineTranslatedFields = season.MachineTranslatedFields
	}
	return nil
}

// keepSectionArtwork restores the source artwork on a localized card. Section
// image URLs are resolved from the cached source items, so a localized poster
// or backdrop would pair those URLs with another image's thumbhash.
func keepSectionArtwork(localized, item *models.MediaItem) *models.MediaItem {
	if localized == nil || item == nil {
		return localized
	}
	localized.PosterPath, localized.PosterSourcePath, localized.PosterThumbhash = item.PosterPath, item.PosterSourcePath, item.PosterThumbhash
	localized.BackdropPath, localized.BackdropSourcePath, localized.BackdropThumbhash = item.BackdropPath, item.BackdropSourcePath, item.BackdropThumbhash
	localized.LogoPath, localized.LogoSourcePath = item.LogoPath, item.LogoSourcePath
	return localized
}
