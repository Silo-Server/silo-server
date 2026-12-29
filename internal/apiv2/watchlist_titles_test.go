package apiv2

import (
	"context"
	"net/http"
	"slices"
	"testing"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/metadata/tmdb"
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
	panic("unused")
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
