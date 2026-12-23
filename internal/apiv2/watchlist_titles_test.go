package apiv2

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/api/handlers"
	apimw "github.com/Silo-Server/silo-server/internal/api/middleware"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/metadata/tmdb"
	"github.com/Silo-Server/silo-server/internal/models"
	mediarequests "github.com/Silo-Server/silo-server/internal/requests"
	"github.com/Silo-Server/silo-server/internal/userstore"
	"github.com/Silo-Server/silo-server/internal/watchlist"
)

// fakeWatchlistTitles is a WatchlistTitleService over a fixed entry list,
// newest first. It records the calls it saw.
type fakeWatchlistTitles struct {
	entries []watchlist.Entry
	known   map[watchlist.TitleKey]*watchlist.Title
	itemID  string

	viewers []handlers.PersonalListViewer
	added   []watchlist.Snapshot
	removed []watchlist.TitleKey
	// onList holds the titles the fake's adds put on the watchlist.
	// removedConcurrently makes an add's entry vanish at once, as a delete
	// of the same title running alongside it would.
	onList              map[watchlist.TitleKey]bool
	removedConcurrently bool
	// readdedConcurrently makes a delete see the title back on the
	// watchlist after its removal, as an add running alongside it would.
	readdedConcurrently bool
	// itemTitles holds each library item's media type and TMDB IDs.
	itemTitles map[string]watchlist.TitleKey
	// library is the library watchlist membership reads, when set.
	library *fakePersonalLists
}

func (f *fakeWatchlistTitles) LibraryWatchlistTitles(_ context.Context, viewer handlers.PersonalListViewer, titles []watchlist.TitleIDs) (map[watchlist.TitleKey]bool, error) {
	out := map[watchlist.TitleKey]bool{}
	if f.library == nil {
		return out, nil
	}
	for item, key := range f.itemTitles {
		if !slices.ContainsFunc(titles, func(t watchlist.TitleIDs) bool { return t.TitleKey == key }) {
			continue
		}
		for _, e := range f.library.watchlist {
			if e.ProfileID == viewer.ProfileID && e.MediaItemID == item {
				out[key] = true
			}
		}
	}
	return out, nil
}

func (f *fakeWatchlistTitles) WatchlistItemTitle(_ context.Context, itemID string) (string, []int, error) {
	k, ok := f.itemTitles[itemID]
	if !ok {
		return "", nil, nil
	}
	return k.MediaType, []int{k.TMDBID}, nil
}

func (f *fakeWatchlistTitles) ListWatchlistTitlesPage(_ context.Context, viewer handlers.PersonalListViewer, after *watchlist.PageKey, limit int) ([]watchlist.Entry, error) {
	f.viewers = append(f.viewers, viewer)
	out := []watchlist.Entry{}
	for _, e := range f.entries {
		if after != nil {
			k := e.PageKey()
			if k.AddedAt.After(after.AddedAt) || (k.AddedAt.Equal(after.AddedAt) && k.TitleID >= after.TitleID) {
				continue
			}
		}
		if len(out) == limit {
			break
		}
		out = append(out, e)
	}
	return out, nil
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

func (f *fakeWatchlistTitles) ObserveWatchlistTitle(_ context.Context, _ handlers.PersonalListViewer, title watchlist.TitleIDs) (*watchlist.Observation, bool, error) {
	known := f.known[title.TitleKey]
	if known == nil {
		return nil, false, nil
	}
	return &watchlist.Observation{Title: *known, EntryVersion: "1"}, false, nil
}

func (f *fakeWatchlistTitles) ListsItemWithoutTMDBID(context.Context, handlers.PersonalListViewer, string) (bool, error) {
	return false, nil
}

func (f *fakeWatchlistTitles) WatchlistTitleChanged(context.Context, handlers.PersonalListViewer, *watchlist.Observation) (bool, error) {
	return false, nil
}

func (f *fakeWatchlistTitles) RemoveWatchlistTitle(_ context.Context, viewer handlers.PersonalListViewer, mediaType string, tmdbID int, observed *watchlist.Observation) error {
	if observed == nil {
		return nil
	}
	f.viewers = append(f.viewers, viewer)
	key := watchlist.TitleKey{MediaType: mediaType, TMDBID: tmdbID}
	f.removed = append(f.removed, key)
	delete(f.onList, key)
	return nil
}

func (f *fakeWatchlistTitles) WatchlistTitleOff(_ context.Context, _ handlers.PersonalListViewer, snap watchlist.Snapshot) (bool, error) {
	key := watchlist.TitleKey{MediaType: snap.MediaType, TMDBID: snap.TMDBID}
	if f.readdedConcurrently {
		return false, nil
	}
	return !f.onList[key], nil
}

func (f *fakeWatchlistTitles) WatchlistMembership(_ context.Context, viewer handlers.PersonalListViewer, keys []watchlist.TitleKey, itemIDs []string) (map[watchlist.TitleKey]bool, map[string]bool, error) {
	on := map[watchlist.TitleKey]bool{}
	for _, k := range keys {
		if f.known[k] != nil || f.onList[k] {
			on[k] = true
		}
	}
	onItems := map[string]bool{}
	if f.library != nil {
		for _, e := range f.library.watchlist {
			if e.ProfileID == viewer.ProfileID && slices.Contains(itemIDs, e.MediaItemID) {
				onItems[e.MediaItemID] = true
			}
		}
	}
	return on, onItems, nil
}

// fakeWatchlistRequests is a WatchlistRequestService with a fixed ceiling
// and TMDB catalog.
type fakeWatchlistRequests struct {
	disabled bool
	ceiling  string
	details  map[int]*tmdb.MediaDetail
	// externalIDsErr fails the external ID read.
	externalIDsErr error

	// available holds the TMDB IDs the library has in a version the
	// viewer may play.
	available map[int]bool
	// openRequest holds the TMDB IDs someone else has an open request for.
	openRequest map[int]bool

	requested   []mediarequests.WatchlistTitle
	withdrawn   []int
	withdrawErr map[int]error
	// open holds the TMDB IDs with an open watchlist request, which a
	// withdrawal closes. requestAfterWithdraw opens one after the first
	// withdrawal, as an add running alongside a delete would.
	itemTitles           map[string]watchlist.TitleKey
	open                 map[int]bool
	requestAfterWithdraw int
}

func (f *fakeWatchlistRequests) WatchlistCeiling(context.Context, mediarequests.Viewer) (string, error) {
	if f.disabled {
		return "", mediarequests.ErrRequestsDisabled
	}
	return f.ceiling, nil
}

func (f *fakeWatchlistRequests) WatchlistTitleDetail(_ context.Context, _ mediarequests.Viewer, _ mediarequests.MediaType, tmdbID int) (*tmdb.MediaDetail, error) {
	// As the service does: above the ceiling reads as not found.
	if d := f.details[tmdbID]; d != nil && (f.ceiling == "" || access.RatingAllowed(d.USCertification, f.ceiling)) {
		return d, nil
	}
	return nil, mediarequests.ErrNotFound
}

func (f *fakeWatchlistRequests) TitleExternalIDs(_ context.Context, _ mediarequests.MediaType, tmdbID int) (string, int, error) {
	if d := f.details[tmdbID]; d != nil && f.externalIDsErr == nil {
		return d.IMDbID, d.TVDBID, nil
	}
	return "", 0, f.externalIDsErr
}

func (f *fakeWatchlistRequests) RequestFromWatchlist(_ context.Context, _ mediarequests.Viewer, title mediarequests.WatchlistTitle) (mediarequests.RequestState, error) {
	f.requested = append(f.requested, title)
	return mediarequests.RequestState{Status: mediarequests.StatusPending, RequestedByViewer: true}, nil
}

func (f *fakeWatchlistRequests) WithdrawWatchlistRequests(ctx context.Context, viewer mediarequests.Viewer, mediaType mediarequests.MediaType, ids []int, stillListed func() (bool, error)) error {
	if stillListed != nil {
		if listed, err := stillListed(); err != nil || listed {
			return err
		}
	}
	for _, id := range ids {
		if err := f.withdraw(id); err != nil {
			return err
		}
	}
	return nil
}

func (f *fakeWatchlistRequests) withdraw(tmdbID int) error {
	f.withdrawn = append(f.withdrawn, tmdbID)
	delete(f.open, tmdbID)
	if f.requestAfterWithdraw == tmdbID {
		f.requestAfterWithdraw = 0
		f.open[tmdbID] = true
	}
	return f.withdrawErr[tmdbID]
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

func watchlistTitleEntry(id int64, tmdbID int, cert string, added time.Time) watchlist.Entry {
	return watchlist.Entry{
		Title:   watchlist.Title{ID: id, MediaType: "movie", TMDBID: tmdbID, Title: "Title " + strings.Repeat("x", int(id)), Certification: cert, State: watchlist.TitleActive},
		AddedAt: added,
	}
}

func watchlistTitlesDeps(titles *fakeWatchlistTitles, reqs *fakeWatchlistRequests) Dependencies {
	deps := favoritesDeps(&fakePersonalLists{watchlist: watchlistRows()})
	deps.WatchlistTitles = titles
	reqs.itemTitles = titles.itemTitles
	deps.WatchlistRequests = reqs
	return deps
}

// A cursor is bound to its operation and to the acting account and profile.
func TestListWatchlistTitlesCursorScope(t *testing.T) {
	base := fixedTime()
	titles := &fakeWatchlistTitles{entries: []watchlist.Entry{
		watchlistTitleEntry(2, 102, "PG", base.Add(time.Hour)),
		watchlistTitleEntry(1, 101, "PG", base),
	}}
	h := newTestHandler(t, watchlistTitlesDeps(titles, &fakeWatchlistRequests{}))
	rec := do(t, h, http.MethodGet, "/api/v2/watchlist/titles?limit=1", "", viewerHeaders())
	var page WatchlistTitleCollection
	decodeBody(t, rec.Body, &page)
	if page.Page.NextCursor == "" {
		t.Fatalf("no cursor: %s", rec.Body.String())
	}
	// Another account on the same profile id.
	other := with(bearer(adminToken), "X-Profile-Id", "p-owner")
	requireProblem(t, do(t, h, http.MethodGet, "/api/v2/watchlist/titles?cursor="+page.Page.NextCursor, "", other), TypeInvalidCursor)

	rec = do(t, h, http.MethodGet, "/api/v2/watchlist?limit=1", "", viewerHeaders())
	foreign := decodeCards(t, rec.Body.String()).Page.NextCursor
	if foreign == "" {
		t.Fatalf("no library watchlist cursor: %s", rec.Body.String())
	}
	requireProblem(t, do(t, h, http.MethodGet, "/api/v2/watchlist/titles?cursor="+foreign, "", viewerHeaders()), TypeInvalidCursor)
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

// A delete whose title an overlapping add already put back keeps the re-add's
// request: the second withdrawal runs only while the title is still off the
// watchlist.
func TestDeleteWatchlistTitleKeepsRequestOfConcurrentReadd(t *testing.T) {
	titles := &fakeWatchlistTitles{readdedConcurrently: true, known: map[watchlist.TitleKey]*watchlist.Title{
		{MediaType: "movie", TMDBID: 949}: {ID: 1, MediaType: "movie", TMDBID: 949, Title: "Heat"},
	}}
	reqs := &fakeWatchlistRequests{}
	h := newTestHandler(t, watchlistTitlesDeps(titles, reqs))
	rec := do(t, h, http.MethodDelete, "/api/v2/watchlist/titles/movie/949", "", viewerHeaders())
	if rec.Code != http.StatusNoContent {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	if !slices.Equal(reqs.withdrawn, []int{949}) {
		t.Fatalf("withdrawn = %v, want only the withdrawal before the removal", reqs.withdrawn)
	}
}

// A title the viewer can open in the library is requested from the watchlist
// only when no version there is within their playback quality limit, as a
// movie held only in 4K is for a viewer limited to Standard.
func TestAddWatchlistTitleInLibraryRequestsOnlyWhenNotAvailableToTheViewer(t *testing.T) {
	heat := map[int]*tmdb.MediaDetail{949: {MediaType: "movie", ID: 949, Title: "Heat", Year: 1995}}
	for _, tc := range []struct {
		name      string
		available bool
		open      bool
		// itemTMDB is the TMDB ID the library item carries, 949 when unset.
		itemTMDB  int
		itemAvail bool
		itemOpen  bool
		want      int
	}{
		{name: "available to the viewer", available: true, want: 0},
		{name: "available to the viewer with another's open request", available: true, open: true, want: 0},
		{name: "held only above the viewer's limit", want: 1},
		// TMDB moved the title to 949 while the library copy still carries
		// its former ID: the copy the viewer may play is found by the item.
		{name: "library copy under a former TMDB ID the viewer may play", itemTMDB: 100, itemAvail: true, want: 0},
		{name: "library copy under a former TMDB ID held above the limit", itemTMDB: 100, want: 1},
		{name: "library copy under a former TMDB ID with an open request", itemTMDB: 100, itemOpen: true, want: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			itemTMDB := tc.itemTMDB
			if itemTMDB == 0 {
				itemTMDB = 949
			}
			titles := &fakeWatchlistTitles{itemID: "item-heat", itemTitles: map[string]watchlist.TitleKey{"item-heat": {MediaType: "movie", TMDBID: itemTMDB}}}
			reqs := &fakeWatchlistRequests{details: heat, available: map[int]bool{949: tc.available, 100: tc.itemAvail}, openRequest: map[int]bool{949: tc.open, 100: tc.itemOpen}}
			h := newTestHandler(t, watchlistTitlesDeps(titles, reqs))
			rec := do(t, h, http.MethodPut, "/api/v2/watchlist/titles/movie/949", "", viewerHeaders())
			if rec.Code != http.StatusOK {
				t.Fatalf("%d %s", rec.Code, rec.Body.String())
			}
			if len(reqs.requested) != tc.want || len(reqs.withdrawn) != 0 {
				t.Fatalf("requested = %v withdrawn = %v; want %d requests and none withdrawn", reqs.requested, reqs.withdrawn, tc.want)
			}
		})
	}
}

// Removing a library item from the watchlist withdraws the request the
// watchlist made for its title, as removing the title does: a title held only
// above the viewer's playback quality limit sits on the library watchlist
// with a request. Removing an item that is not there changes nothing.
func TestDeleteWatchlistItemWithdrawsItsWatchlistRequest(t *testing.T) {
	titles := &fakeWatchlistTitles{itemTitles: map[string]watchlist.TitleKey{
		"series:c":     {MediaType: "series", TMDBID: 949},
		"series:other": {MediaType: "series", TMDBID: 950},
	}}
	reqs := &fakeWatchlistRequests{}
	lists := &fakePersonalLists{watchlist: watchlistRows()}
	titles.library = lists
	deps := watchlistTitlesDeps(titles, reqs)
	deps.PersonalLists = lists
	h := newTestHandler(t, deps)

	// An add running alongside requests after the first withdrawal; the
	// delete still leaves no request behind.
	reqs.open = map[int]bool{949: true}
	reqs.requestAfterWithdraw = 949
	if rec := do(t, h, http.MethodDelete, "/api/v2/watchlist/series:c", "", viewerHeaders()); rec.Code != http.StatusNoContent {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	if reqs.open[949] {
		t.Fatalf("the watchlist request for 949 is still open (withdrawn = %v)", reqs.withdrawn)
	}
	if slices.ContainsFunc(lists.watchlist, func(e userstore.WatchlistEntry) bool { return e.MediaItemID == "series:c" && e.ProfileID == "p-owner" }) {
		t.Fatal("series:c is still on the watchlist")
	}

	// Not on the watchlist: no request or follow is touched.
	reqs.withdrawn = nil
	for _, item := range []string{"series:other", "series:c"} {
		if rec := do(t, h, http.MethodDelete, "/api/v2/watchlist/"+item, "", viewerHeaders()); rec.Code != http.StatusNoContent {
			t.Fatalf("%s: %d %s", item, rec.Code, rec.Body.String())
		}
	}
	if len(reqs.withdrawn) != 0 {
		t.Fatalf("withdrawn = %v, want none for items not on the watchlist", reqs.withdrawn)
	}

	// The delete has observed absence when another add finishes. It must
	// leave the new entry and its pending request together.
	lists.afterAbsent = func() {
		lists.afterAbsent = nil
		lists.watchlist = watchlistRows()
		reqs.open[949] = true
	}
	if rec := do(t, h, http.MethodDelete, "/api/v2/watchlist/series:c", "", viewerHeaders()); rec.Code != http.StatusNoContent {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	if !reqs.open[949] || !slices.ContainsFunc(lists.watchlist, func(e userstore.WatchlistEntry) bool { return e.MediaItemID == "series:c" && e.ProfileID == "p-owner" }) {
		t.Fatal("delete of an absent item interfered with a later add")
	}
}

// A session another app's key opened spends none of the person's request
// allowance: it adds a library title held only above the viewer's limit
// without requesting it, and removes one without withdrawing its request.
func TestLibraryWatchlistItemForAnotherAppTouchesNoRequest(t *testing.T) {
	for _, tc := range []struct {
		token                         string
		wantRequests, wantWithdrawals int
	}{{grantedAppToken, 0, 0}, {memberToken, 1, 1}} {
		t.Run(tc.token, func(t *testing.T) {
			lists := &fakePersonalLists{watchlist: watchlistRows()}
			titles := &fakeWatchlistTitles{itemID: "series:c", library: lists,
				itemTitles: map[string]watchlist.TitleKey{"series:c": {MediaType: "movie", TMDBID: 949}}}
			reqs := &fakeWatchlistRequests{details: map[int]*tmdb.MediaDetail{949: {MediaType: "movie", ID: 949, Title: "Heat", Year: 1995}}}
			deps := watchlistTitlesDeps(titles, reqs)
			deps.PersonalLists = lists
			h := newTestHandler(t, deps)
			headers := with(bearer(tc.token), "X-Profile-Id", "p-owner")
			if rec := do(t, h, http.MethodPut, "/api/v2/watchlist/titles/movie/949", "", headers); rec.Code != http.StatusOK {
				t.Fatalf("add: %d %s", rec.Code, rec.Body.String())
			}
			if len(reqs.requested) != tc.wantRequests {
				t.Fatalf("requested %v, want %d", reqs.requested, tc.wantRequests)
			}
			reqs.open = map[int]bool{949: true}
			if rec := do(t, h, http.MethodDelete, "/api/v2/watchlist/series:c", "", headers); rec.Code != http.StatusNoContent {
				t.Fatalf("delete: %d %s", rec.Code, rec.Body.String())
			}
			if len(reqs.withdrawn) != tc.wantWithdrawals {
				t.Fatalf("withdrew %v, want %d", reqs.withdrawn, tc.wantWithdrawals)
			}
		})
	}
}

// An API key limited to watch:write edits the watchlist but touches no media
// request; that takes the requests scope.
func TestScopedKeyRemovesALibraryItemWithoutItsRequest(t *testing.T) {
	for _, tc := range []struct {
		name            string
		scopes          []string
		wantWithdrawals int
	}{
		{"watch:write", []string{auth.ScopeWatchWrite}, 0},
		{"watch:write and requests", []string{auth.ScopeWatchWrite, auth.ScopeRequests}, 1},
		{"unscoped", nil, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lists := &fakePersonalLists{watchlist: watchlistRows()}
			titles := &fakeWatchlistTitles{library: lists, itemTitles: map[string]watchlist.TitleKey{"series:c": {MediaType: "series", TMDBID: 949}}}
			reqs := &fakeWatchlistRequests{open: map[int]bool{949: true}}
			deps := watchlistTitlesDeps(titles, reqs)
			deps.PersonalLists = lists
			deps.Auth = apimw.NewAuthMiddleware(fakeTokens{}, fakeSessions{},
				fakeAPIKeys{keys: map[string]*models.APIKey{"sa_key": {ID: 1, UserID: 1, Scopes: tc.scopes}}},
				fakeUsers{users: map[int]*models.User{1: {ID: 1, Role: "user", Enabled: true}}})
			h := newTestHandler(t, deps)
			rec := do(t, h, http.MethodDelete, "/api/v2/watchlist/series:c", "", with(bearer("sa_key"), "X-Profile-Id", "p-owner"))
			if rec.Code != http.StatusNoContent {
				t.Fatalf("%d %s", rec.Code, rec.Body.String())
			}
			if slices.ContainsFunc(lists.watchlist, func(e userstore.WatchlistEntry) bool { return e.MediaItemID == "series:c" && e.ProfileID == "p-owner" }) {
				t.Fatal("series:c is still on the watchlist")
			}
			if len(reqs.withdrawn) != tc.wantWithdrawals {
				t.Fatalf("withdrew %v, want %d", reqs.withdrawn, tc.wantWithdrawals)
			}
		})
	}
}

// A result held only above the viewer's playback quality limit carries no
// catalog item, yet reads as on the watchlist when its title's library item
// is there.
func TestRequestResultWithoutCatalogItemReadsItsLibraryWatchlistEntry(t *testing.T) {
	lists := &fakePersonalLists{watchlist: []userstore.WatchlistEntry{{ProfileID: "p-owner", MediaItemID: "movie:heat", AddedAt: "2026-01-02T03:04:05Z"}}}
	deps := requestDeps(fixtureRequests())
	deps.PersonalLists = lists
	deps.WatchlistTitles = &fakeWatchlistTitles{
		itemTitles: map[string]watchlist.TitleKey{"movie:heat": {MediaType: "movie", TMDBID: 949}},
		library:    lists,
	}
	for _, tc := range []struct {
		name    string
		quality string
		want    bool
	}{
		// Only a limited viewer can have such a result, so only they look.
		{"viewer limited to Standard", "1080p", true},
		{"viewer without a limit", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			deps.ViewerAccess = apimw.NewViewerAccessMiddleware(qualityResolver{quality: tc.quality})
			h := newTestHandler(t, deps)
			rec := do(t, h, http.MethodGet, "/api/v2/requests/search?q=heat", "", viewerHeaders())
			if rec.Code != http.StatusOK {
				t.Fatalf("%d %s", rec.Code, rec.Body.String())
			}
			var page struct {
				Results []struct {
					TMDBID      int  `json:"tmdb_id"`
					InWatchlist bool `json:"in_watchlist"`
				} `json:"results"`
			}
			decodeBody(t, rec.Body, &page)
			if len(page.Results) != 1 || page.Results[0].InWatchlist != tc.want {
				t.Fatalf("results = %+v, want in_watchlist %v", page.Results, tc.want)
			}
		})
	}
}

// qualityResolver gives every viewer the same playback quality limit.
type qualityResolver struct{ quality string }

func (r qualityResolver) Resolve(ctx context.Context, in access.ResolveInput) (access.Scope, error) {
	scope, err := fakeResolver{}.Resolve(ctx, in)
	scope.MaxPlaybackQuality = r.quality
	return scope, err
}

func (f *fakeWatchlistRequests) WithdrawLibraryWatchlistRequests(ctx context.Context, viewer mediarequests.Viewer, itemID string, stillListed func() (bool, error)) error {
	key := f.itemTitles[itemID]
	open := f.open[key.TMDBID]
	if stillListed != nil {
		if on, err := stillListed(); err != nil || on {
			return err
		}
	}
	if !open {
		return nil
	}
	return f.withdraw(key.TMDBID)
}

// TestWatchlistTitleForAnotherAppMakesNoRequest: a session another app's key
// opened may keep the profile's watchlist, but a request made in the
// person's name spends their allowance, so its add writes the entry and
// makes or follows no request, and its delete removes the entry and
// withdraws none. The person's own session still requests and withdraws.
// Catches the request step running again for such a session.
func TestWatchlistTitleForAnotherAppMakesNoRequest(t *testing.T) {
	for _, tc := range []struct {
		token                         string
		wantRequests, wantWithdrawals int
	}{{grantedAppToken, 0, 0}, {memberToken, 1, 1}} {
		t.Run(tc.token, func(t *testing.T) {
			titles := &fakeWatchlistTitles{}
			reqs := &fakeWatchlistRequests{details: map[int]*tmdb.MediaDetail{949: {MediaType: "movie", ID: 949, Title: "Heat", Year: 1995}}}
			h := newTestHandler(t, watchlistTitlesDeps(titles, reqs))
			headers := with(bearer(tc.token), "X-Profile-Id", "p-owner")
			if rec := do(t, h, http.MethodPut, "/api/v2/watchlist/titles/movie/949", "", headers); rec.Code != http.StatusOK {
				t.Fatalf("add: %d %s", rec.Code, rec.Body.String())
			}
			if len(titles.added) != 1 || len(reqs.requested) != tc.wantRequests {
				t.Fatalf("added %d entries, requested %v", len(titles.added), reqs.requested)
			}
			if rec := do(t, h, http.MethodDelete, "/api/v2/watchlist/titles/movie/949", "", headers); rec.Code != http.StatusNoContent {
				t.Fatalf("delete: %d %s", rec.Code, rec.Body.String())
			}
			if len(titles.removed) != 1 || (tc.wantWithdrawals == 0 && len(reqs.withdrawn) != 0) || len(reqs.withdrawn) < tc.wantWithdrawals {
				t.Fatalf("removed %d entries, withdrew %v", len(titles.removed), reqs.withdrawn)
			}
		})
	}
}

// The lookup misses, then an add commits before the delete reaches storage.
func TestGrantedAppDeleteKeepsNewWatchlistTitle(t *testing.T) {
	key := watchlist.TitleKey{MediaType: "movie", TMDBID: 949}
	titles := &fakeWatchlistTitles{onList: map[watchlist.TitleKey]bool{key: true}}
	h := newTestHandler(t, watchlistTitlesDeps(titles, &fakeWatchlistRequests{}))
	headers := with(bearer(grantedAppToken), "X-Profile-Id", "p-owner")
	rec := do(t, h, http.MethodDelete, "/api/v2/watchlist/titles/movie/949", "", headers)
	if rec.Code != http.StatusNoContent || !titles.onList[key] {
		t.Fatalf("delete status %d, entry retained %v", rec.Code, titles.onList[key])
	}
}
