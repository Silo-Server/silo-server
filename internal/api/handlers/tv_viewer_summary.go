package handlers

import (
	"context"
	"strings"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/artworkkey"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/imagesize"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// SetCatalog installs where the handler reads what the catalog says of the
// items scheduled slots play. Without it no slot has a summary.
func (h *TVViewerHandler) SetCatalog(details *catalog.DetailService, episodes *catalog.EpisodeRepository) {
	h.details, h.episodes = details, episodes
}

// TVProgramSummaries describes the catalog items itemIDs name for the scope's
// profile, keyed by item id. The ids are those the projection named for slots
// it admitted, so the profile may already play each of them.
//
// That is not relied on. Every summary is read through the catalog's own
// card read under the profile's access filter (catalog.GetMediaItemCardsByIDs:
// library access, rating, advisory age, title allowances), the read a
// library row of the same item is built from, and an episode is described
// only when its series passes it. An item the catalog would not show the
// profile has no entry, so a summary never says more than the catalog item
// read does. Text is in the profile's metadata language, as in the library.
//
// The cost is a fixed number of statements for any number of ids: the card
// read once for movies and once for the episodes' series, one read of the
// episodes, and their localization.
func (h *TVViewerHandler) TVProgramSummaries(ctx context.Context, scope access.Scope, itemIDs []string, art imagesize.Request) (map[string]tv.ProgramSummary, error) {
	out := make(map[string]tv.ProgramSummary, len(itemIDs))
	if h.details == nil || len(itemIDs) == 0 || scope.ProfileID == "" {
		return out, nil
	}
	filter := accessFilterFromScope(scope, scope.UserID, scope.ProfileID, "")
	filter.ProfilePreferredLanguage = scope.PreferredMetadataLanguage
	filter.MetadataLanguageOverrides = scope.MetadataLanguageOverrides
	filter.ImageSize, filter.ImageWidths = art.Size, art.Widths

	cards, err := h.details.GetMediaItemCardsByIDs(ctx, itemIDs, filter)
	if err != nil {
		return nil, tvReadError(ctx, "summaries", err)
	}
	var episodeIDs []string
	for _, id := range itemIDs {
		card, ok := cards[id]
		if !ok {
			episodeIDs = append(episodeIDs, id)
			continue
		}
		// A slot plays a movie's file or an episode's. Any other item under
		// a slot's id is not described.
		if card.Type != itemTypeMovie {
			continue
		}
		out[id] = tv.ProgramSummary{
			MediaItemID: id, Type: itemTypeMovie, Title: card.Title,
			Year: card.Year, ContentRating: card.ContentRating, Genres: card.Genres, Runtime: card.Runtime, Overview: card.Overview,
			BackdropURL: card.BackdropURL, BackdropThumbhash: card.BackdropThumbhash,
			PosterURL: card.PosterURL, PosterThumbhash: card.PosterThumbhash, LogoURL: card.LogoURL,
		}
	}
	if h.episodes == nil || len(episodeIDs) == 0 {
		return out, nil
	}
	if err := h.episodeSummaries(ctx, filter, episodeIDs, out); err != nil {
		return nil, tvReadError(ctx, "summaries", err)
	}
	return out, nil
}

// episodeSummaries adds a summary for each of episodeIDs whose series the
// catalog shows the filter's profile.
func (h *TVViewerHandler) episodeSummaries(ctx context.Context, filter catalog.AccessFilter, episodeIDs []string, out map[string]tv.ProgramSummary) error {
	episodes, err := h.episodes.GetByIDs(ctx, episodeIDs)
	if err != nil || len(episodes) == 0 {
		return err
	}
	seriesIDs := make([]string, 0, len(episodes))
	seen := make(map[string]struct{}, len(episodes))
	for _, episode := range episodes {
		if _, ok := seen[episode.SeriesID]; !ok {
			seen[episode.SeriesID] = struct{}{}
			seriesIDs = append(seriesIDs, episode.SeriesID)
		}
	}
	series, err := h.details.GetMediaItemCardsByIDs(ctx, seriesIDs, filter)
	if err != nil {
		return err
	}
	shown := make([]*models.Episode, 0, len(episodes))
	var stills []string
	for _, episode := range episodes {
		if _, ok := series[episode.SeriesID]; !ok {
			continue
		}
		shown = append(shown, episode)
		if strings.TrimSpace(episode.StillPath) != "" {
			stills = append(stills, episode.StillPath)
		}
	}
	// A localization that fails leaves the stored text, as the library's
	// episode lists do.
	if localized, err := h.details.LocalizeEpisodeModels(ctx, shown, filter); err == nil && len(localized) == len(shown) {
		shown = localized
	}
	// The still sits in the backdrop slot, so backdrop_width sizes it.
	stillURLs := h.details.PresignImageURLs(ctx, stills, artworkkey.ImageStill, string(filter.ImageSizeFor(imagesize.SlotBackdrop)))
	for _, episode := range shown {
		parent := series[episode.SeriesID]
		summary := tv.ProgramSummary{
			MediaItemID: episode.ContentID, Type: itemTypeEpisode, Title: episode.Title,
			SeriesID: episode.SeriesID, SeriesTitle: parent.Title,
			SeasonNumber: new(episode.SeasonNumber), EpisodeNumber: new(episode.EpisodeNumber),
			Year: parent.Year, ContentRating: parent.ContentRating, Genres: parent.Genres,
			Runtime: episode.Runtime, Overview: episode.Overview,
			BackdropURL: parent.BackdropURL, BackdropThumbhash: parent.BackdropThumbhash, BackdropIsEpisodeStill: new(false),
			PosterURL: parent.PosterURL, PosterThumbhash: parent.PosterThumbhash, LogoURL: parent.LogoURL,
		}
		if url := stillURLs[episode.StillPath]; url != "" {
			summary.BackdropURL, summary.BackdropThumbhash = url, episode.StillThumbhash
			summary.BackdropIsEpisodeStill = new(true)
		}
		out[episode.ContentID] = summary
	}
	return nil
}
