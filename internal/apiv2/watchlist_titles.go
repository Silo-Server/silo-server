package apiv2

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/imagesize"
	"github.com/Silo-Server/silo-server/internal/metadata/tmdb"
	mediarequests "github.com/Silo-Server/silo-server/internal/requests"
	"github.com/Silo-Server/silo-server/internal/watchlist"
)

// Watchlist titles: the acting profile's watchlist entries for movies and
// series the library doesn't have yet, keyed by TMDB ID. They live on the
// requests surface, so the three operations answer 409 capability_disabled
// while requests are off; the entries are kept. An entry whose title reaches
// the library moves onto the library watchlist (GET /watchlist) on the next
// read.

// WatchlistTitleService is the slice of *handlers.PersonalDataHandler the
// watchlist title operations use. Every method acts as the viewer's profile
// and returns an *handlers.APIError on failure.
type WatchlistTitleService interface {
	// ListWatchlistTitlesPage answers at most limit of the entries ordered by
	// (added_at DESC, title id DESC) strictly after the key (nil = from the
	// newest). The first page first moves the entries the library now has
	// onto the library watchlist.
	ListWatchlistTitlesPage(ctx context.Context, viewer handlers.PersonalListViewer, after *watchlist.PageKey, limit int) ([]watchlist.Entry, error)
	// FindWatchlistTitle answers the title holding the TMDB ID, current or
	// former, or nil when no watchlist tracks it.
	FindWatchlistTitle(ctx context.Context, mediaType string, tmdbID int) (*watchlist.Title, error)
	// AddWatchlistTitle puts the title on the library watchlist when the
	// viewer may see the one library item that has it, else keeps it as an
	// entry. A title already there keeps its added_at.
	AddWatchlistTitle(ctx context.Context, viewer handlers.PersonalListViewer, snap watchlist.Snapshot) (handlers.WatchlistTitleAdded, error)
	// ObserveWatchlistTitle reads the shared title and this viewer's entry.
	// matched answers whether the viewer may see a library item that has the
	// title, listed or not.
	ObserveWatchlistTitle(ctx context.Context, viewer handlers.PersonalListViewer, title watchlist.TitleIDs) (observed *watchlist.Observation, matched bool, err error)
	// WatchlistNeedsExternalIDs answers whether a listed item could match by
	// IMDb or TVDB despite no match by TMDB ID.
	WatchlistNeedsExternalIDs(ctx context.Context, viewer handlers.PersonalListViewer, mediaType string) (bool, error)
	// WatchlistTitleChanged answers whether an observed entry, in either form,
	// has been removed or replaced since.
	WatchlistTitleChanged(ctx context.Context, viewer handlers.PersonalListViewer, observed *watchlist.Observation) (bool, error)
	// RemoveWatchlistTitle removes the observed entry and matching library
	// item. It answers a 409 APIError when it cannot tell whether the library
	// entry was reordered or replaced.
	RemoveWatchlistTitle(ctx context.Context, viewer handlers.PersonalListViewer, mediaType string, tmdbID int, observed *watchlist.Observation) error
	// WatchlistMembership answers which titles (by any TMDB ID they have
	// held) and which library items are on the viewer's watchlist.
	WatchlistMembership(ctx context.Context, viewer handlers.PersonalListViewer, keys []watchlist.TitleKey, itemIDs []string) (map[watchlist.TitleKey]bool, map[string]bool, error)
	// WatchlistTitleOff answers whether the title is off the viewer's
	// watchlist both as an entry and, once the library has it, as a library
	// watchlist item.
	WatchlistTitleOff(ctx context.Context, viewer handlers.PersonalListViewer, snap watchlist.Snapshot) (bool, error)
	// LibraryWatchlistTitles answers which titles have a library item the
	// viewer may open on their library watchlist, matched by every ID as the
	// add matches one.
	LibraryWatchlistTitles(ctx context.Context, viewer handlers.PersonalListViewer, titles []watchlist.TitleIDs) (map[watchlist.TitleKey]bool, error)
	// WatchlistItemTitle answers a library movie or series' media type and
	// every TMDB ID it has carried; nothing for any other item.
	WatchlistItemTitle(ctx context.Context, itemID string) (string, []int, error)
}

// WatchlistRequestService is the slice of *requests.Service the watchlist
// title operations use: the requests gate and rating ceiling, the TMDB
// detail of a title being added, and watchlist requests.
type WatchlistRequestService interface {
	WatchlistCeiling(ctx context.Context, viewer mediarequests.Viewer) (string, error)
	WatchlistTitleDetail(ctx context.Context, viewer mediarequests.Viewer, mediaType mediarequests.MediaType, tmdbID int) (*tmdb.MediaDetail, error)
	TitleExternalIDs(ctx context.Context, mediaType mediarequests.MediaType, tmdbID int) (imdbID string, tvdbID int, err error)
	RequestFromWatchlist(ctx context.Context, viewer mediarequests.Viewer, title mediarequests.WatchlistTitle) (mediarequests.RequestState, error)
	WithdrawLibraryWatchlistRequests(ctx context.Context, viewer mediarequests.Viewer, itemID string, stillListed func() (bool, error), titleIDs ...int) error
	WithdrawWatchlistRequests(ctx context.Context, viewer mediarequests.Viewer, mediaType mediarequests.MediaType, ids []int, stillListed func() (bool, error)) error
	WatchlistRequestStates(ctx context.Context, viewer mediarequests.Viewer, titles []mediarequests.WatchlistTitle) (map[mediarequests.WatchlistKey]mediarequests.RequestState, error)
}

// WatchlistTitleListInput is the listWatchlistTitles query.
type WatchlistTitleListInput struct {
	LimitParam
	Cursor string `query:"cursor" doc:"Opaque cursor from page.next_cursor" example:"eyJvIjo1MH0"`
}

// WatchlistTitleInput names one title by its TMDB identity.
type WatchlistTitleInput struct {
	MediaType string `path:"media_type" enum:"movie,series" doc:"The media type" example:"movie"`
	TMDBID    int    `path:"tmdb_id" minimum:"1" doc:"TMDB identifier (external, not a Silo ID). A title's former TMDB ID still names it" example:"949"`
}

// WatchlistTitle is one watchlist entry for a title the library doesn't have.
type WatchlistTitle struct {
	MediaType     string            `json:"media_type" doc:"movie or series" example:"movie"`
	TMDBID        int               `json:"tmdb_id" doc:"The title's current TMDB identifier (external, not a Silo ID)" example:"949"`
	Title         string            `json:"title" example:"Heat"`
	Year          int               `json:"year,omitempty" example:"1995"`
	ReleaseDate   string            `json:"release_date,omitempty" format:"date" doc:"Calendar date, YYYY-MM-DD: the release date of a movie, the first air date of a series" example:"1995-12-15"`
	PosterPath    string            `json:"poster_path,omitempty" doc:"TMDB image path" example:"/abc.jpg"`
	VoteAverage   *float64          `json:"vote_average,omitempty" doc:"TMDB rating out of 10; absent while the title has no votes" example:"7.9"`
	ContentRating string            `json:"content_rating,omitempty" doc:"US certification" example:"R"`
	AddedAt       Instant           `json:"added_at" doc:"When the title joined the watchlist" example:"2026-01-02T03:04:05.000Z"`
	Status        string            `json:"status" doc:"active, needs_review (TMDB deleted the ID and several titles could replace it) or removed (TMDB deleted the ID and nothing replaces it). More values may be added: read an unknown one as active" example:"active"`
	Request       RequestMediaState `json:"request" doc:"The title's request state for the viewer, with download progress while it downloads"`
}

// WatchlistTitleCollection is the named envelope the contract carries: the
// profile's watchlist titles, newest entry first.
type WatchlistTitleCollection struct {
	Collection[WatchlistTitle]
}

// WatchlistTitleCollectionOutput is the listWatchlistTitles response.
type WatchlistTitleCollectionOutput struct {
	Body WatchlistTitleCollection
}

// WatchlistTitleEntry is where addWatchlistTitle put a title.
type WatchlistTitleEntry struct {
	MediaType string            `json:"media_type" doc:"movie or series" example:"movie"`
	TMDBID    int               `json:"tmdb_id" doc:"The title's current TMDB identifier (external, not a Silo ID)" example:"949"`
	AddedAt   Instant           `json:"added_at" doc:"When the title joined the watchlist; adding it again keeps the first time" example:"2026-01-02T03:04:05.000Z"`
	ItemID    ID                `json:"item_id,omitempty" doc:"The catalog item, when the library has the title and the entry went to the library watchlist" example:"movie:heat-1995"`
	Request   RequestMediaState `json:"request" doc:"The title's request state after the add, including why a watchlist request was refused"`
}

// WatchlistTitleEntryOutput is the addWatchlistTitle response.
type WatchlistTitleEntryOutput struct {
	Body WatchlistTitleEntry
}

// watchlistTitlePosition is the listWatchlistTitles cursor payload: the
// keyset of the last entry the previous page emitted.
type watchlistTitlePosition struct {
	AddedAt time.Time `json:"a"`
	TitleID int64     `json:"t"`
}

const (
	opListWatchlistTitles  = "listWatchlistTitles"
	opAddWatchlistTitle    = "addWatchlistTitle"
	opDeleteWatchlistTitle = "deleteWatchlistTitle"
)

func registerWatchlistTitles(reg *Registry) {
	cursors := NewCursors(reg.deps.CursorSecret)

	list := humaOp(http.MethodGet, Prefix+"/watchlist/titles", opListWatchlistTitles, "watchlist",
		"List the acting profile's watchlist entries for titles the library doesn't have, newest first. Entries whose title reached the library move to the library watchlist first; titles above the viewer's rating ceiling are omitted.")
	list.Errors = []int{http.StatusConflict}
	Register(reg, withOrigins(viewerOperation(list), grantedProfileState), func(ctx context.Context, in *WatchlistTitleListInput) (*WatchlistTitleCollectionOutput, error) {
		return reg.listWatchlistTitles(ctx, cursors, in)
	})

	add := humaOp(http.MethodPut, Prefix+"/watchlist/titles/{media_type}/{tmdb_id}", opAddWatchlistTitle, "watchlist",
		"Add a title to the acting profile's watchlist. A title the library has goes onto the library watchlist; otherwise it is kept by TMDB ID. When watchlist requests apply, a title outside the library is requested, or its open request followed; a library title held only above the viewer's playback quality limit is requested only while it has no open request, and a series held that way not at all while missing_seasons_requestable on GET /requests/status is false. Automatic retries are unsafe because provider, refresh and request effects are not change-gated.")
	add.Errors = []int{http.StatusNotFound, http.StatusConflict}
	Register(reg, Operation{Operation: add, Class: ClassProfileScoped, ServiceBacked: true, DemoRestricted: true, RetrySafety: RetrySafetyNonRetryable, Origins: grantedWatchlistTitle}, reg.addWatchlistTitle)

	remove := humaOp(http.MethodDelete, Prefix+"/watchlist/titles/{media_type}/{tmdb_id}", opDeleteWatchlistTitle, "watchlist",
		"Remove a title from the acting profile's watchlist by its current or a former TMDB ID, from the library watchlist too, and withdraw the request the watchlist made for it while nothing has been sent. A session another app's key opened removes the entry and withdraws nothing. An absent entry succeeds, but automatic retries can repeat provider and refresh effects. When neither a watchlist nor a library item the viewer can see has the title by the IDs the server holds, its IMDb and TVDB IDs are read from TMDB. If TMDB cannot answer, the request is still withdrawn, and the response is 503 dependency_unavailable only when the library watchlist has a possible match of the same media type. This can be an item with an IMDb or TVDB ID and no TMDB ID, or a series with a TVDB ID even if its TMDB ID differs. If the server cannot distinguish a reorder from a new library watchlist entry with the same added time, it keeps the entry and returns 409 conflict. The request may already have been withdrawn. Refresh the watchlist and retry only if the viewer still wants to remove the title.")
	remove.DefaultStatus = http.StatusNoContent
	remove.Errors = []int{http.StatusConflict}
	Register(reg, Operation{Operation: remove, Class: ClassProfileScoped, ServiceBacked: true, DemoRestricted: true, RetrySafety: RetrySafetyNonRetryable, Origins: grantedWatchlistTitle}, reg.deleteWatchlistTitle)
}

// watchlistTitleViewer resolves the viewer for both services and the rating
// ceiling. It answers 409 capability_disabled while requests are off.
func (reg *Registry) watchlistTitleViewer(ctx context.Context) (handlers.PersonalListViewer, mediarequests.Viewer, string, *Problem) {
	if reg.deps.WatchlistTitles == nil {
		return handlers.PersonalListViewer{}, mediarequests.Viewer{}, "", unavailable("watchlist")
	}
	if reg.deps.WatchlistRequests == nil {
		return handlers.PersonalListViewer{}, mediarequests.Viewer{}, "", unavailable("requests")
	}
	viewer, p := personalListViewer(ctx, imagesize.Request{})
	if p != nil {
		return handlers.PersonalListViewer{}, mediarequests.Viewer{}, "", p
	}
	rv, p := lifecycleViewer(ctx)
	if p != nil {
		return handlers.PersonalListViewer{}, mediarequests.Viewer{}, "", p
	}
	ceiling, err := reg.deps.WatchlistRequests.WatchlistCeiling(ctx, rv)
	if err != nil {
		return handlers.PersonalListViewer{}, mediarequests.Viewer{}, "", requestProblem(err)
	}
	return viewer, rv, ceiling, nil
}

// watchlistTitleScope binds the cursor to the profile and the viewer policy,
// whose rating ceiling filters the page, and to the keyset it pages by.
func watchlistTitleScope(ctx context.Context, viewer handlers.PersonalListViewer) CursorScope {
	return CursorScope{
		OperationID: opListWatchlistTitles,
		Security:    strconv.Itoa(viewer.UserID) + "/" + viewer.ProfileID + "/" + viewerScopeDigest(ctx),
		Sort:        "-added_at,-title_id",
		Tiebreaker:  "title_id",
	}
}

// listWatchlistTitles pages by keyset. A limit+1 probe decides has_more from
// the raw rows, so a title above the ceiling never hides the rows behind it.
func (reg *Registry) listWatchlistTitles(ctx context.Context, cursors *Cursors, in *WatchlistTitleListInput) (*WatchlistTitleCollectionOutput, error) {
	viewer, rv, ceiling, p := reg.watchlistTitleViewer(ctx)
	if p != nil {
		return nil, p
	}
	scope := watchlistTitleScope(ctx, viewer)
	var after *watchlist.PageKey
	if in.Cursor != "" {
		var pos watchlistTitlePosition
		if p := cursors.Decode(scope, in.Cursor, &pos); p != nil {
			return nil, p
		}
		after = &watchlist.PageKey{AddedAt: pos.AddedAt, TitleID: pos.TitleID}
	}
	entries, err := reg.deps.WatchlistTitles.ListWatchlistTitlesPage(ctx, viewer, after, in.Limit+1)
	if err != nil {
		return nil, serviceProblem(err)
	}
	next := ""
	if len(entries) > in.Limit {
		entries = entries[:in.Limit]
		last := entries[len(entries)-1].PageKey()
		if next, err = cursors.Encode(scope, watchlistTitlePosition{AddedAt: last.AddedAt, TitleID: last.TitleID}); err != nil {
			return nil, NewProblem(TypeInternalError, "An unexpected error occurred.")
		}
	}
	visible := make([]watchlist.Entry, 0, len(entries))
	titles := make([]mediarequests.WatchlistTitle, 0, len(entries))
	for _, e := range entries {
		// The stored US certification alone, as Discover filters; a title
		// without one fails closed under a ceiling.
		if ceiling != "" && !access.RatingAllowed(e.Title.Certification, ceiling) {
			continue
		}
		visible = append(visible, e)
		titles = append(titles, requestTitleOf(e.Title.Snapshot()))
	}
	states, err := reg.deps.WatchlistRequests.WatchlistRequestStates(ctx, rv, titles)
	if err != nil {
		return nil, requestProblem(err)
	}
	items := make([]WatchlistTitle, 0, len(visible))
	for _, e := range visible {
		t := e.Title
		item := WatchlistTitle{
			MediaType: t.MediaType, TMDBID: t.TMDBID, Title: t.Title, Year: t.Year, PosterPath: t.PosterPath,
			VoteAverage: t.VoteAverage, ContentRating: t.Certification, AddedAt: NewInstant(e.AddedAt),
			Status:  string(t.State),
			Request: requestMediaStateOf(states[mediarequests.WatchlistKey{MediaType: mediarequests.MediaType(t.MediaType), TMDBID: t.TMDBID}]),
		}
		if t.ReleaseDate != nil {
			item.ReleaseDate = t.ReleaseDate.Format(time.DateOnly)
		}
		items = append(items, item)
	}
	return &WatchlistTitleCollectionOutput{Body: WatchlistTitleCollection{Collection: Paginated(items, next)}}, nil
}

// addWatchlistTitle saves the entry first and applies watchlist requests
// after, so a refused or failed request never loses the entry, and a repeat
// is a no-op once either step has succeeded.
func (reg *Registry) addWatchlistTitle(ctx context.Context, in *WatchlistTitleInput) (*WatchlistTitleEntryOutput, error) {
	viewer, rv, ceiling, p := reg.watchlistTitleViewer(ctx)
	if p != nil {
		return nil, p
	}
	snap, p := reg.watchlistTitleSnapshot(ctx, rv, ceiling, in)
	if p != nil {
		return nil, p
	}
	added, err := reg.deps.WatchlistTitles.AddWatchlistTitle(ctx, viewer, snap)
	if err != nil {
		return nil, serviceProblem(err)
	}
	title := requestTitleOf(snap)
	var state mediarequests.RequestState
	// A session another app's key opened keeps the entry but makes and
	// follows no media request: that spends the person's request allowance
	// in their name. It reports the state as it stands.
	granted := grantedAppSession(claimsFrom(ctx))
	if added.ItemID != "" {
		title.LibraryItem = true
		state, err = reg.libraryTitleState(ctx, rv, title, added.ItemID)
	} else if granted {
		state, err = reg.watchlistTitleState(ctx, rv, title)
	}
	if err != nil {
		return nil, requestProblem(err)
	}
	// A library item the viewer can open may still be held only above their
	// playback quality limit, and then it is requested like any other title.
	// An open request hides whether it is, so the add leaves that title alone.
	if !granted && (added.ItemID == "" || state.Requestable) {
		if state, p = reg.requestWatchlistTitle(ctx, viewer, rv, snap, title, added.ItemID); p != nil {
			return nil, p
		}
	}
	return &WatchlistTitleEntryOutput{Body: WatchlistTitleEntry{
		MediaType: snap.MediaType, TMDBID: snap.TMDBID, AddedAt: NewInstant(added.AddedAt),
		ItemID: ID(added.ItemID), Request: requestMediaStateOf(state),
	}}, nil
}

// watchlistTitleState is the viewer's request state for one title.
func (reg *Registry) watchlistTitleState(ctx context.Context, rv mediarequests.Viewer, title mediarequests.WatchlistTitle) (mediarequests.RequestState, error) {
	states, err := reg.deps.WatchlistRequests.WatchlistRequestStates(ctx, rv, []mediarequests.WatchlistTitle{title})
	if err != nil {
		return mediarequests.RequestState{}, err
	}
	return states[mediarequests.WatchlistKey{MediaType: title.MediaType, TMDBID: title.TMDBID}], nil
}

// libraryTitleState is the viewer's request state for a title the add put on
// the library watchlist. The item can carry a TMDB ID the title has since
// moved from, which the title's own ID misses, so a version the viewer may
// play or an open request under any of the item's IDs makes it
// unrequestable, a playable version first.
func (reg *Registry) libraryTitleState(ctx context.Context, rv mediarequests.Viewer, title mediarequests.WatchlistTitle, itemID string) (mediarequests.RequestState, error) {
	state, err := reg.watchlistTitleState(ctx, rv, title)
	if err != nil || !state.Requestable {
		return state, err
	}
	mediaType, tmdbIDs, err := reg.deps.WatchlistTitles.WatchlistItemTitle(ctx, itemID)
	if err != nil {
		return state, err
	}
	var own []mediarequests.WatchlistTitle
	for _, id := range tmdbIDs {
		if id != title.TMDBID {
			own = append(own, mediarequests.WatchlistTitle{MediaType: mediarequests.MediaType(mediaType), TMDBID: id})
		}
	}
	if len(own) == 0 {
		return state, nil
	}
	states, err := reg.deps.WatchlistRequests.WatchlistRequestStates(ctx, rv, own)
	if err != nil {
		return state, err
	}
	for _, s := range states {
		if s.Requestable {
			continue
		}
		if s.Status == "" {
			return s, nil
		}
		state = s
	}
	return state, nil
}

// requestWatchlistTitle applies watchlist requests to a title just saved to
// the watchlist and returns its request state.
func (reg *Registry) requestWatchlistTitle(ctx context.Context, viewer handlers.PersonalListViewer, rv mediarequests.Viewer, snap watchlist.Snapshot, title mediarequests.WatchlistTitle, itemID string) (mediarequests.RequestState, *Problem) {
	state, err := reg.deps.WatchlistRequests.RequestFromWatchlist(ctx, rv, title)
	if err != nil {
		return state, requestProblem(err)
	}
	// A delete of the same title can run between the save and the
	// request: it withdraws, then removes the entry. Rechecking the entry
	// after requesting, with the delete withdrawing again after its
	// removal, leaves no request behind whichever way the two interleave.
	off, err := reg.deps.WatchlistTitles.WatchlistTitleOff(ctx, viewer, snap)
	if err != nil {
		return state, serviceProblem(err)
	}
	if !off {
		return state, nil
	}
	if itemID != "" {
		err = reg.deps.WatchlistRequests.WithdrawLibraryWatchlistRequests(ctx, rv, itemID, func() (bool, error) {
			return reg.libraryWatchlistHas(ctx, viewer, itemID)
		})
	} else {
		err = reg.withdrawWatchlistRequests(ctx, rv, snap.MediaType, append([]int{snap.TMDBID}, snap.FormerTMDBIDs...), nil)
	}
	if err != nil {
		return state, requestProblem(err)
	}
	if state, err = reg.watchlistTitleState(ctx, rv, title); err != nil {
		return state, requestProblem(err)
	}
	return state, nil
}

// watchlistTitleSnapshot resolves what the add stores: a title a watchlist
// already tracks under the ID (current or former) keeps its stored snapshot,
// which the refresh keeps current; any other title is read from TMDB. A
// title TMDB doesn't have or above the viewer's ceiling is a 404, as the
// title detail answers it.
func (reg *Registry) watchlistTitleSnapshot(ctx context.Context, rv mediarequests.Viewer, ceiling string, in *WatchlistTitleInput) (watchlist.Snapshot, *Problem) {
	notFound := NewProblem(TypeNotFound, "The title was not found.")
	known, err := reg.deps.WatchlistTitles.FindWatchlistTitle(ctx, in.MediaType, in.TMDBID)
	if err != nil {
		return watchlist.Snapshot{}, serviceProblem(err)
	}
	if known != nil {
		if ceiling != "" && !access.RatingAllowed(known.Certification, ceiling) {
			return watchlist.Snapshot{}, notFound
		}
		return known.Snapshot(), nil
	}
	detail, err := reg.deps.WatchlistRequests.WatchlistTitleDetail(ctx, rv, mediarequests.MediaType(in.MediaType), in.TMDBID)
	if errors.Is(err, mediarequests.ErrNotFound) {
		return watchlist.Snapshot{}, notFound
	}
	if err != nil {
		return watchlist.Snapshot{}, requestProblem(err)
	}
	snap, err := watchlist.SnapshotFromDetail(detail)
	if err != nil {
		slog.WarnContext(ctx, "watchlist title detail is unusable", "component", "watchlist",
			"media_type", in.MediaType, "tmdb_id", in.TMDBID, "error", err)
		return watchlist.Snapshot{}, notFound
	}
	return snap, nil
}

// deleteWatchlistTitle withdraws the watchlist's request under every TMDB ID
// the title has had, removes the entries, then withdraws once more if the
// title is still off the watchlist. A request keeps the ID it was made under.
// The first withdrawal runs before the removal because removing the last
// entry drops the title and its former IDs: a failure part way leaves the
// entry, so a retry still knows every ID. It is skipped when the entry this
// delete observed was replaced meanwhile, whose request is wanted. The second
// catches a request an overlapping add made after the first; it is skipped
// when a re-add already put the title back, whose request is wanted. The add
// rechecks its own entry after requesting for the other order.
//
// The title is looked for by the IDs the server holds. Only when no watchlist
// tracks it and no library item the viewer may see has it does TMDB supply its
// IMDb and TVDB IDs, for an item that may match by another ID. When TMDB cannot
// answer, the requests are still withdrawn, and the delete fails only if the
// library watchlist lists such an item, which may be this title.
func (reg *Registry) deleteWatchlistTitle(ctx context.Context, in *WatchlistTitleInput) (*struct{}, error) {
	viewer, rv, _, p := reg.watchlistTitleViewer(ctx)
	if p != nil {
		return nil, p
	}
	title := watchlist.TitleIDs{TitleKey: watchlist.TitleKey{MediaType: in.MediaType, TMDBID: in.TMDBID}}
	observed, matched, err := reg.deps.WatchlistTitles.ObserveWatchlistTitle(ctx, viewer, title)
	if err != nil {
		return nil, serviceProblem(err)
	}
	var lookupErr error
	if observed == nil && !matched {
		title.IMDbID, title.TVDBID, lookupErr = reg.deps.WatchlistRequests.TitleExternalIDs(ctx, mediarequests.MediaType(in.MediaType), in.TMDBID)
		if title.IMDbID != "" || title.TVDBID > 0 {
			if observed, _, err = reg.deps.WatchlistTitles.ObserveWatchlistTitle(ctx, viewer, title); err != nil {
				return nil, serviceProblem(err)
			}
		}
	}
	if err := reg.removeObservedWatchlistTitle(ctx, viewer, rv, title, observed); err != nil {
		return nil, err
	}
	if lookupErr == nil {
		return nil, nil
	}
	slog.WarnContext(ctx, "reading a title's external ids for its watchlist removal failed", "component", "watchlist",
		"media_type", in.MediaType, "tmdb_id", in.TMDBID, "error", lookupErr)
	missed, err := reg.deps.WatchlistTitles.WatchlistNeedsExternalIDs(ctx, viewer, in.MediaType)
	if err != nil {
		return nil, serviceProblem(err)
	}
	if missed {
		return nil, NewProblem(TypeDependencyUnavailable, "The title could not be matched to the library. Try again.")
	}
	return nil, nil
}

// removeObservedWatchlistTitle withdraws the title's requests and removes the
// observed entry, in the order deleteWatchlistTitle describes.
func (reg *Registry) removeObservedWatchlistTitle(ctx context.Context, viewer handlers.PersonalListViewer, rv mediarequests.Viewer, title watchlist.TitleIDs, observed *watchlist.Observation) error {
	snap := watchlist.Snapshot{MediaType: title.MediaType, TMDBID: title.TMDBID, IMDbID: title.IMDbID, TVDBID: title.TVDBID}
	ids := []int{title.TMDBID}
	if observed != nil {
		known := observed.Title
		snap = known.Snapshot()
		ids = append(ids, known.TMDBID)
		ids = append(ids, known.FormerTMDBIDs...)
	}
	// A session another app's key opened removes the entry and withdraws no
	// request: a request is the person's, whoever's watchlist made it.
	if grantedAppSession(claimsFrom(ctx)) {
		if err := reg.deps.WatchlistTitles.RemoveWatchlistTitle(ctx, viewer, title.MediaType, title.TMDBID, observed); err != nil {
			return serviceProblem(err)
		}
		return nil
	}
	stillListed := func() (bool, error) {
		off, err := reg.deps.WatchlistTitles.WatchlistTitleOff(ctx, viewer, snap)
		return !off, err
	}
	// With nothing observed, any entry seen now is a newer add's.
	changed := stillListed
	if observed.Listed() {
		changed = func() (bool, error) {
			return reg.deps.WatchlistTitles.WatchlistTitleChanged(ctx, viewer, observed)
		}
	}
	withdraw := func(skip func() (bool, error)) error {
		if observed != nil && observed.Library != nil && observed.EntryVersion == "" {
			return reg.deps.WatchlistRequests.WithdrawLibraryWatchlistRequests(ctx, rv, observed.Library.MediaItemID, skip, ids...)
		}
		return reg.withdrawWatchlistRequests(ctx, rv, title.MediaType, ids, skip)
	}
	if err := withdraw(changed); err != nil {
		return requestProblem(err)
	}
	if err := reg.deps.WatchlistTitles.RemoveWatchlistTitle(ctx, viewer, title.MediaType, title.TMDBID, observed); err != nil {
		return serviceProblem(err)
	}
	if err := withdraw(stillListed); err != nil {
		return requestProblem(err)
	}
	return nil
}

// withdrawWatchlistRequests withdraws the viewer's watchlist request under
// each distinct TMDB ID.
func (reg *Registry) withdrawWatchlistRequests(ctx context.Context, rv mediarequests.Viewer, mediaType string, ids []int, stillListed func() (bool, error)) error {
	seen := make([]int, 0, len(ids))
	for _, id := range ids {
		if slices.Contains(seen, id) {
			continue
		}
		seen = append(seen, id)
	}
	return reg.deps.WatchlistRequests.WithdrawWatchlistRequests(ctx, rv, mediarequests.MediaType(mediaType), seen, stillListed)
}

// requestTitleOf is the requests service's view of a stored title.
func requestTitleOf(s watchlist.Snapshot) mediarequests.WatchlistTitle {
	return mediarequests.WatchlistTitle{
		MediaType: mediarequests.MediaType(s.MediaType), TMDBID: s.TMDBID, IMDbID: s.IMDbID, TVDBID: s.TVDBID,
		Title: s.Title, Year: s.Year, PosterPath: s.PosterPath, FormerTMDBIDs: s.FormerTMDBIDs,
	}
}

// watchlistMark is one discovery result or detail whose in_watchlist a page
// hydrates.
type watchlistMark struct {
	title  watchlist.TitleIDs
	itemID string
	in     *bool
}

func watchlistMarksOf(results []RequestMediaResult) []watchlistMark {
	marks := make([]watchlistMark, 0, len(results))
	for i := range results {
		r := &results[i]
		marks = append(marks, watchlistMark{
			title:  watchlist.TitleIDs{TitleKey: watchlist.TitleKey{MediaType: r.MediaType, TMDBID: r.TMDBID}, IMDbID: r.imdbID, TVDBID: r.tvdbID},
			itemID: r.LibraryContentID, in: &r.InWatchlist,
		})
	}
	return marks
}

// playbackQualityLimited reports whether the viewer has a playback quality
// limit, the only reason a result in the library can lack its catalog item.
// An unresolved scope counts as limited.
func playbackQualityLimited(ctx context.Context) bool {
	scope, ok := scopeFrom(ctx)
	return !ok || access.NormalizePlaybackQuality(scope.MaxPlaybackQuality) != ""
}

// markInWatchlist sets in_watchlist on a page of results: the watchlist titles
// by TMDB ID, the library watchlist by catalog item, and, for a result
// without its catalog item (held only above the viewer's playback quality
// limit), the library watchlist through the title's library item. A failure
// is logged and leaves the flags false; it never fails the page.
func (reg *Registry) markInWatchlist(ctx context.Context, marks []watchlistMark) {
	if reg.deps.WatchlistTitles == nil || len(marks) == 0 {
		return
	}
	viewer, p := personalListViewer(ctx, imagesize.Request{})
	if p != nil {
		return
	}
	keys := make([]watchlist.TitleKey, 0, len(marks))
	itemIDs := make([]string, 0, len(marks))
	for _, m := range marks {
		if m.title.TMDBID > 0 {
			keys = append(keys, m.title.TitleKey)
		}
		if m.itemID != "" {
			itemIDs = append(itemIDs, m.itemID)
		}
	}
	onTitles, onItems, err := reg.deps.WatchlistTitles.WatchlistMembership(ctx, viewer, keys, itemIDs)
	if err != nil {
		slog.WarnContext(ctx, "reading watchlist membership for request results failed", "component", "watchlist", "error", err)
		return
	}
	// A result held only above the viewer's playback quality limit carries no
	// catalog item; its title's library item may still be on the watchlist.
	var fallback []watchlist.TitleIDs
	for _, m := range marks {
		*m.in = onTitles[m.title.TitleKey] || (m.itemID != "" && onItems[m.itemID])
		if !*m.in && m.itemID == "" && m.title.TMDBID > 0 {
			fallback = append(fallback, m.title)
		}
	}
	if len(fallback) == 0 || !playbackQualityLimited(ctx) {
		return
	}
	onLibrary, err := reg.deps.WatchlistTitles.LibraryWatchlistTitles(ctx, viewer, fallback)
	if err != nil {
		slog.WarnContext(ctx, "reading library watchlist membership for request results failed", "component", "watchlist", "error", err)
		return
	}
	for _, m := range marks {
		if onLibrary[m.title.TitleKey] {
			*m.in = true
		}
	}
}
