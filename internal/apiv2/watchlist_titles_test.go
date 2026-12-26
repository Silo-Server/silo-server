package apiv2

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/api/handlers"
	apimw "github.com/Silo-Server/silo-server/internal/api/middleware"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/metadata/tmdb"
	"github.com/Silo-Server/silo-server/internal/models"
	mediarequests "github.com/Silo-Server/silo-server/internal/requests"
	"github.com/Silo-Server/silo-server/internal/watchlist"
)

// fakeWatchlistTitles is a WatchlistTitleService over a fixed entry list,
// newest first. It records the calls it saw.
type fakeWatchlistTitles struct {
	known  map[watchlist.TitleKey]*watchlist.Title
	itemID string

	viewers []handlers.PersonalListViewer
	added   []watchlist.Snapshot
	// onList holds the titles the fake's adds put on the watchlist.
	// removedConcurrently makes an add's entry vanish at once, as a delete
	// of the same title running alongside it would.
	onList              map[watchlist.TitleKey]bool
	removedConcurrently bool
	// itemTMDB is the TMDB ID the library item carries.
	itemTMDB int
}

func (f *fakeWatchlistTitles) ListWatchlistTitlesPage(_ context.Context, viewer handlers.PersonalListViewer, after *watchlist.PageKey, limit int) ([]watchlist.Entry, error) {
	panic("unused")
}

func (f *fakeWatchlistTitles) FindWatchlistTitle(_ context.Context, mediaType string, tmdbID int) (*watchlist.Title, error) {
	return f.known[watchlist.TitleKey{MediaType: mediaType, TMDBID: tmdbID}], nil
}

func (f *fakeWatchlistTitles) AddWatchlistTitle(_ context.Context, viewer handlers.PersonalListViewer, snap watchlist.Snapshot) (handlers.WatchlistTitleAdded, error) {
	f.viewers = append(f.viewers, viewer)
	f.added = append(f.added, snap)
	if !f.removedConcurrently {
		if f.onList == nil {
			f.onList = map[watchlist.TitleKey]bool{}
		}
		key := watchlist.TitleKey{MediaType: snap.MediaType, TMDBID: snap.TMDBID}
		f.onList[key] = true
		if f.known == nil {
			f.known = make(map[watchlist.TitleKey]*watchlist.Title)
		}
		if f.known[key] == nil {
			f.known[key] = &watchlist.Title{ID: 1, MediaType: snap.MediaType, TMDBID: snap.TMDBID, Title: snap.Title}
		}
	}
	return handlers.WatchlistTitleAdded{ItemID: f.itemID, AddedAt: fixedTime()}, nil
}

func (f *fakeWatchlistTitles) ObserveWatchlistTitle(_ context.Context, _ handlers.PersonalListViewer, _ watchlist.TitleIDs) (*watchlist.Observation, bool, error) {
	panic("unused")
}

func (f *fakeWatchlistTitles) WatchlistNeedsExternalIDs(context.Context, handlers.PersonalListViewer, string) (bool, error) {
	panic("unused")
}

func (f *fakeWatchlistTitles) WatchlistTitleChanged(context.Context, handlers.PersonalListViewer, *watchlist.Observation) (bool, error) {
	panic("unused")
}

func (f *fakeWatchlistTitles) LibraryWatchlistTitles(context.Context, handlers.PersonalListViewer, []watchlist.TitleIDs) (map[watchlist.TitleKey]bool, error) {
	panic("unused")
}

func (f *fakeWatchlistTitles) WatchlistItemTitle(context.Context, string) (string, []int, error) {
	return "movie", []int{f.itemTMDB}, nil
}

func (f *fakeWatchlistTitles) RemoveWatchlistTitle(_ context.Context, viewer handlers.PersonalListViewer, mediaType string, tmdbID int, observed *watchlist.Observation) error {
	panic("unused")
}

func (f *fakeWatchlistTitles) WatchlistTitleOff(_ context.Context, _ handlers.PersonalListViewer, snap watchlist.Snapshot) (bool, error) {
	key := watchlist.TitleKey{MediaType: snap.MediaType, TMDBID: snap.TMDBID}
	return !f.onList[key], nil
}

func (f *fakeWatchlistTitles) WatchlistMembership(_ context.Context, _ handlers.PersonalListViewer, keys []watchlist.TitleKey, _ []string) (map[watchlist.TitleKey]bool, map[string]bool, error) {
	panic("unused")
}

// fakeWatchlistRequests is a WatchlistRequestService with a fixed ceiling
// and TMDB catalog.
type fakeWatchlistRequests struct {
	ceiling string
	details map[int]*tmdb.MediaDetail

	requested   []mediarequests.WatchlistTitle
	withdrawn   []int
	withdrawErr map[int]error
	// withdrawnItems holds the library items whose request was withdrawn.
	withdrawnItems []string
	// available holds the TMDB IDs the library has in a version the viewer
	// may play, openRequest those someone else has an open request for.
	available, openRequest map[int]bool
}

func (f *fakeWatchlistRequests) WatchlistCeiling(context.Context, mediarequests.Viewer) (string, error) {
	return f.ceiling, nil
}

func (f *fakeWatchlistRequests) WatchlistTitleDetail(_ context.Context, _ mediarequests.Viewer, _ mediarequests.MediaType, tmdbID int) (*tmdb.MediaDetail, error) {
	// As the service does: above the ceiling reads as not found.
	if d := f.details[tmdbID]; d != nil && (f.ceiling == "" || access.RatingAllowed(d.USCertification, f.ceiling)) {
		return d, nil
	}
	return nil, mediarequests.ErrNotFound
}

func (f *fakeWatchlistRequests) RequestFromWatchlist(_ context.Context, _ mediarequests.Viewer, title mediarequests.WatchlistTitle) (mediarequests.RequestState, error) {
	f.requested = append(f.requested, title)
	return mediarequests.RequestState{Status: mediarequests.StatusPending, RequestedByViewer: true}, nil
}

func (f *fakeWatchlistRequests) TitleExternalIDs(_ context.Context, _ mediarequests.MediaType, tmdbID int) (string, int, error) {
	return f.details[tmdbID].IMDbID, f.details[tmdbID].TVDBID, nil
}

func (f *fakeWatchlistRequests) WithdrawWatchlistRequests(_ context.Context, _ mediarequests.Viewer, _ mediarequests.MediaType, ids []int, _ func() (bool, error)) error {
	for _, id := range ids {
		f.withdrawn = append(f.withdrawn, id)
		if err := f.withdrawErr[id]; err != nil {
			return err
		}
	}
	return nil
}

func (f *fakeWatchlistRequests) WithdrawLibraryWatchlistRequests(_ context.Context, _ mediarequests.Viewer, itemID string, _ func() (bool, error), _ ...int) error {
	f.withdrawnItems = append(f.withdrawnItems, itemID)
	return nil
}

func (f *fakeWatchlistRequests) WatchlistRequestStates(_ context.Context, _ mediarequests.Viewer, titles []mediarequests.WatchlistTitle) (map[mediarequests.WatchlistKey]mediarequests.RequestState, error) {
	out := map[mediarequests.WatchlistKey]mediarequests.RequestState{}
	for _, t := range titles {
		state := mediarequests.RequestState{Requestable: true}
		if f.available[t.TMDBID] {
			state = mediarequests.RequestState{Reason: "already_available"}
		}
		// As the service does, an open request is reported before availability.
		if f.openRequest[t.TMDBID] {
			state = mediarequests.RequestState{Status: mediarequests.StatusPending, Reason: "already_requested"}
		}
		out[mediarequests.WatchlistKey{MediaType: t.MediaType, TMDBID: t.TMDBID}] = state
	}
	return out, nil
}

func watchlistTitlesDeps(titles *fakeWatchlistTitles, reqs *fakeWatchlistRequests) Dependencies {
	deps := favoritesDeps(&fakePersonalLists{watchlist: watchlistRows()})
	deps.WatchlistTitles = titles
	deps.WatchlistRequests = reqs
	return deps
}

// An add whose entry a concurrent delete took before the request landed
// withdraws the request it just made, so no request outlives the entry.
func TestAddWatchlistTitleWithdrawsWhenDeletedConcurrently(t *testing.T) {
	titles := &fakeWatchlistTitles{removedConcurrently: true}
	reqs := &fakeWatchlistRequests{details: map[int]*tmdb.MediaDetail{949: {MediaType: "movie", ID: 949, Title: "Heat", Year: 1995}}}
	h := newTestHandler(t, watchlistTitlesDeps(titles, reqs))
	rec := do(t, h, http.MethodPut, "/api/v2/watchlist/titles/movie/949", "", viewerHeaders())
	if rec.Code != http.StatusOK {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	if len(reqs.requested) != 1 || !slices.Equal(reqs.withdrawn, []int{949}) {
		t.Fatalf("requested = %v withdrawn = %v; want the request withdrawn after the entry vanished", reqs.requested, reqs.withdrawn)
	}

	// With the entry still there, nothing is withdrawn.
	titles.removedConcurrently, reqs.withdrawn, reqs.requested = false, nil, nil
	if rec := do(t, h, http.MethodPut, "/api/v2/watchlist/titles/movie/949", "", viewerHeaders()); rec.Code != http.StatusOK {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	if len(reqs.withdrawn) != 0 {
		t.Fatalf("withdrawn = %v, want none", reqs.withdrawn)
	}
}

// A title the viewer can open in the library is requested from the watchlist
// only when no copy there is within their playback quality limit. The item can
// still carry a TMDB ID the title has moved from (100 here, 949 now).
func TestAddWatchlistTitleInLibraryRequestsOnlyWhenNotAvailableToTheViewer(t *testing.T) {
	for _, tc := range []struct {
		name            string
		itemTMDB        int
		available, open map[int]bool
		want            int
	}{
		{name: "playable", itemTMDB: 949, available: map[int]bool{949: true}},
		{name: "above the limit", itemTMDB: 949, want: 1},
		{name: "playable under a former ID", itemTMDB: 100, available: map[int]bool{100: true}},
		{name: "above the limit under a former ID", itemTMDB: 100, want: 1},
		{name: "open request under a former ID", itemTMDB: 100, open: map[int]bool{100: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			titles := &fakeWatchlistTitles{itemID: "item-heat", itemTMDB: tc.itemTMDB}
			reqs := &fakeWatchlistRequests{available: tc.available, openRequest: tc.open,
				details: map[int]*tmdb.MediaDetail{949: {MediaType: "movie", ID: 949, Title: "Heat", Year: 1995}}}
			h := newTestHandler(t, watchlistTitlesDeps(titles, reqs))
			if rec := do(t, h, http.MethodPut, "/api/v2/watchlist/titles/movie/949", "", viewerHeaders()); rec.Code != http.StatusOK {
				t.Fatalf("%d %s", rec.Code, rec.Body.String())
			}
			if len(reqs.requested) != tc.want {
				t.Fatalf("requested %v, want %d", reqs.requested, tc.want)
			}
		})
	}
}

// Removing a library item withdraws its watchlist request only for a caller
// that may touch media requests: not for a session another app's key opened,
// nor for an API key without the requests scope.
func TestRemovingALibraryItemWithdrawsOnlyForRequestCallers(t *testing.T) {
	for _, tc := range []struct {
		name  string
		token string
		want  bool
	}{
		{"person", memberToken, true},
		{"another app", grantedAppToken, false},
		{"unscoped key", "sa_unscoped", true},
		{"watch:write key", "sa_watch", false},
		{"watch:write and requests key", "sa_both", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lists := &fakePersonalLists{watchlist: watchlistRows()}
			reqs := &fakeWatchlistRequests{}
			deps := watchlistTitlesDeps(&fakeWatchlistTitles{}, reqs)
			deps.PersonalLists = lists
			if strings.HasPrefix(tc.token, "sa_") {
				deps.Auth = apimw.NewAuthMiddleware(fakeTokens{}, fakeSessions{}, fakeAPIKeys{keys: map[string]*models.APIKey{
					"sa_unscoped": {ID: 1, UserID: 1},
					"sa_watch":    {ID: 2, UserID: 1, Scopes: []string{auth.ScopeWatchWrite}},
					"sa_both":     {ID: 3, UserID: 1, Scopes: []string{auth.ScopeWatchWrite, auth.ScopeRequests}},
				}}, fakeUsers{users: map[int]*models.User{1: {ID: 1, Role: "user", Enabled: true}}})
			}
			before := len(lists.watchlist)
			rec := do(t, newTestHandler(t, deps), http.MethodDelete, "/api/v2/watchlist/series:c", "", with(bearer(tc.token), "X-Profile-Id", "p-owner"))
			if rec.Code != http.StatusNoContent || len(lists.watchlist) != before-1 {
				t.Fatalf("%d %s, %d of %d entries left", rec.Code, rec.Body.String(), len(lists.watchlist), before)
			}
			if got := len(reqs.withdrawnItems) > 0; got != tc.want {
				t.Fatalf("withdrew %v, want a withdrawal %v", reqs.withdrawnItems, tc.want)
			}
		})
	}
}
