package apiv2

import (
	"context"
	"net/http"
	"strconv"
	"strings"

	mediarequests "github.com/Silo-Server/silo-server/internal/requests"
)

// PersonMissingTitlesInput names the person and narrows the list.
type PersonMissingTitlesInput struct {
	ID        ID     `path:"id" doc:"Person identifier" example:"7"`
	MediaType string `query:"media_type" enum:"movie,series,all" default:"all" doc:"Restrict the list to movies or series" example:"all"`
	LimitParam
	Cursor string `query:"cursor" maxLength:"1024" doc:"Opaque cursor from page.next_cursor" example:"eyJpIjo1MH0"`
}

// PersonMissingTitle is one title the person is credited on that the
// library does not have, as a request card.
type PersonMissingTitle struct {
	RequestMediaResult
	Roles []string `json:"roles" doc:"The person's roles on the title: characters played, then crew jobs. Empty, never null" example:"[\"Lead Detective\"]"`
}

// PersonMissingTitles is the listPersonMissingTitles response.
type PersonMissingTitles struct {
	TMDBLinked bool                 `json:"tmdb_linked" doc:"Whether the person has a TMDB ID. A person without one has no provider filmography, so items is empty" example:"true"`
	Items      []PersonMissingTitle `json:"items" doc:"A page of the person's movies and series the library does not have, newest first and undated titles last; titles with the same date order by media type, then TMDB ID. Appearances as themselves or in archive footage are left out. Each carries its request state: with requests turned off the list stays, and a title without an active request reads requests_disabled. Empty, never null"`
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
		"Discover listPersonMissingTitles, the person page's list of titles the library does not have. allowed is false for a profile blocked from requests, which the list refuses.")), grantedCapability),
		reg.getPersonMissingTitlesCapability)

	cursors := NewCursors(reg.deps.CursorSecret)
	op := humaOp(http.MethodGet, Prefix+"/catalog/people/{id}/missing-titles", "listPersonMissingTitles", "catalog",
		"The movies and series a person is credited on (cast or crew) that the library does not have, from TMDB, each carrying its request state under this list's library matching. Creating a request checks the library again with the broader identity match, so a series the library holds under the same TVDB ID but another TMDB ID can be listed. Requesting it answers 409 (already available) when a download server that takes series cannot fetch single seasons, or when the library already has every season asked for (every aired season when none is named); otherwise the request asks for the seasons the library lacks. When TMDB details cannot be read, a named season is requested as given, even when the library already has it. A profile blocked from requests is refused.")
	Register(reg, withOrigins(viewerOperation(op), grantedRequests), func(ctx context.Context, in *PersonMissingTitlesInput) (*PersonMissingTitlesOutput, error) {
		return reg.listPersonMissingTitles(ctx, cursors, in)
	})
}

// getPersonMissingTitlesCapability answers allowed=false to a profile blocked
// from requests, which listPersonMissingTitles refuses.
func (reg *Registry) getPersonMissingTitlesCapability(ctx context.Context, _ *CapabilityInput) (*PersonMissingTitlesCapabilityOutput, error) {
	configured := reg.deps.Requests != nil && reg.deps.People != nil && reg.deps.CatalogAccess != nil &&
		len(reg.deps.CursorSecret) > 0
	doc := PersonMissingTitlesCapability{Capability: Capability{State: configuredCapabilityState(configured)}}
	if configured {
		svc, viewer, p := reg.requestViewer(ctx)
		if p != nil {
			return nil, p
		}
		allowed, err := svc.PersonMissingTitlesAllowed(ctx, viewer)
		if err != nil {
			return nil, requestProblem(err)
		}
		doc.Allowed = &allowed
	}
	return &PersonMissingTitlesCapabilityOutput{Body: doc}, nil
}

// personMissingPosition is the listPersonMissingTitles cursor payload: the
// key of the last title the previous page emitted.
type personMissingPosition struct {
	ReleaseDate string `json:"d"`
	MediaType   string `json:"t"`
	TMDBID      int    `json:"i"`
}

// personMissingScope binds a cursor to the viewer, its access policy, the
// person and their TMDB ID (a corrected ID is another filmography), and the
// media type filter.
func personMissingScope(ctx context.Context, viewer mediarequests.Viewer, personID, tmdbPersonID int, mediaType string) CursorScope {
	return CursorScope{
		OperationID: "listPersonMissingTitles",
		Security:    strconv.Itoa(viewer.UserID) + "/" + viewer.ProfileID + "/" + viewerScopeDigest(ctx),
		Filter:      strconv.Itoa(personID) + "/" + strconv.Itoa(tmdbPersonID) + "/" + mediaType,
		Sort:        "-release_date,media_type,tmdb_id",
		Tiebreaker:  "tmdb_id",
	}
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
	// Refuse a blocked profile before anything else, so the answer does not
	// depend on whether the person is linked.
	allowed, err := svc.PersonMissingTitlesAllowed(ctx, viewer)
	if err != nil {
		return nil, requestProblem(err)
	}
	if !allowed {
		return nil, requestProblem(mediarequests.ErrForbidden)
	}
	if p := cursors.Unconfigured(); p != nil {
		return nil, p
	}
	person, err := people.Person(ctx, int64(id), false, filter)
	if err != nil {
		return nil, serviceProblem(err)
	}
	out := PersonMissingTitles{Items: []PersonMissingTitle{}}
	tmdbPersonID := tmdbPersonIDOf(person.TmdbID)
	if tmdbPersonID <= 0 {
		// No filmography has pages, so a cursor (minted while the person
		// was linked, or made up) names nothing.
		if in.Cursor != "" {
			return nil, NewProblem(TypeInvalidCursor, "The cursor is malformed, tampered with, or belongs to a different query.")
		}
		return &PersonMissingTitlesOutput{Body: out}, nil
	}
	out.TMDBLinked = true
	scope := personMissingScope(ctx, viewer, id, tmdbPersonID, in.MediaType)
	var after *mediarequests.PersonTitleKey
	if in.Cursor != "" {
		var pos personMissingPosition
		if p := cursors.Decode(scope, in.Cursor, &pos); p != nil {
			return nil, p
		}
		after = &mediarequests.PersonTitleKey{ReleaseDate: pos.ReleaseDate, MediaType: mediarequests.MediaType(pos.MediaType), TMDBID: pos.TMDBID}
	}

	mediaType := mediarequests.MediaType(in.MediaType)
	if mediaType == "all" {
		mediaType = ""
	}
	page, err := svc.PersonMissingTitles(ctx, viewer, mediarequests.PersonTitlesQuery{TMDBPersonID: tmdbPersonID, MediaType: mediaType, After: after, Limit: in.Limit})
	if err != nil {
		return nil, requestProblem(err)
	}
	titles := page.Titles
	if page.More && len(titles) > 0 {
		last := titles[len(titles)-1].Key()
		next, err := cursors.Encode(scope, personMissingPosition{ReleaseDate: last.ReleaseDate, MediaType: string(last.MediaType), TMDBID: last.TMDBID})
		if err != nil {
			return nil, err
		}
		out.Page = PageInfo{NextCursor: next, HasMore: true}
	}
	results := make([]mediarequests.MediaResult, 0, len(titles))
	for _, title := range titles {
		results = append(results, title.MediaResult)
	}
	for i, result := range requestMediaResultsOf(results) {
		out.Items = append(out.Items, PersonMissingTitle{RequestMediaResult: result, Roles: NonNil(titles[i].Roles)})
	}
	marks := make([]watchlistMark, 0, len(out.Items))
	for i := range out.Items {
		item := &out.Items[i]
		marks = append(marks, watchlistMark{mediaType: item.MediaType, tmdbID: item.TMDBID, in: &item.InWatchlist})
	}
	reg.markInWatchlist(ctx, marks)
	return &PersonMissingTitlesOutput{Body: out}, nil
}

// tmdbPersonIDOf is the person's numeric TMDB ID, or 0 when they have none
// or it is not a number.
func tmdbPersonIDOf(raw string) int {
	id, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil {
		return 0
	}
	return id
}
