package apiv2

import (
	"cmp"
	"context"
	"encoding/json"
	"slices"
	"testing"
	"time"

	mediarequests "github.com/Silo-Server/silo-server/internal/requests"
)

// An older web tab indexes the badge styles by state and cannot render
// a new value. Only clients that understand the extra field should change.
func TestRemovedRequestPreservesLegacyState(t *testing.T) {
	req := &mediarequests.Request{
		Status: mediarequests.StatusCompleted, Outcome: mediarequests.OutcomeActive, WasAvailable: true,
		CreatedAt: fixedTime(), UpdatedAt: fixedTime(),
	}
	data, err := json.Marshal(mediaRequestOf(req, mediarequests.Viewer{}))
	if err != nil {
		t.Fatal(err)
	}
	var record struct {
		State        string `json:"state"`
		WasAvailable bool   `json:"was_available"`
	}
	if err := json.Unmarshal(data, &record); err != nil {
		t.Fatal(err)
	}
	if record.State != "processing" || !record.WasAvailable {
		t.Fatalf("removed request: got %+v, want legacy processing with fulfillment history", record)
	}
}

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

// fixtureMediaRequest is an approved movie request with one queued target.
// The target names its download server and routing rule, which only an
// admin sees.
func fixtureMediaRequest(id string, tmdbID int) *mediarequests.Request {
	year := 1995
	approved := fixedTime()
	return &mediarequests.Request{
		ID: id, Provider: "tmdb", MediaType: mediarequests.MediaTypeMovie, TMDBID: tmdbID, Title: "Heat", Year: &year,
		Status: mediarequests.StatusApproved, Outcome: mediarequests.OutcomeActive, RequestedByUserID: 1, RequestedByProfileID: "p-owner",
		IntegrationKind: "radarr", Targets: []mediarequests.Target{{
			ID: 42, RequestID: id, IntegrationID: "integration-1", IntegrationKind: "radarr", InstanceName: "Radarr",
			Quality: mediarequests.Quality1080p, ExternalID: "7", ExternalStatus: "queued", Status: mediarequests.StatusQueued,
			RouteName: "Movies", CreatedAt: fixedTime(), UpdatedAt: fixedTime(),
		}},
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
	req.Title, req.Status, req.Targets, req.ApprovedAt = input.Title, mediarequests.StatusPending, nil, nil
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
	out = out[filter.Offset:]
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
	panic("unused")
}

func (f *fakeRequests) Unfollow(_ context.Context, viewer mediarequests.Viewer, target mediarequests.FollowTarget) error {
	panic("unused")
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
	// r-1 is downloading, so the fixtures show a request with download
	// progress next to ones without.
	downloading := fixtureMediaRequest("r-1", 949)
	downloading.Status = mediarequests.StatusDownloading
	downloading.Targets[0].Status = mediarequests.StatusDownloading
	downloading.Targets[0].Download = fixtureDownload()
	return &fakeRequests{requests: []*mediarequests.Request{downloading, pending, other}}
}

// fixtureDownload is a 4 GiB download 43% of the way.
func fixtureDownload() *mediarequests.DownloadProgress {
	eta := fixedTime().Add(12 * time.Minute)
	return &mediarequests.DownloadProgress{
		Phase: mediarequests.DownloadPhaseDownloading, BytesTotal: 4294967296, BytesLeft: 2448131358,
		EstimatedCompletion: &eta, Downloads: 1, UpdatedAt: fixedTime(),
	}
}

var requestOwner = with(bearer(memberToken), "X-Profile-Id", "p-owner")

// withSubmissionErrors adds the rest of the admin details: the errors a failed
// submission leaves, which name a server and a routing rule, and the request's
// own server fields.
func withSubmissionErrors(r *mediarequests.Request) {
	r.ExternalID, r.ExternalStatus = "3", "5"
	r.LastError = `route "Movies" sends to "Radarr", which is disabled`
	for i := range r.Targets {
		r.Targets[i].LastError = `Post "http://radarr.lan:7878/api/v3/movie": connection refused`
	}
}
