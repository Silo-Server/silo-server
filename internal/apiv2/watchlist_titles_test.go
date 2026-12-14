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
	"github.com/Silo-Server/silo-server/internal/metadata/tmdb"
	mediarequests "github.com/Silo-Server/silo-server/internal/requests"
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
	if f.itemID == "" && !f.removedConcurrently {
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

func (f *fakeWatchlistTitles) ObserveWatchlistTitle(_ context.Context, _ handlers.PersonalListViewer, mediaType string, tmdbID int) (*watchlist.Observation, error) {
	known := f.known[watchlist.TitleKey{MediaType: mediaType, TMDBID: tmdbID}]
	if known == nil {
		return nil, nil
	}
	return &watchlist.Observation{Title: *known, EntryVersion: "1"}, nil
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

func (f *fakeWatchlistTitles) WatchlistMembership(_ context.Context, _ handlers.PersonalListViewer, keys []watchlist.TitleKey, _ []string) (map[watchlist.TitleKey]bool, map[string]bool, error) {
	on := map[watchlist.TitleKey]bool{}
	for _, k := range keys {
		if f.known[k] != nil || f.onList[k] {
			on[k] = true
		}
	}
	return on, map[string]bool{}, nil
}

// fakeWatchlistRequests is a WatchlistRequestService with a fixed ceiling
// and TMDB catalog.
type fakeWatchlistRequests struct {
	disabled bool
	ceiling  string
	details  map[int]*tmdb.MediaDetail

	requested   []mediarequests.WatchlistTitle
	withdrawn   []int
	withdrawErr map[int]error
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

func (f *fakeWatchlistRequests) RequestFromWatchlist(_ context.Context, _ mediarequests.Viewer, title mediarequests.WatchlistTitle) (mediarequests.RequestState, error) {
	f.requested = append(f.requested, title)
	return mediarequests.RequestState{Status: mediarequests.StatusPending, RequestedByViewer: true}, nil
}

func (f *fakeWatchlistRequests) WithdrawWatchlistRequest(_ context.Context, _ mediarequests.Viewer, _ mediarequests.MediaType, tmdbID int) error {
	f.withdrawn = append(f.withdrawn, tmdbID)
	return f.withdrawErr[tmdbID]
}

func (f *fakeWatchlistRequests) WatchlistRequestStates(_ context.Context, _ mediarequests.Viewer, titles []mediarequests.WatchlistTitle) (map[mediarequests.WatchlistKey]mediarequests.RequestState, error) {
	out := map[mediarequests.WatchlistKey]mediarequests.RequestState{}
	for _, t := range titles {
		out[mediarequests.WatchlistKey{MediaType: t.MediaType, TMDBID: t.TMDBID}] = mediarequests.RequestState{Requestable: true}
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
