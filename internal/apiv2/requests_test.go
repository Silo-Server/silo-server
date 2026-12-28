package apiv2

import (
	"cmp"
	"context"
	"net/http"
	"slices"
	"testing"

	mediarequests "github.com/Silo-Server/silo-server/internal/requests"
)

// fakeRequests is a MediaRequestService over a fixed request list and
// canned provider answers; it records the last call it saw.
type fakeRequests struct {
	requests []*mediarequests.Request
	err      error

	lastViewer mediarequests.Viewer
	lastFilter mediarequests.ListFilter
	lastCreate mediarequests.CreateRequestInput
	lastCall   string
	lastArgs   []any
}

func fixtureMediaRequest(id string, tmdbID int) *mediarequests.Request {
	year := 1995
	approved := fixedTime()
	return &mediarequests.Request{
		ID: id, Provider: "tmdb", MediaType: mediarequests.MediaTypeMovie, TMDBID: tmdbID, Title: "Heat", Year: &year,
		Status: mediarequests.StatusApproved, Outcome: mediarequests.OutcomeActive, RequestedByUserID: 1, RequestedByProfileID: "p-owner",
		CreatedAt: fixedTime(), UpdatedAt: fixedTime(), ApprovedAt: &approved,
	}
}

func (f *fakeRequests) record(viewer mediarequests.Viewer, call string, args ...any) error {
	f.lastViewer, f.lastCall, f.lastArgs = viewer, call, args
	return f.err
}

func (f *fakeRequests) Search(_ context.Context, viewer mediarequests.Viewer, query string, mediaType mediarequests.MediaType, page int) (*mediarequests.MediaPage, error) {
	panic("unused")
}

func (f *fakeRequests) DiscoverRow(_ context.Context, viewer mediarequests.Viewer, rowID string, page int) (*mediarequests.DiscoverySection, error) {
	panic("unused")
}

func (f *fakeRequests) DiscoverRows(_ context.Context, viewer mediarequests.Viewer) (*mediarequests.DiscoverLayoutPage, error) {
	panic("unused")
}

func (f *fakeRequests) GetDetail(_ context.Context, viewer mediarequests.Viewer, mediaType mediarequests.MediaType, tmdbID int) (*mediarequests.MediaDetail, error) {
	panic("unused")
}

func (f *fakeRequests) CreateRequest(_ context.Context, viewer mediarequests.Viewer, input mediarequests.CreateRequestInput) (*mediarequests.Request, error) {
	f.lastCreate = input
	if err := f.record(viewer, "create"); err != nil {
		return nil, err
	}
	req := fixtureMediaRequest("r-new", input.TMDBID)
	req.Title, req.Status, req.ApprovedAt = input.Title, mediarequests.StatusPending, nil
	return req, nil
}

func (f *fakeRequests) ListMine(_ context.Context, viewer mediarequests.Viewer, filter mediarequests.ListFilter) ([]*mediarequests.Request, error) {
	f.lastFilter = filter
	if err := f.record(viewer, "listMine"); err != nil {
		return nil, err
	}
	var out []*mediarequests.Request
	for _, r := range f.requests {
		if r.RequestedByUserID != viewer.UserID {
			continue
		}
		out = append(out, r)
	}
	slices.SortFunc(out, func(a, b *mediarequests.Request) int {
		if c := b.CreatedAt.Compare(a.CreatedAt); c != 0 {
			return c
		}
		return cmp.Compare(b.ID, a.ID)
	})
	return out, nil
}

func (f *fakeRequests) GetRequest(_ context.Context, viewer mediarequests.Viewer, id string) (*mediarequests.Request, error) {
	panic("unused")
}

func (f *fakeRequests) ListStudios(_ context.Context, viewer mediarequests.Viewer) ([]mediarequests.DiscoverBrandCard, error) {
	panic("unused")
}

func (f *fakeRequests) ListNetworks(_ context.Context, viewer mediarequests.Viewer) ([]mediarequests.DiscoverBrandCard, error) {
	panic("unused")
}

func (f *fakeRequests) ListGenres(_ context.Context, viewer mediarequests.Viewer) ([]mediarequests.DiscoverBrandCard, error) {
	panic("unused")
}

func (f *fakeRequests) BrowseStudio(_ context.Context, viewer mediarequests.Viewer, slug, sort string, page int) (*mediarequests.DiscoverBrowseResponse, error) {
	panic("unused")
}

func (f *fakeRequests) BrowseNetwork(_ context.Context, viewer mediarequests.Viewer, slug, sort string, page int) (*mediarequests.DiscoverBrowseResponse, error) {
	panic("unused")
}

func (f *fakeRequests) BrowseGenre(_ context.Context, viewer mediarequests.Viewer, slug string, mediaType mediarequests.MediaType, sort string, page int) (*mediarequests.DiscoverBrowseResponse, error) {
	panic("unused")
}

func (f *fakeRequests) Follow(_ context.Context, viewer mediarequests.Viewer, target mediarequests.FollowTarget) (mediarequests.RequestState, error) {
	return mediarequests.RequestState{Following: true}, f.record(viewer, http.MethodPut, target)
}

func (f *fakeRequests) Unfollow(_ context.Context, viewer mediarequests.Viewer, target mediarequests.FollowTarget) error {
	return f.record(viewer, http.MethodDelete, target)
}

// SeasonRequestState offers season 1 and reports season 2 as requested by
// someone else, not yet followed by the viewer.
func (f *fakeRequests) SeasonRequestState(_ context.Context, _ mediarequests.Viewer, title mediarequests.SeasonRequestTitle) (mediarequests.SeasonRequestState, error) {
	switch title.Season {
	case 1:
		return mediarequests.SeasonRequestState{State: mediarequests.SeasonRequestRequestable, Request: &mediarequests.CreateRequestInput{
			MediaType: mediarequests.MediaTypeSeries, TMDBID: title.TMDBID, TVDBID: title.TVDBID, IMDbID: title.IMDbID, Title: title.Title, Year: title.Year, Seasons: []int{title.Season},
		}}, nil
	case 2:
		return mediarequests.SeasonRequestState{State: mediarequests.SeasonRequestRequested, TMDBID: title.TMDBID}, nil
	}
	return mediarequests.SeasonRequestState{State: mediarequests.SeasonRequestNone}, nil
}

func requestDeps(svc *fakeRequests) Dependencies {
	deps := pilotDeps(nil, nil)
	if svc != nil {
		deps.Requests = svc
	}
	return deps
}

func fixtureRequests() *fakeRequests {
	other := fixtureMediaRequest("r-3", 951)
	other.RequestedByUserID, other.RequestedByProfileID = 2, "p-primary"
	pending := fixtureMediaRequest("r-2", 950)
	pending.Status = mediarequests.StatusPending
	return &fakeRequests{requests: []*mediarequests.Request{fixtureMediaRequest("r-1", 949), pending, other}}
}

var requestOwner = with(bearer(memberToken), "X-Profile-Id", "p-owner")

func TestCreateRequestOverQuota(t *testing.T) {
	requests := fixtureRequests()
	requests.err = mediarequests.ErrQuotaExceeded
	h := NewHandler(requestDeps(requests))
	rec := do(t, h, http.MethodPost, Prefix+"/requests", `{"media_type":"movie","tmdb_id":12345,"title":"Example"}`, requestOwner)
	requireProblem(t, rec, TypeRateLimited)
	if rec.Header().Get("Retry-After") == "" {
		t.Error("missing Retry-After")
	}
}

// A season card follows the request covering its season, never a different
// season or the series that replaced the one on the card.
func TestFollowFromSeasonCard(t *testing.T) {
	deps := fixtureDeps()
	requests := fixtureRequests()
	deps.Requests = requests
	h := NewHandler(deps)
	path := Prefix + "/requests/follows/series/900000041?catalog_season_id=series:signal-harbor-S02"
	requireProblem(t, do(t, h, http.MethodPut, path, "", nil), TypeAuthenticationRequired)
	requireProblem(t, do(t, h, http.MethodPut, Prefix+"/requests/follows/series/1?catalog_season_id=series:signal-harbor-S02", "", requestOwner), TypeConflict)
	if requests.lastCall != "" {
		t.Fatal("followed a stale season card")
	}
	for _, method := range []string{http.MethodPut, http.MethodDelete} {
		rec := do(t, h, method, path, "", requestOwner)
		if rec.Code != http.StatusOK && rec.Code != http.StatusNoContent {
			t.Fatalf("%s: %d %s", method, rec.Code, rec.Body)
		}
		if requests.lastCall != method || len(requests.lastArgs) != 1 {
			t.Fatalf("missing %s target", method)
		}
		target := requests.lastArgs[0].(mediarequests.FollowTarget)
		if target.CatalogSeriesID != "series:signal-harbor" || target.Season == nil || *target.Season != 2 {
			t.Fatalf("got %+v", target)
		}
	}
}
