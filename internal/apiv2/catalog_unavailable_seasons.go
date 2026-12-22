package apiv2

import (
	"context"
	"net/http"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
)

// CatalogItemUnavailableSeasonsInput names the series whose unavailable
// seasons are listed.
type CatalogItemUnavailableSeasonsInput struct {
	ID string `path:"id" minLength:"1" doc:"Series content id" example:"series:signal-harbor"`
	ArtworkQuery
	LibraryID ID     `query:"library_id" doc:"The library the series is being viewed in; picks its presentation when the series is in several"`
	Today     string `query:"today" format:"date" doc:"The viewer's local calendar date, YYYY-MM-DD. Episodes airing before it count as aired, the rest as upcoming. Defaults to the server's UTC date. While the feature is enabled an empty value is rejected; while the catalog.show_unavailable_episodes setting is off the list is empty and only a value that is not a calendar date is rejected. Omit it to use the server's date. Send it so the list agrees with the season page's own split." example:"2027-01-06"`
	// todaySent tells an empty today, which is malformed, from an omitted one.
	todaySent bool
}

func (in *CatalogItemUnavailableSeasonsInput) Resolve(ctx huma.Context) []error {
	u := ctx.URL()
	in.todaySent = u.Query().Has("today")
	return nil
}

// UnavailableSeason is a season of a series that no library has a file for.
type UnavailableSeason struct {
	ContentID            string `json:"content_id" doc:"The season item's content id; the season's item, episode, unavailable-episodes and request-state reads accept it" example:"series:signal-harbor-S02"`
	SeasonNumber         int    `json:"season_number" minimum:"1" example:"2"`
	Title                string `json:"title" example:"Season 2"`
	PosterURL            string `json:"poster_url,omitempty" format:"uri-reference" doc:"The season's poster: a presigned, short-lived URL for cached artwork, or the stored remote URL as is. Absent when the season has no poster"`
	PosterThumbhash      string `json:"poster_thumbhash,omitempty" doc:"Absent when the season has no poster"`
	State                string `json:"state" enum:"missing,upcoming" doc:"missing: at least one episode aired before today. upcoming: every dated episode airs today or later." example:"missing"`
	FirstAirDate         string `json:"first_air_date" format:"date" doc:"Air date of the season's first dated episode, YYYY-MM-DD" example:"2025-01-17"`
	LastAirDate          string `json:"last_air_date" format:"date" doc:"Air date of the season's last dated episode, YYYY-MM-DD" example:"2025-03-21"`
	AiredEpisodeCount    int    `json:"aired_episode_count" minimum:"0" doc:"Dated episodes that aired before today" example:"9"`
	UpcomingEpisodeCount int    `json:"upcoming_episode_count" minimum:"0" doc:"Dated episodes airing today or later" example:"1"`
}

// UnavailableSeasonCollection is the listCatalogItemUnavailableSeasons body.
type UnavailableSeasonCollection struct {
	Collection[UnavailableSeason]
}

// UnavailableSeasonCollectionOutput is the listCatalogItemUnavailableSeasons response.
type UnavailableSeasonCollectionOutput struct {
	Body UnavailableSeasonCollection
}

func registerCatalogItemUnavailableSeasons(reg *Registry) {
	Register(reg, withOrigins(viewerOperation(humaOp(http.MethodGet, Prefix+"/catalog/items/{id}/unavailable-seasons", "listCatalogItemUnavailableSeasons", "catalog",
		"The seasons of a series that no library has a file for, in season order, so a season picker can show them beside the seasons the library has (listSeriesSeasons). Lists stored seasons other than specials with at least one dated episode: missing when an episode aired before today, upcoming when every dated episode airs today or later. Season metadata comes from the server's database with no metadata-provider call. Posters are resolved as in the other season lists: a poster stored on a plugin path may be resolved through that plugin's image resolver, as on other catalog reads. Covered by the unavailable-episodes capability (unavailable_seasons).")), grantedCatalogRead), reg.listCatalogItemUnavailableSeasons)
}

func (reg *Registry) listCatalogItemUnavailableSeasons(ctx context.Context, in *CatalogItemUnavailableSeasonsInput) (*UnavailableSeasonCollectionOutput, error) {
	svc, p := reg.catalogItems()
	if p != nil {
		return nil, p
	}
	if !reg.unavailableEpisodesShown(ctx) {
		return &UnavailableSeasonCollectionOutput{Body: UnavailableSeasonCollection{Collection: NewCollection([]UnavailableSeason{})}}, nil
	}
	today := time.Now().UTC()
	if in.todaySent {
		// Postgres has no year 0, and the layout's four digits cap the year at 9999.
		parsed, err := time.Parse(time.DateOnly, in.Today)
		if err != nil || parsed.Year() < 1 {
			return nil, validationProblem("query.today", codeInvalidType, "today must be a date, YYYY-MM-DD.")
		}
		today = parsed
	}
	viewer, p := reg.itemViewer(ctx, in.Artwork(), in.LibraryID, "")
	if p != nil {
		return nil, p
	}
	seasons, err := readViewerWithLibraryFallback(viewer, func(v handlers.ItemViewer) ([]handlers.UnavailableSeasonView, error) {
		return svc.SeriesUnavailableSeasons(ctx, v, in.ID, today)
	})
	if err != nil {
		return nil, serviceProblem(err)
	}
	items := make([]UnavailableSeason, len(seasons))
	for i, s := range seasons {
		items[i] = UnavailableSeason{ContentID: s.ContentID, SeasonNumber: s.SeasonNumber, Title: s.Title, PosterURL: s.PosterURL,
			PosterThumbhash: s.PosterThumbhash, State: s.State, FirstAirDate: s.FirstAirDate, LastAirDate: s.LastAirDate,
			AiredEpisodeCount: s.AiredEpisodeCount, UpcomingEpisodeCount: s.UpcomingEpisodeCount}
	}
	return &UnavailableSeasonCollectionOutput{Body: UnavailableSeasonCollection{Collection: NewCollection(items)}}, nil
}
