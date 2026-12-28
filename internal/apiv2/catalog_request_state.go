package apiv2

import (
	"context"
	"net/http"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	mediarequests "github.com/Silo-Server/silo-server/internal/requests"
)

// CatalogItemRequestStateInput names the season whose request state is read.
type CatalogItemRequestStateInput struct {
	ID        string `path:"id" minLength:"1" doc:"Content id of a season item" example:"series:signal-harbor-S02"`
	LibraryID ID     `query:"library_id" doc:"The library the season is being viewed in; picks its presentation when the series is in several"`
}

// CatalogItemRequestState is what a season page offers for requesting that
// season (getCatalogItemRequestState).
type CatalogItemRequestState struct {
	State        string              `json:"state" enum:"requestable,requested,none" doc:"Season offer state from local checks of the season mapping and active plugin, reported as requestable, requested, or none." example:"requestable"`
	SeasonNumber int                 `json:"season_number" doc:"The season's number" example:"2"`
	Request      *MediaRequestCreate `json:"request,omitempty" doc:"Present only when state is requestable, carrying the createRequest body for the offered season and its catalog_season_id rechecked at submission."`
	// The follow fields let a missing card offer following someone else's
	// request instead of a bare Requested.
	RequestedByViewer bool `json:"requested_by_viewer" doc:"When state is requested: whether the viewing profile made the active request. False otherwise." example:"false"`
	Following         bool `json:"following" doc:"True when state is requested and the viewing profile made or follows the open request covering this season." example:"false"`
	TMDBID            int  `json:"tmdb_id,omitempty" doc:"Present when state is requested and identifies the series on TMDB." example:"95396"`
}

// CatalogItemRequestStateOutput is the getCatalogItemRequestState response.
type CatalogItemRequestStateOutput struct {
	Body CatalogItemRequestState
}

func registerCatalogItemRequestState(reg *Registry) {
	Register(reg, withOrigins(viewerOperation(humaOp(http.MethodGet, Prefix+"/catalog/items/{id}/request-state", "getCatalogItemRequestState", "catalog",
		"Check locally whether a catalog season item is none, requestable, or requested under the active request plugin and current season mapping.")), grantedRequests), reg.getCatalogItemRequestState)
}

func (reg *Registry) catalogSeasonTitle(ctx context.Context, id string, libraryID ID) (*mediarequests.SeasonRequestTitle, *Problem) {
	svc, p := reg.catalogItems()
	if p != nil {
		return nil, p
	}
	viewer, p := reg.itemViewer(ctx, ArtworkQuery{}.Artwork(), libraryID, "")
	if p != nil {
		return nil, p
	}
	title, err := readViewerWithLibraryFallback(viewer, func(v handlers.ItemViewer) (mediarequests.SeasonRequestTitle, error) {
		return svc.SeasonRequestTitle(ctx, v, id)
	})
	if err != nil {
		return nil, serviceProblem(err)
	}
	return &title, nil
}

func (reg *Registry) getCatalogItemRequestState(ctx context.Context, in *CatalogItemRequestStateInput) (*CatalogItemRequestStateOutput, error) {
	title, p := reg.catalogSeasonTitle(ctx, in.ID, in.LibraryID)
	if p != nil {
		return nil, p
	}
	out := &CatalogItemRequestStateOutput{Body: CatalogItemRequestState{State: string(mediarequests.SeasonRequestNone), SeasonNumber: title.Season}}
	if reg.deps.Requests == nil || !reg.unavailableEpisodesShown(ctx) {
		return out, nil
	}
	requests, requestViewer, p := reg.requestViewer(ctx)
	if p != nil {
		return nil, p
	}
	state, err := requests.SeasonRequestState(ctx, requestViewer, *title)
	if err != nil {
		return nil, requestProblem(err)
	}
	out.Body.State = string(state.State)
	out.Body.RequestedByViewer, out.Body.Following, out.Body.TMDBID = state.RequestedByViewer, state.Following, state.TMDBID
	if req := state.Request; req != nil {
		out.Body.Request = &MediaRequestCreate{CatalogSeasonID: in.ID, MediaType: string(req.MediaType), TMDBID: req.TMDBID, TVDBID: req.TVDBID, IMDbID: req.IMDbID,
			Title: req.Title, Year: req.Year, Seasons: req.Seasons}
	}
	return out, nil
}
