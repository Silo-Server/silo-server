package catalog

import (
	"context"
	"time"

	"github.com/Silo-Server/silo-server/internal/artworkkey"
	"github.com/Silo-Server/silo-server/internal/imagesize"
	"github.com/Silo-Server/silo-server/internal/lang"
	"github.com/Silo-Server/silo-server/internal/models"
)

// GetItemCardsByIDs resolves content ids to the subset of item detail a card
// needs: the localized base row, access-filtered, with poster, backdrop and
// logo URLs signed in one batch. It runs a fixed number of queries and one
// artwork resolution for the whole page, where GetItemDetailsByIDs runs
// per-item work (file versions, extras, folder paths, credits, work summaries
// and three separate image resolves) that a card never shows. Use it for row
// and list surfaces; use GetItemDetailsByIDs for an item page.
//
// Ids the viewer may not see are absent from the result. Series and movie
// cards carry no versions, credits or user state.
func (s *DetailService) GetItemCardsByIDs(ctx context.Context, contentIDs []string, filter AccessFilter) (map[string]*ItemDetail, error) {
	return s.itemCardsByIDs(ctx, contentIDs, filter, true)
}

// GetMediaItemCardsByIDs returns only media item rows. Callers that build
// their own episode summaries can load episodes and their series once.
func (s *DetailService) GetMediaItemCardsByIDs(ctx context.Context, contentIDs []string, filter AccessFilter) (map[string]*ItemDetail, error) {
	return s.itemCardsByIDs(ctx, contentIDs, filter, false)
}

// ItemCredits names the people credited on a movie or a series in one of
// kinds, by kind and billing order: their name, kind and character alone. It
// checks no access: a caller asks only about an item an access-filtered read
// has shown.
func (s *DetailService) ItemCredits(ctx context.Context, contentID string, kinds ...models.PersonKind) ([]models.ItemPerson, error) {
	if s == nil || s.personRepo == nil {
		return nil, nil
	}
	return s.personRepo.ListCreditsForItem(ctx, contentID, kinds)
}

func (s *DetailService) itemCardsByIDs(ctx context.Context, contentIDs []string, filter AccessFilter, includeEpisodes bool) (map[string]*ItemDetail, error) {
	if len(contentIDs) == 0 || s == nil || s.itemRepo == nil {
		return map[string]*ItemDetail{}, nil
	}
	items, err := s.itemRepo.GetByIDs(ctx, contentIDs)
	if err != nil {
		return nil, err
	}
	if !includeEpisodes || len(items) == len(contentIDs) || s.episodeRepo == nil {
		return s.mediaItemCards(ctx, items, filter)
	}
	// Episode cards have their own row and inherit series artwork. Only the
	// shared history picker needs the mixed path. Resolve the entire page in
	// batches and keep the existing movie/series path for other pickers.
	known := make(map[string]bool, len(items))
	for _, item := range items {
		known[item.ContentID] = true
	}
	var missing []string
	for _, id := range contentIDs {
		if !known[id] {
			missing = append(missing, id)
		}
	}
	visible, err := s.itemRepo.FilterAccessibleSearchIDs(ctx, missing, filter)
	if err != nil {
		return nil, err
	}
	episodes, err := s.episodeRepo.GetByIDs(ctx, missing)
	if err != nil {
		return nil, err
	}
	var parents []string
	allowed := episodes[:0]
	for _, ep := range episodes {
		if !visible[ep.ContentID] {
			continue
		}
		allowed = append(allowed, ep)
		if !known[ep.SeriesID] {
			parents = append(parents, ep.SeriesID)
			known[ep.SeriesID] = true
		}
	}
	parentsByID, err := s.itemRepo.GetByIDs(ctx, parents)
	if err != nil {
		return nil, err
	}
	cards, err := s.mediaItemCards(ctx, append(items, parentsByID...), filter)
	if err != nil {
		return nil, err
	}
	localized, err := s.LocalizeEpisodeModels(ctx, allowed, filter)
	if err != nil {
		return nil, err
	}
	for _, ep := range localized {
		parent := cards[ep.SeriesID]
		if parent == nil {
			continue
		}
		card := &ItemDetail{
			ContentID: ep.ContentID, Type: detailTypeEpisode, Title: ep.DisplayTitle(), Runtime: ep.Runtime,
			SeriesID: ep.SeriesID, SeriesTitle: parent.Title, SeasonNumber: &ep.SeasonNumber,
			EpisodeNumber: &ep.EpisodeNumber, EpisodeLabels: parent.EpisodeLabels,
			SeriesPosterURL: parent.PosterURL, SeriesPosterThumbhash: parent.PosterThumbhash,
			SeriesBackdropURL: parent.BackdropURL, SeriesBackdropThumbhash: parent.BackdropThumbhash,
			BackdropURL: parent.BackdropURL, BackdropThumbhash: parent.BackdropThumbhash,
		}
		if ep.AirDate != nil {
			card.AirDate = new(ep.AirDate.Format(time.DateOnly))
		}
		cards[ep.ContentID] = card
	}
	for _, parent := range parents {
		delete(cards, parent)
	}
	return cards, nil
}

func (s *DetailService) mediaItemCards(ctx context.Context, items []*models.MediaItem, filter AccessFilter) (map[string]*ItemDetail, error) {
	result := make(map[string]*ItemDetail, len(items))
	if len(items) == 0 {
		return result, nil
	}
	foundIDs := make([]string, 0, len(items))
	for _, item := range items {
		foundIDs = append(foundIDs, item.ContentID)
	}
	accessible, err := s.itemRepo.EnsureAccessibleIDs(ctx, foundIDs, filter)
	if err != nil {
		return nil, err
	}
	presentationOK := func(string) bool { return true }
	if filter.PresentationLibraryID != nil {
		membership, err := s.itemRepo.GetItemsInLibrary(ctx, foundIDs, *filter.PresentationLibraryID)
		if err != nil {
			return nil, err
		}
		presentationOK = func(id string) bool { return membership[id] }
	}
	visible := make([]*models.MediaItem, 0, len(items))
	for _, item := range items {
		if accessible[item.ContentID] && presentationOK(item.ContentID) {
			visible = append(visible, item)
		}
	}
	if len(visible) == 0 {
		return result, nil
	}
	targetByID, locByID, err := s.loadItemLocalizations(ctx, visible, filter)
	if err != nil {
		return nil, err
	}

	// Every image on the page is resolved together (see ArtworkBatch). Paths
	// are normalized to the requested variant first so cached keys match the
	// way the per-item path would have asked for them.
	var batch ArtworkBatch
	hints := make(map[imagesize.Slot]string, 3)
	for _, slot := range []imagesize.Slot{imagesize.SlotPoster, imagesize.SlotBackdrop, imagesize.SlotLogo} {
		hints[slot] = sizeToVariant(string(filter.ImageSizeFor(slot)))
	}
	// add normalizes a path on its own ladder (imageType only when the key
	// names none) at the size the client asked for that slot.
	add := func(path, imageType string, slot imagesize.Slot) string {
		if path == "" || path == "-" {
			return ""
		}
		normalized := cachedImageVariantPath(path, imageType, string(filter.ImageSizeFor(slot)))
		batch.Add(normalized, hints[slot])
		return normalized
	}
	type cardPaths struct{ poster, backdrop, logo string }
	byID := make(map[string]cardPaths, len(visible))
	for _, item := range visible {
		byID[item.ContentID] = cardPaths{
			poster:   add(item.PosterPath, artworkkey.ImagePoster, imagesize.SlotPoster),
			backdrop: add(item.BackdropPath, artworkkey.ImageBackdrop, imagesize.SlotBackdrop),
			logo:     add(item.LogoPath, artworkkey.ImageLogo, imagesize.SlotLogo),
		}
	}
	urls := batch.Resolve(ctx, s, sizeToVariant(string(filter.ImageSize)))
	for _, item := range visible {
		id := item.ContentID
		localized := s.localizeItemModelWith(item, targetByID[id], locByID[id])
		p := byID[id]
		result[id] = &ItemDetail{
			ContentID:         localized.ContentID,
			PlayContentID:     localized.PlayContentID,
			Type:              localized.Type,
			Title:             localized.Title,
			SortTitle:         localized.SortTitle,
			OriginalTitle:     localized.OriginalTitle,
			Year:              localized.Year,
			Overview:          localized.Overview,
			Tagline:           localized.Tagline,
			Runtime:           localized.Runtime,
			ContentRating:     localized.ContentRating,
			AdvisoryAge:       localized.AdvisoryAge,
			AdvisorySource:    localized.AdvisorySource,
			Genres:            localized.Genres,
			RatingIMDB:        localized.RatingIMDB,
			RatingTMDB:        localized.RatingTMDB,
			RatingRTCritic:    localized.RatingRTCritic,
			RatingRTAudience:  localized.RatingRTAudience,
			Studios:           localized.Studios,
			Networks:          localized.Networks,
			Countries:         lang.UniqueCountries(localized.Countries),
			FirstAirDate:      localized.FirstAirDate,
			LastAirDate:       localized.LastAirDate,
			ReleaseDate:       localized.ReleaseDate,
			ShowStatus:        localized.ShowStatus,
			EpisodeLabels:     localized.EpisodeLabels,
			SeasonCount:       localized.SeasonCount,
			PosterThumbhash:   localized.PosterThumbhash,
			BackdropThumbhash: localized.BackdropThumbhash,
			PosterURL:         urls.Get(p.poster, hints[imagesize.SlotPoster]).URL,
			BackdropURL:       urls.Get(p.backdrop, hints[imagesize.SlotBackdrop]).URL,
			LogoURL:           urls.Get(p.logo, hints[imagesize.SlotLogo]).URL,
			Versions:          []FileVersion{},
			PlaybackVariants:  []PlaybackVariant{},
			Subtitles:         []SubtitleInfo{},
		}
	}
	return result, nil
}
