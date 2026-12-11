package handlers

import (
	"context"
	"net/http"
	"time"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/imagesize"
	"github.com/Silo-Server/silo-server/internal/models"
)

// Unavailable season states.
const (
	// UnavailableSeasonMissing: at least one of the season's episodes has aired.
	UnavailableSeasonMissing = "missing"
	// UnavailableSeasonUpcoming: every dated episode airs today or later.
	UnavailableSeasonUpcoming = "upcoming"
)

// UnavailableSeasonView is a season of a series no library has a file for,
// as the season picker shows it beside the seasons the library has.
type UnavailableSeasonView struct {
	ContentID            string
	SeasonNumber         int
	Title                string
	PosterURL            string
	PosterThumbhash      string
	State                string
	FirstAirDate         string
	LastAirDate          string
	AiredEpisodeCount    int
	UpcomingEpisodeCount int
}

// SeriesUnavailableSeasons answers the seasons of a series the viewer can see
// that have no file in any library: stored seasons other than specials with at
// least one listed, dated episode. A season with an episode aired before today
// is missing; one whose dated episodes all air today or later is upcoming. The
// seasons come from the database with no metadata-provider call; posters are
// resolved as the other season lists resolve them.
func (h *CatalogResourceHandler) SeriesUnavailableSeasons(ctx context.Context, v ItemViewer, seriesID string, today time.Time) ([]UnavailableSeasonView, error) {
	const failed = "Failed to list unavailable seasons"
	if err := h.ensureSeriesVisible(ctx, v, seriesID, failed); err != nil {
		return nil, err
	}
	out := []UnavailableSeasonView{}
	if h.items.seasonRepo == nil {
		return out, nil
	}
	summaries, err := h.items.seasonRepo.ListFilelessSummaries(ctx, seriesID, today)
	if err != nil {
		return nil, apiError(http.StatusInternalServerError, "internal_error", failed)
	}
	if len(summaries) == 0 {
		return out, nil
	}
	listed := make(map[int]bool, len(summaries))
	for _, s := range summaries {
		listed[s.SeasonNumber] = true
	}
	all, err := h.items.seasonRepo.ListBySeries(ctx, seriesID)
	if err != nil {
		return nil, apiError(http.StatusInternalServerError, "internal_error", failed)
	}
	seasons := make([]*models.Season, 0, len(summaries))
	for _, s := range all {
		if listed[s.SeasonNumber] {
			seasons = append(seasons, s)
		}
	}
	if h.items.detailSvc != nil {
		if localized, locErr := h.items.detailSvc.LocalizeSeasonModels(ctx, seasons, v.Access); locErr == nil && len(localized) == len(seasons) {
			seasons = localized
		}
	}
	byNumber := make(map[int]*models.Season, len(seasons))
	size := v.Access.ImageSizeFor(imagesize.SlotPoster)
	paths := make([]string, 0, len(seasons))
	for _, s := range seasons {
		byNumber[s.SeasonNumber] = s
		if s.PosterPath != "" {
			paths = append(paths, sizedPosterPath(s.PosterPath, size))
		}
	}
	var posterURLs map[string]catalog.ResolvedImageURL
	if h.items.detailSvc != nil && len(paths) > 0 {
		posterURLs = h.items.detailSvc.PresignURLsWithExpiry(ctx, paths, requestVariantHint("featured", size))
	}
	for _, summary := range summaries {
		season := byNumber[summary.SeasonNumber]
		if season == nil {
			continue
		}
		state := UnavailableSeasonUpcoming
		if summary.Aired > 0 {
			state = UnavailableSeasonMissing
		}
		view := UnavailableSeasonView{
			ContentID:            season.ContentID,
			SeasonNumber:         season.SeasonNumber,
			Title:                season.Title,
			State:                state,
			FirstAirDate:         summary.FirstAirDate.Format(time.DateOnly),
			LastAirDate:          summary.LastAirDate.Format(time.DateOnly),
			AiredEpisodeCount:    summary.Aired,
			UpcomingEpisodeCount: summary.Upcoming,
		}
		if season.PosterPath != "" {
			view.PosterURL = posterURLs[sizedPosterPath(season.PosterPath, size)].URL
		}
		// The thumbhash is the poster's placeholder: without a poster it is omitted.
		if view.PosterURL != "" {
			view.PosterThumbhash = season.PosterThumbhash
		}
		out = append(out, view)
	}
	return out, nil
}
