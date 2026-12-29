package catalog

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/Silo-Server/silo-server/internal/artworkkey"
	"github.com/Silo-Server/silo-server/internal/imagesize"
	"github.com/Silo-Server/silo-server/internal/models"
)

const cardTypeSeason = "season"

type batchCardResolvedArtwork struct {
	posters   map[string]string
	backdrops map[string]string
	logos     map[string]string
	stills    map[string]string
}

// GetCatalogBatchCardsByIDs loads lightweight viewer-scoped catalog cards for
// any mix of movies, series, audiobooks, ebooks, manga, stored seasons, and
// episodes. Unlike GetItemDetailsByIDsWithOptions, it skips per-item playback
// files, videos, extras, and rating sources, and resolves all artwork URLs in
// one batched PresignImageURLs call per image slot.
func (s *DetailService) GetCatalogBatchCardsByIDs(ctx context.Context, contentIDs []string, filter AccessFilter) (map[string]*ItemDetail, error) {
	result := make(map[string]*ItemDetail, len(contentIDs))
	if len(contentIDs) == 0 {
		return result, nil
	}

	visible, err := s.visibleDetailItems(ctx, contentIDs, filter)
	if err != nil {
		return nil, err
	}
	directByID := make(map[string]*models.MediaItem, len(visible))
	for _, item := range visible {
		directByID[item.ContentID] = item
	}

	remaining := make([]string, 0)
	for _, id := range contentIDs {
		if _, ok := directByID[id]; !ok {
			remaining = append(remaining, id)
		}
	}

	seasons, episodes, parentsByID, err := s.loadBatchChildCardTargets(ctx, remaining, directByID, filter)
	if err != nil {
		return nil, err
	}

	allMedia := collectUniqueCardMedia(visible, parentsByID)
	targetByID, locByID, err := s.loadItemLocalizations(ctx, allMedia, filter)
	if err != nil {
		return nil, fmt.Errorf("localizing item cards: %w", err)
	}
	localizedMedia := make(map[string]*models.MediaItem, len(allMedia))
	pendingByID := make(map[string]string, len(allMedia))
	for _, item := range allMedia {
		langCode := targetByID[item.ContentID]
		loc := locByID[item.ContentID]
		if s.itemLocRepo != nil {
			pendingByID[item.ContentID] = pendingTranslationLanguageWith(item, langCode, loc)
		}
		localizedMedia[item.ContentID] = s.localizeItemModelWith(item, langCode, loc)
	}

	workSummaries, err := s.loadBatchCardWorkSummaries(ctx, visible, filter)
	if err != nil {
		return nil, err
	}

	seasons, err = s.LocalizeSeasonModels(ctx, seasons, filter)
	if err != nil {
		return nil, fmt.Errorf("localizing season cards: %w", err)
	}
	episodes, err = s.LocalizeEpisodeModels(ctx, episodes, filter)
	if err != nil {
		return nil, fmt.Errorf("localizing episode cards: %w", err)
	}
	art := s.presignBatchCardArtwork(ctx, localizedMedia, seasons, episodes, filter)

	for _, item := range visible {
		locItem := localizedMedia[item.ContentID]
		d := buildDirectCardDetail(locItem, pendingByID[item.ContentID], art)
		if ws, ok := workSummaries[item.ContentID]; ok {
			applyWorkSummaryValue(d, ws)
		}
		result[item.ContentID] = d
	}
	for _, season := range seasons {
		parent := localizedMedia[season.SeriesID]
		result[season.ContentID] = buildSeasonCardDetail(season, parent, art)
	}
	for _, ep := range episodes {
		parent := localizedMedia[ep.SeriesID]
		result[ep.ContentID] = buildEpisodeCardDetail(ep, parent, art)
	}
	return result, nil
}

func (s *DetailService) loadBatchChildCardTargets(
	ctx context.Context,
	remaining []string,
	directByID map[string]*models.MediaItem,
	filter AccessFilter,
) ([]*models.Season, []*models.Episode, map[string]*models.MediaItem, error) {
	if len(remaining) == 0 {
		return nil, nil, nil, nil
	}
	var seasons []*models.Season
	seenSeason := make(map[string]bool)
	if s.seasonRepo != nil {
		var err error
		seasons, err = s.seasonRepo.GetByIDs(ctx, remaining)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("loading batch seasons: %w", err)
		}
		for _, season := range seasons {
			if season != nil {
				seenSeason[season.ContentID] = true
			}
		}
	}

	epLookup := make([]string, 0, len(remaining))
	for _, id := range remaining {
		if !seenSeason[id] {
			epLookup = append(epLookup, id)
		}
	}
	var episodes []*models.Episode
	if len(epLookup) > 0 && s.episodeRepo != nil {
		var err error
		episodes, err = s.episodeRepo.GetByIDs(ctx, epLookup)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("loading batch episodes: %w", err)
		}
	}

	needParents := make([]string, 0)
	parentSeen := make(map[string]bool)
	recordParent := func(seriesID string) {
		if seriesID == "" || parentSeen[seriesID] {
			return
		}
		parentSeen[seriesID] = true
		if _, ok := directByID[seriesID]; !ok {
			needParents = append(needParents, seriesID)
		}
	}
	for _, season := range seasons {
		if season != nil {
			recordParent(season.SeriesID)
		}
	}
	for _, ep := range episodes {
		if ep != nil {
			recordParent(ep.SeriesID)
		}
	}

	parentsByID := make(map[string]*models.MediaItem, len(parentSeen))
	for sid := range parentSeen {
		if direct, ok := directByID[sid]; ok {
			parentsByID[sid] = direct
		}
	}
	if len(needParents) > 0 {
		parents, err := s.visibleDetailItems(ctx, needParents, filter)
		if err != nil {
			return nil, nil, nil, err
		}
		for _, p := range parents {
			parentsByID[p.ContentID] = p
		}
	}
	// Only localize and sign artwork for children of visible series.
	seasons = slices.DeleteFunc(seasons, func(season *models.Season) bool { return season == nil || parentsByID[season.SeriesID] == nil })
	episodes = slices.DeleteFunc(episodes, func(ep *models.Episode) bool { return ep == nil || parentsByID[ep.SeriesID] == nil })
	return seasons, episodes, parentsByID, nil
}

func collectUniqueCardMedia(visible []*models.MediaItem, parentsByID map[string]*models.MediaItem) []*models.MediaItem {
	all := make([]*models.MediaItem, 0, len(visible)+len(parentsByID))
	seen := make(map[string]bool, len(visible)+len(parentsByID))
	for _, item := range visible {
		if item != nil && !seen[item.ContentID] {
			seen[item.ContentID] = true
			all = append(all, item)
		}
	}
	for _, item := range parentsByID {
		if item != nil && !seen[item.ContentID] {
			seen[item.ContentID] = true
			all = append(all, item)
		}
	}
	return all
}

func (s *DetailService) loadBatchCardWorkSummaries(ctx context.Context, visible []*models.MediaItem, filter AccessFilter) (map[string]*WorkSummary, error) {
	batchSummary, ok := s.workSummary.(WorkSummaryBatchProvider)
	if !ok {
		return nil, nil
	}
	var workIDs []string
	for _, item := range visible {
		if typeHasLiteraryWork(item.Type) {
			workIDs = append(workIDs, item.ContentID)
		}
	}
	if len(workIDs) == 0 {
		return nil, nil
	}
	return batchSummary.ListSummariesForContentIDs(ctx, workIDs, filter)
}

func (s *DetailService) presignBatchCardArtwork(
	ctx context.Context,
	localizedMedia map[string]*models.MediaItem,
	seasons []*models.Season,
	episodes []*models.Episode,
	filter AccessFilter,
) batchCardResolvedArtwork {
	posters := make([]string, 0, len(localizedMedia)+len(seasons))
	backdrops := make([]string, 0, len(localizedMedia)+len(seasons))
	logos := make([]string, 0, len(localizedMedia))
	stills := make([]string, 0, len(episodes))

	for _, item := range localizedMedia {
		if item.PosterPath != "" {
			posters = append(posters, item.PosterPath)
		}
		if item.BackdropPath != "" {
			backdrops = append(backdrops, item.BackdropPath)
		}
		if item.LogoPath != "" {
			logos = append(logos, item.LogoPath)
		}
	}
	for _, season := range seasons {
		if season == nil {
			continue
		}
		if season.PosterPath != "" {
			posters = append(posters, season.PosterPath)
		}
		if season.BackdropPath != "" {
			backdrops = append(backdrops, season.BackdropPath)
		}
	}
	for _, ep := range episodes {
		if ep != nil && ep.StillPath != "" {
			stills = append(stills, ep.StillPath)
		}
	}

	// Episode cards expose the still as poster_url.
	posterSize := string(filter.ImageSizeFor(imagesize.SlotPoster))
	return batchCardResolvedArtwork{
		posters:   s.PresignImageURLs(ctx, posters, artworkkey.ImagePoster, posterSize),
		backdrops: s.PresignImageURLs(ctx, backdrops, artworkkey.ImageBackdrop, string(filter.ImageSizeFor(imagesize.SlotBackdrop))),
		logos:     s.PresignImageURLs(ctx, logos, artworkkey.ImageLogo, string(filter.ImageSizeFor(imagesize.SlotLogo))),
		stills:    s.PresignImageURLs(ctx, stills, artworkkey.ImageStill, posterSize),
	}
}

func buildDirectCardDetail(item *models.MediaItem, pendingTranslation string, art batchCardResolvedArtwork) *ItemDetail {
	return &ItemDetail{
		ContentID:                  item.ContentID,
		Type:                       item.Type,
		Title:                      item.Title,
		SortTitle:                  item.SortTitle,
		OriginalTitle:              item.OriginalTitle,
		OriginalLanguage:           item.OriginalLanguage,
		Year:                       item.Year,
		Overview:                   item.Overview,
		Tagline:                    item.Tagline,
		PendingTranslationLanguage: pendingTranslation,
		MachineTranslatedFields:    item.MachineTranslatedFields,
		Runtime:                    item.Runtime,
		ContentRating:              item.ContentRating,
		AdvisoryAge:                item.AdvisoryAge,
		AdvisorySource:             item.AdvisorySource,
		Genres:                     item.Genres,
		RatingIMDB:                 item.RatingIMDB,
		RatingTMDB:                 item.RatingTMDB,
		RatingRTCritic:             item.RatingRTCritic,
		RatingRTAudience:           item.RatingRTAudience,
		ImdbID:                     item.ImdbID,
		TmdbID:                     item.TmdbID,
		TvdbID:                     item.TvdbID,
		Studios:                    item.Studios,
		Networks:                   item.Networks,
		FirstAirDate:               item.FirstAirDate,
		LastAirDate:                item.LastAirDate,
		ReleaseDate:                item.ReleaseDate,
		ShowStatus:                 item.ShowStatus,
		EpisodeLabels:              item.EpisodeLabels,
		PosterURL:                  art.posters[item.PosterPath],
		PosterThumbhash:            item.PosterThumbhash,
		BackdropURL:                art.backdrops[item.BackdropPath],
		BackdropThumbhash:          item.BackdropThumbhash,
		LogoURL:                    art.logos[item.LogoPath],
		PosterPath:                 item.PosterPath,
		BackdropPath:               item.BackdropPath,
		LogoPath:                   item.LogoPath,
		SeasonCount:                item.SeasonCount,
		UpdatedAt:                  item.UpdatedAt,
	}
}

func buildSeasonCardDetail(season *models.Season, parent *models.MediaItem, art batchCardResolvedArtwork) *ItemDetail {
	title := strings.TrimSpace(season.Title)
	if title == "" {
		if season.SeasonNumber == 0 {
			title = "Specials"
		} else {
			title = fmt.Sprintf("Season %d", season.SeasonNumber)
		}
	}
	sn := season.SeasonNumber
	backdropPath, backdropThumb := parent.BackdropPath, parent.BackdropThumbhash
	if season.BackdropPath != "" {
		backdropPath, backdropThumb = season.BackdropPath, season.BackdropThumbhash
	}
	var airDate *string
	if season.AirDate != nil {
		formatted := season.AirDate.UTC().Format("2006-01-02")
		airDate = &formatted
	}
	return &ItemDetail{
		ContentID:               season.ContentID,
		Type:                    cardTypeSeason,
		Title:                   title,
		MachineTranslatedFields: season.MachineTranslatedFields,
		Overview:                season.Overview,
		AirDate:                 airDate,
		SeriesID:                parent.ContentID,
		SeriesTitle:             parent.Title,
		SeasonNumber:            &sn,
		IsSpecials:              season.SeasonNumber == 0,
		ContentRating:           parent.ContentRating,
		AdvisoryAge:             parent.AdvisoryAge,
		AdvisorySource:          parent.AdvisorySource,
		EpisodeLabels:           parent.EpisodeLabels,
		PosterURL:               art.posters[season.PosterPath],
		PosterThumbhash:         season.PosterThumbhash,
		BackdropURL:             art.backdrops[backdropPath],
		BackdropThumbhash:       backdropThumb,
		SeriesPosterURL:         art.posters[parent.PosterPath],
		SeriesPosterThumbhash:   parent.PosterThumbhash,
		SeriesBackdropURL:       art.backdrops[parent.BackdropPath],
		ImdbID:                  season.ImdbID,
		TmdbID:                  season.TmdbID,
		TvdbID:                  season.TvdbID,
	}
}

func buildEpisodeCardDetail(ep *models.Episode, parent *models.MediaItem, art batchCardResolvedArtwork) *ItemDetail {
	sn, en := ep.SeasonNumber, ep.EpisodeNumber
	var airDate *string
	if ep.AirDate != nil {
		formatted := ep.AirDate.UTC().Format("2006-01-02")
		airDate = &formatted
	}
	return &ItemDetail{
		ContentID:                  ep.ContentID,
		Type:                       detailTypeEpisode,
		Title:                      ep.DisplayTitle(),
		MachineTranslatedFields:    ep.MachineTranslatedFields,
		PendingTranslationLanguage: ep.PendingTranslationLanguage,
		Overview:                   ep.Overview,
		Runtime:                    ep.Runtime,
		RatingIMDB:                 ep.RatingIMDB,
		RatingTMDB:                 ep.RatingTMDB,
		AirDate:                    airDate,
		SeriesID:                   parent.ContentID,
		SeriesTitle:                parent.Title,
		SeasonNumber:               &sn,
		EpisodeNumber:              &en,
		ContentRating:              parent.ContentRating,
		AdvisoryAge:                parent.AdvisoryAge,
		AdvisorySource:             parent.AdvisorySource,
		EpisodeLabels:              parent.EpisodeLabels,
		PosterURL:                  art.stills[ep.StillPath],
		PosterThumbhash:            ep.StillThumbhash,
		SeriesPosterURL:            art.posters[parent.PosterPath],
		SeriesPosterThumbhash:      parent.PosterThumbhash,
		SeriesBackdropURL:          art.backdrops[parent.BackdropPath],
		SeriesBackdropThumbhash:    parent.BackdropThumbhash,
		ImdbID:                     ep.ImdbID,
		TmdbID:                     ep.TmdbID,
		TvdbID:                     ep.TvdbID,
	}
}
