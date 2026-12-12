package apiv2

import (
	"context"
	"net/http"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	mediarequests "github.com/Silo-Server/silo-server/internal/requests"
)

// CatalogItemRequestStateInput names the season whose request state is read.
type CatalogItemRequestStateInput struct {
	ID        string `path:"id" minLength:"1" doc:"Content id of a season item" example:"season-tvdb-95396-2"`
	LibraryID ID     `query:"library_id" doc:"The library the season is being viewed in; picks its presentation when the series is in several"`
}

// CatalogItemRequestState is what a season page offers for requesting that
// season (getCatalogItemRequestState).
type CatalogItemRequestState struct {
	State        string              `json:"state" enum:"requestable,requested,none" doc:"requestable: the series is in the library, the season is not complete and no active request covers it, and the profile may request it now, by POSTing request to createRequest. The read does not know TMDB's season list, so createRequest can still refuse a season TMDB does not list when it can read the series from TMDB; when that read fails, it skips its season checks (whether TMDB lists the season and whether the library already has it complete) and accepts the named season; its other checks still apply. requested: the title's active request covers the season. none: nothing to offer (requests off or not allowed for this profile, the profile has an age-rating limit, missing seasons not requestable, the season complete, another season of the title already requested, the series has no TMDB ID, or an admin chose an episode order that can renumber its seasons: another order than the provider's default, another layout than its seasons, or TVDB as the provider; file naming alone or TMDB's default order picked by hand keeps the request; a series with no provider of its own also answers none while its library's episode order provider is TVDB. A library that sets none numbers by its episode chain, TVDB first by default, and that numbering is taken as TMDB's, so a series whose TVDB and TMDB seasons differ can be offered the wrong season)." example:"requestable"`
	SeasonNumber int                 `json:"season_number" doc:"The season's number" example:"2"`
	Request      *MediaRequestCreate `json:"request,omitempty" doc:"Present only when state is requestable: the createRequest body that requests exactly this season (seasons holds its number)"`
	// The follow fields let a missing card offer following someone else's
	// request instead of a bare Requested.
	RequestedByViewer bool `json:"requested_by_viewer" doc:"When state is requested: whether the viewing profile made the active request. False otherwise." example:"false"`
	Following         bool `json:"following" doc:"When state is requested: whether the viewing profile will be notified when the title becomes available, because it made the request or follows it (followRequestMedia). False otherwise." example:"false"`
	TMDBID            int  `json:"tmdb_id,omitempty" doc:"Present when state is requested: the series' TMDB ID, which followRequestMedia and unfollowRequestMedia take with media_type series" example:"95396"`
}

// CatalogItemRequestStateOutput is the getCatalogItemRequestState response.
type CatalogItemRequestStateOutput struct {
	Body CatalogItemRequestState
}

func registerCatalogItemRequestState(reg *Registry) {
	Register(reg, viewerOperation(humaOp(http.MethodGet, Prefix+"/catalog/items/{id}/request-state", "getCatalogItemRequestState", "catalog",
		"Whether the viewer can request a season item's season, has it requested already, or neither, with the createRequest body that requests it. It never offers more than the series' request detail (getRequestMediaDetail) offers for that season, with two exceptions. It does not know TMDB's season list, so it can offer a season TMDB does not list; createRequest refuses that season when it can read the series from TMDB. When it cannot, it skips its season checks and accepts the season; its other checks still apply. It counts the copy of the series being viewed, so when the catalog holds another copy of the title the request page can judge the season complete. It may also offer less. It reads the server's own data only, so a season page can read it on every view. Covered by the unavailable-episodes capability.")), reg.getCatalogItemRequestState)
}

func (reg *Registry) getCatalogItemRequestState(ctx context.Context, in *CatalogItemRequestStateInput) (*CatalogItemRequestStateOutput, error) {
	svc, p := reg.catalogItems()
	if p != nil {
		return nil, p
	}
	viewer, p := reg.itemViewer(ctx, ArtworkQuery{}.Artwork(), in.LibraryID, "")
	if p != nil {
		return nil, p
	}
	title, err := readViewerWithLibraryFallback(viewer, func(v handlers.ItemViewer) (mediarequests.SeasonRequestTitle, error) {
		return svc.SeasonRequestTitle(ctx, v, in.ID)
	})
	if err != nil {
		return nil, serviceProblem(err)
	}
	out := &CatalogItemRequestStateOutput{Body: CatalogItemRequestState{State: string(mediarequests.SeasonRequestNone), SeasonNumber: title.Season}}
	if reg.deps.Requests == nil || !reg.unavailableEpisodesShown(ctx) {
		return out, nil
	}
	requests, requestViewer, p := reg.requestViewer(ctx)
	if p != nil {
		return nil, p
	}
	state, err := requests.SeasonRequestState(ctx, requestViewer, title)
	if err != nil {
		return nil, requestProblem(err)
	}
	out.Body.State = string(state.State)
	out.Body.RequestedByViewer, out.Body.Following, out.Body.TMDBID = state.RequestedByViewer, state.Following, state.TMDBID
	if req := state.Request; req != nil {
		out.Body.Request = &MediaRequestCreate{MediaType: string(req.MediaType), TMDBID: req.TMDBID, TVDBID: req.TVDBID, IMDbID: req.IMDbID,
			Title: req.Title, Year: req.Year, Seasons: req.Seasons}
	}
	return out, nil
}
