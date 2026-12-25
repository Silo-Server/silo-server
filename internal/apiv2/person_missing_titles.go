package apiv2

import (
	"context"
	"errors"
	"net/http"
	"strconv"

	mediarequests "github.com/Silo-Server/silo-server/internal/requests"
)

// PersonMissingTitlesInput names the person and narrows the list.
type PersonMissingTitlesInput struct {
	ID        ID     `path:"id" doc:"Person identifier" example:"7"`
	MediaType string `query:"media_type" enum:"movie,series,all" default:"all" doc:"Restrict the list to movies or series" example:"all"`
	Limit     int    `query:"limit" minimum:"1" maximum:"200" default:"20" doc:"Most titles to return. A page never holds more than 20, whatever the limit" example:"20"`
	Cursor    string `query:"cursor" maxLength:"1024" doc:"Opaque cursor from page.next_cursor" example:"eyJpIjo1MH0"`
}

// PersonMissingTitle is one title the person is credited on that the library
// does not have, as a request card.
type PersonMissingTitle struct {
	RequestMediaResult
	Roles []string `json:"roles" doc:"The person's roles on the title as display text in TMDB's wording: characters played, then crew jobs. Empty, never null" example:"[\"Lead Detective\"]"`
}

// PersonMissingTitles is the listPersonMissingTitles response.
type PersonMissingTitles struct {
	TMDBLinked bool                 `json:"tmdb_linked" doc:"Whether the person has a TMDB ID. A person without one has no filmography to read, so items is empty" example:"true"`
	Items      []PersonMissingTitle `json:"items" doc:"Movies and series the library does not have, newest first and undated titles last. A page can be shorter than the limit, or rarely empty, while page.has_more is true. Empty, never null"`
	Page       PageInfo             `json:"page" doc:"Cursor state"`
}

// PersonMissingTitlesOutput wraps PersonMissingTitles.
type PersonMissingTitlesOutput struct {
	Body PersonMissingTitles
}

// PersonMissingTitlesCapability says whether listPersonMissingTitles answers.
type PersonMissingTitlesCapability struct {
	Capability
}

// PersonMissingTitlesCapabilityOutput is the getPersonMissingTitlesCapability response.
type PersonMissingTitlesCapabilityOutput struct {
	Status       int
	ETag         string `header:"ETag"`
	CacheControl string `header:"Cache-Control"`
	Body         PersonMissingTitlesCapability
}

func registerPersonMissingTitles(reg *Registry) {
	Register(reg, withOrigins(viewerOperation(humaOp(http.MethodGet, Prefix+"/capabilities/person-missing-titles", "getPersonMissingTitlesCapability", "catalog",
		"Discover listPersonMissingTitles. state is disabled while requests are turned off, and allowed is false when they are off for this viewer. Hide the list unless state is available and allowed is true.")), grantedCapability),
		reg.getPersonMissingTitlesCapability)

	cursors := NewCursors(reg.deps.CursorSecret)
	list := humaOp(http.MethodGet, Prefix+"/catalog/people/{id}/missing-titles", "listPersonMissingTitles", "catalog",
		"The movies and series a person is credited on at TMDB that no enabled library on the server has, each with its request state. Refused with 409 capability_disabled while requests are turned off, and with 403 when they are off for this viewer.")
	list.Errors = []int{http.StatusConflict} // requests are turned off
	Register(reg, withOrigins(viewerOperation(list), grantedRequests),
		func(ctx context.Context, in *PersonMissingTitlesInput) (*PersonMissingTitlesOutput, error) {
			return reg.listPersonMissingTitles(ctx, cursors, in)
		})
}

func (reg *Registry) getPersonMissingTitlesCapability(ctx context.Context, _ *CapabilityInput) (*PersonMissingTitlesCapabilityOutput, error) {
	configured := reg.deps.Requests != nil && reg.deps.People != nil && reg.deps.CatalogAccess != nil &&
		len(reg.deps.CursorSecret) > 0
	doc := PersonMissingTitlesCapability{Capability: Capability{State: configuredCapabilityState(configured)}}
	if configured {
		svc, viewer, p := reg.requestViewer(ctx)
		if p != nil {
			return nil, p
		}
		err := svc.EnsurePersonMissingTitlesAllowed(ctx, viewer)
		switch {
		case errors.Is(err, mediarequests.ErrRequestsDisabled):
			doc.State = StateDisabled
		case err != nil && !errors.Is(err, mediarequests.ErrForbidden):
			return nil, requestProblem(err)
		}
		allowed := err == nil
		doc.Allowed = &allowed
	}
	return &PersonMissingTitlesCapabilityOutput{Body: doc}, nil
}

// personMissingPosition is the listPersonMissingTitles cursor payload.
type personMissingPosition struct {
	Offset int `json:"o"`
}

func (reg *Registry) listPersonMissingTitles(ctx context.Context, cursors *Cursors, in *PersonMissingTitlesInput) (*PersonMissingTitlesOutput, error) {
	people, p := reg.people()
	if p != nil {
		return nil, p
	}
	svc, viewer, p := reg.requestViewer(ctx)
	if p != nil {
		return nil, p
	}
	id, p := in.ID.positive(locationPathID)
	if p != nil {
		return nil, p
	}
	filter, p := reg.peopleAccessFilter(ctx)
	if p != nil {
		return nil, p
	}
	// Refused first, so the answer does not depend on the person.
	if err := svc.EnsurePersonMissingTitlesAllowed(ctx, viewer); err != nil {
		return nil, requestProblem(err)
	}
	if p := cursors.Unconfigured(); p != nil {
		return nil, p
	}
	person, err := people.Person(ctx, int64(id), false, filter)
	if err != nil {
		return nil, serviceProblem(err)
	}
	tmdbPersonID, err := strconv.Atoi(person.TmdbID)
	if err != nil {
		tmdbPersonID = 0 // missing or not a TMDB ID: nothing to read
	}
	// A corrected TMDB ID is another filmography, so its cursors differ.
	scope := CursorScope{
		OperationID: "listPersonMissingTitles",
		Security:    strconv.Itoa(viewer.UserID) + "/" + viewer.ProfileID + "/" + viewerScopeDigest(ctx),
		Filter:      strconv.Itoa(id) + "/" + strconv.Itoa(tmdbPersonID) + "/" + in.MediaType,
		Sort:        "-release_date",
		Tiebreaker:  "tmdb_id",
	}
	var position personMissingPosition
	if in.Cursor != "" {
		if p := cursors.Decode(scope, in.Cursor, &position); p != nil {
			return nil, p
		}
	}
	out := PersonMissingTitles{TMDBLinked: tmdbPersonID > 0, Items: []PersonMissingTitle{}}
	if !out.TMDBLinked {
		return &PersonMissingTitlesOutput{Body: out}, nil
	}
	query := mediarequests.PersonTitlesQuery{TMDBPersonID: tmdbPersonID, Offset: position.Offset, Limit: in.Limit}
	if in.MediaType != "all" {
		query.MediaType = mediarequests.MediaType(in.MediaType)
	}
	page, err := svc.PersonMissingTitles(ctx, viewer, query)
	if err != nil {
		return nil, requestProblem(err)
	}
	if page.Next > 0 {
		next, err := cursors.Encode(scope, personMissingPosition{Offset: page.Next})
		if err != nil {
			return nil, err
		}
		out.Page = PageInfo{NextCursor: next, HasMore: true}
	}
	results := make([]mediarequests.MediaResult, 0, len(page.Titles))
	for _, title := range page.Titles {
		results = append(results, title.MediaResult)
	}
	for i, result := range requestMediaResultsOf(results) {
		out.Items = append(out.Items, PersonMissingTitle{RequestMediaResult: result, Roles: NonNil(page.Titles[i].Roles)})
	}
	marks := make([]watchlistMark, 0, len(out.Items))
	for i := range out.Items {
		item := &out.Items[i]
		marks = append(marks, watchlistMark{mediaType: item.MediaType, tmdbID: item.TMDBID, in: &item.InWatchlist})
	}
	reg.markInWatchlist(ctx, marks)
	return &PersonMissingTitlesOutput{Body: out}, nil
}
