package apiv2

import (
	"cmp"
	"context"
	"encoding/json"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	mediarequests "github.com/Silo-Server/silo-server/internal/requests"
)

// fakeRequests is a MediaRequestService over a fixed request list and
// canned provider answers; it records the last call it saw.
type fakeRequests struct {
	requests []*mediarequests.Request
	err      error
	// detailDownload is the download progress GetDetail reports.
	detailDownload *mediarequests.DownloadProgress

	lastViewer mediarequests.Viewer
	lastFilter mediarequests.ListFilter
	lastCreate mediarequests.CreateRequestInput
	lastFollow mediarequests.FollowTarget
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

func fixtureResult(tmdbID int) mediarequests.MediaResult {
	return mediarequests.MediaResult{
		MediaType: mediarequests.MediaTypeMovie, TMDBID: tmdbID, Title: "Heat", Year: 1995, ReleaseDate: "1995-12-15",
		VoteAverage: 8.2, Availability: mediarequests.AvailabilityMissing,
		Request: mediarequests.RequestState{Requestable: true},
	}
}

func (f *fakeRequests) record(viewer mediarequests.Viewer, call string, args ...any) error {
	f.lastViewer, f.lastCall, f.lastArgs = viewer, call, args
	return f.err
}

func (f *fakeRequests) Search(_ context.Context, viewer mediarequests.Viewer, query string, mediaType mediarequests.MediaType, page int) (*mediarequests.MediaPage, error) {
	if err := f.record(viewer, "search", query, mediaType, page); err != nil {
		return nil, err
	}
	return &mediarequests.MediaPage{Page: page, TotalPages: 3, TotalResults: 41, Results: []mediarequests.MediaResult{fixtureResult(949)}}, nil
}

func (f *fakeRequests) DiscoverRow(_ context.Context, viewer mediarequests.Viewer, rowID string, page int) (*mediarequests.DiscoverySection, error) {
	if err := f.record(viewer, "discover", rowID, page); err != nil {
		return nil, err
	}
	return &mediarequests.DiscoverySection{Key: rowID, Title: "Trending Movies", Page: page, TotalPages: 500, TotalResults: 10000, Results: []mediarequests.MediaResult{fixtureResult(949)}, NextPage: page + 2}, nil
}

func (f *fakeRequests) DiscoverRows(_ context.Context, viewer mediarequests.Viewer) (*mediarequests.DiscoverLayoutPage, error) {
	if err := f.record(viewer, "discoverAll"); err != nil {
		return nil, err
	}
	return &mediarequests.DiscoverLayoutPage{
		Order: []mediarequests.DiscoverRowRef{
			{Key: "trending_movies", Type: "tmdb_chart", Title: "Trending Movies"},
			{Key: "studios", Type: "studios", Title: "Studios"},
		},
		Sections: []mediarequests.DiscoverySection{{Key: "trending_movies", Title: "Trending Movies", Page: 1, TotalPages: 500, TotalResults: 10000, Results: []mediarequests.MediaResult{fixtureResult(949)}}},
	}, nil
}

func (f *fakeRequests) GetDetail(_ context.Context, viewer mediarequests.Viewer, mediaType mediarequests.MediaType, tmdbID int) (*mediarequests.MediaDetail, error) {
	if err := f.record(viewer, "detail", mediaType, tmdbID); err != nil {
		return nil, err
	}
	return &mediarequests.MediaDetail{
		MediaType: mediaType, TMDBID: tmdbID, IMDbID: "tt0113277", Title: "Heat", Year: 1995, Runtime: 170, Genres: []string{"Crime"},
		Cast: []mediarequests.MediaCastMember{{Name: "Al Pacino", Character: "Vincent Hanna"}}, Director: "Michael Mann",
		Recommendations: []mediarequests.MediaResult{fixtureResult(950)}, Availability: mediarequests.AvailabilityAvailable,
		LibraryContentID: "movie:heat-1995", Request: mediarequests.RequestState{Reason: "already_available", Download: f.detailDownload},
	}, nil
}

func (f *fakeRequests) CreateRequest(_ context.Context, viewer mediarequests.Viewer, input mediarequests.CreateRequestInput) (*mediarequests.Request, error) {
	f.lastCreate = input
	if err := f.record(viewer, "create"); err != nil {
		return nil, err
	}
	for _, r := range f.requests {
		if r.TMDBID == input.TMDBID && r.MediaType == input.MediaType {
			return nil, mediarequests.ErrAlreadyRequested
		}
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
		if filter.Status != "" && r.Status != filter.Status {
			continue
		}
		if filter.Before != nil && (r.CreatedAt.After(filter.Before.CreatedAt) || (r.CreatedAt.Equal(filter.Before.CreatedAt) && r.ID >= filter.Before.ID)) {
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
	if filter.Offset >= len(out) {
		return nil, nil
	}
	out = out[filter.Offset:]
	if len(out) > filter.Limit {
		out = out[:filter.Limit]
	}
	return out, nil
}

func (f *fakeRequests) GetRequest(_ context.Context, viewer mediarequests.Viewer, id string) (*mediarequests.Request, error) {
	if err := f.record(viewer, "get", id); err != nil {
		return nil, err
	}
	for _, r := range f.requests {
		if r.ID == id {
			if !viewer.IsAdmin && r.RequestedByUserID != viewer.UserID {
				return nil, mediarequests.ErrForbidden
			}
			return r, nil
		}
	}
	return nil, mediarequests.ErrNotFound
}

func (f *fakeRequests) brands(viewer mediarequests.Viewer, call string) ([]mediarequests.DiscoverBrandCard, error) {
	if err := f.record(viewer, call); err != nil {
		return nil, err
	}
	logo := "https://img.example.test/marvel.png"
	return []mediarequests.DiscoverBrandCard{{TMDBID: 420, Slug: "marvel-studios", DisplayName: "Marvel Studios", LogoURL: &logo, SeriesSupported: true}}, nil
}

func (f *fakeRequests) ListStudios(_ context.Context, viewer mediarequests.Viewer) ([]mediarequests.DiscoverBrandCard, error) {
	return f.brands(viewer, "studios")
}

func (f *fakeRequests) ListNetworks(_ context.Context, viewer mediarequests.Viewer) ([]mediarequests.DiscoverBrandCard, error) {
	return f.brands(viewer, "networks")
}

func (f *fakeRequests) ListGenres(_ context.Context, viewer mediarequests.Viewer) ([]mediarequests.DiscoverBrandCard, error) {
	return f.brands(viewer, "genres")
}

func (f *fakeRequests) browse(viewer mediarequests.Viewer, kind, slug string, mediaType mediarequests.MediaType, sort string, page int) (*mediarequests.DiscoverBrowseResponse, error) {
	if err := f.record(viewer, "browse-"+kind, slug, mediaType, sort, page); err != nil {
		return nil, err
	}
	if slug == "missing" {
		return nil, mediarequests.ErrNotFound
	}
	return &mediarequests.DiscoverBrowseResponse{Kind: kind, Slug: slug, DisplayName: "Marvel Studios", MediaType: mediaType, Sort: sort, Page: page, TotalPages: 20, Results: []mediarequests.MediaResult{fixtureResult(949)}}, nil
}

func (f *fakeRequests) BrowseStudio(_ context.Context, viewer mediarequests.Viewer, slug, sort string, page int) (*mediarequests.DiscoverBrowseResponse, error) {
	return f.browse(viewer, "studio", slug, mediarequests.MediaTypeMovie, sort, page)
}

func (f *fakeRequests) BrowseNetwork(_ context.Context, viewer mediarequests.Viewer, slug, sort string, page int) (*mediarequests.DiscoverBrowseResponse, error) {
	return f.browse(viewer, "network", slug, mediarequests.MediaTypeSeries, sort, page)
}

func (f *fakeRequests) BrowseGenre(_ context.Context, viewer mediarequests.Viewer, slug string, mediaType mediarequests.MediaType, sort string, page int) (*mediarequests.DiscoverBrowseResponse, error) {
	return f.browse(viewer, "genre", slug, mediaType, sort, page)
}

func (f *fakeRequests) Follow(_ context.Context, viewer mediarequests.Viewer, target mediarequests.FollowTarget) (mediarequests.RequestState, error) {
	f.lastFollow = target
	if err := f.record(viewer, "follow", target.MediaType, target.TMDBID); err != nil {
		return mediarequests.RequestState{}, err
	}
	return mediarequests.RequestState{Status: mediarequests.StatusPending, Reason: "already_requested", Following: true}, nil
}

func (f *fakeRequests) Unfollow(_ context.Context, viewer mediarequests.Viewer, target mediarequests.FollowTarget) error {
	f.lastFollow = target
	return f.record(viewer, "unfollow", target.MediaType, target.TMDBID)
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

func decodeBody(t *testing.T, rec interface{ String() string }, into any) {
	t.Helper()
	if err := json.Unmarshal([]byte(rec.String()), into); err != nil {
		t.Fatalf("decode: %v: %s", err, rec.String())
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
		r.Targets[i].Dispatch = "uncertain"
		r.Targets[i].Optional = true
		r.Targets[i].LibraryVerified = new(bool)
	}
}

func TestListMyRequestsOmitsZeroDownloadEstimate(t *testing.T) {
	svc := fixtureRequests()
	svc.requests = svc.requests[:1]
	zero := time.Time{}
	svc.requests[0].Targets[0].Download.EstimatedCompletion = &zero

	rec := do(t, NewHandler(requestDeps(svc)), http.MethodGet, Prefix+"/requests/mine", "", requestOwner)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body %s", rec.Code, rec.Body.String())
	}
	var body MediaRequestCollection
	decodeBody(t, rec.Body, &body)
	if len(body.Items) != 1 || body.Items[0].Download == nil || body.Items[0].Download.EstimatedCompletionAt != nil {
		t.Fatalf("items = %+v, want progress without estimated_completion_at", body.Items)
	}
	if len(body.Items[0].Targets) != 1 || body.Items[0].Targets[0].Download == nil || body.Items[0].Targets[0].Download.EstimatedCompletionAt != nil {
		t.Fatalf("targets = %+v, want progress without estimated_completion_at", body.Items[0].Targets)
	}
}

func TestRequestPlanPublicFields(t *testing.T) {
	svc := fixtureRequests()
	r := svc.requests[0]
	r.Targets[0].Variant = "Ask a librarian"
	r.Targets[0].Quality = ""
	r.Targets[0].OperationKey = "private-key"
	r.Targets[0].Job = []byte(`{"private":true}`)
	r.Targets[0].Dispatch = "uncertain"
	h := NewHandler(requestDeps(svc))
	for _, tc := range []struct {
		viewer map[string]string
		admin  bool
	}{{requestOwner, false}, {actingRequestAdmin, true}} {
		rec := do(t, h, "GET", Prefix+"/requests/r-1", "", tc.viewer)
		if rec.Code != 200 {
			t.Fatal(rec.Code, rec.Body.String())
		}
		var body struct {
			Targets []map[string]any `json:"targets"`
		}
		decodeBody(t, rec.Body, &body)
		if len(body.Targets) != 1 {
			t.Fatal(body)
		}
		target := body.Targets[0]
		if target["variant"] != "Ask a librarian" || target["quality"] != "" || (target["dispatch"] == "uncertain") != tc.admin || target["operation_key"] != nil || target["job"] != nil {
			t.Fatalf("admin=%v: %v", tc.admin, target)
		}
	}
}

func fixtureRequestPlanActions() *fakeRequests {
	svc := fixtureRequests()
	prepared := svc.requests[1]
	prepared.Status = mediarequests.StatusQueued
	prepared.Targets[0].ExternalID = ""
	prepared.Targets[0].OperationKey = "unsent"
	prepared.Targets[0].Dispatch = "prepared"
	mixed := svc.requests[0]
	mixed.Targets[0].Optional = true
	mixed.Targets[0].Dispatch = "accepted"
	mixed.Targets[0].OperationKey = "extra"
	mixed.Targets = append(mixed.Targets, mediarequests.Target{
		ID: 43, RequestID: mixed.ID, OperationKey: "required", Dispatch: "rejected",
		Status: mediarequests.StatusFailed, CreatedAt: fixedTime(), UpdatedAt: fixedTime(),
	})
	return svc
}

func TestRequestPlanActions(t *testing.T) {
	svc := fixtureRequestPlanActions()
	mixed, prepared := svc.requests[0], svc.requests[1]
	h := NewHandler(requestDeps(svc))
	for _, tc := range []struct {
		id              string
		viewer          map[string]string
		withdraw, retry bool
	}{
		{prepared.ID, requestOwner, true, false},
		{prepared.ID, actingRequestAdmin, true, false},
		{mixed.ID, requestOwner, false, false},
		{mixed.ID, actingRequestAdmin, false, true},
	} {
		rec := do(t, h, "GET", Prefix+"/requests/"+tc.id, "", tc.viewer)
		var body map[string]any
		decodeBody(t, rec.Body, &body)
		if rec.Code != 200 || (body["can_withdraw_prepared"] == true) != tc.withdraw || (body["can_retry_required"] == true) != tc.retry {
			t.Errorf("want withdraw=%v retry=%v, got %d %v", tc.withdraw, tc.retry, rec.Code, body)
		}
	}
}

func (f *fakeRequests) RequesterOptions(_ context.Context, v mediarequests.Viewer, media mediarequests.MediaType, id int, seasons ...int) (mediarequests.RequesterOffer, error) {
	if v.ProfileID != "p-owner" || media != mediarequests.MediaTypeSeries || id != 123 || !slices.Equal(seasons, []int{1, 3}) {
		return mediarequests.RequesterOffer{}, mediarequests.ErrForbidden
	}
	return mediarequests.RequesterOffer{Upgrade: true, Selections: []mediarequests.RequestSelection{{ID: "r-4", Version: "uhd", Seasons: []int{1, 3}, Status: mediarequests.StatusPending, Following: true}}, Token: "offer", Versions: []mediarequests.VersionOffer{{
		VersionIntent: mediarequests.VersionIntent{Selection: "both"},
		Profiles:      []mediarequests.RequestProfile{{Version: "standard", Editable: true}, {Version: "uhd", Label: "Ultra-HD"}},
		Options:       []mediarequests.RequesterOption{{Key: "opaque", Version: "standard", Label: "Quality profile"}},
	}, {
		VersionIntent: mediarequests.VersionIntent{Selection: offeredResult, ResultLabel: "Dub", Includes: []string{"Original"}, RequiresApproval: true},
		Token:         "language", AvailableSeasons: []int{3},
	}}, Options: []mediarequests.RequesterOption{
		{Key: "field", Label: "Profile", Destination: "Destination 1", Choices: []mediarequests.RouterOption{{Value: "opaque", Label: "Balanced"}}},
	}}, nil
}

func TestRequestOptionSeasons(t *testing.T) {
	h := NewHandler(requestDeps(fixtureRequests()))
	path := Prefix + "/requests/options/series/123?seasons="
	r := do(t, h, http.MethodGet, path+"1,3", "", requestOwner)
	if r.Code != 200 {
		t.Fatal(r.Code, r.Body.String())
	}
	var body struct {
		Upgrade    bool
		Selections []struct {
			ID, Version, Status string
			Seasons             []int
			Following           bool
		}
		Offer    string
		Versions []RequestVersionOffer
		Results  []RequestResultOffer `json:"result_offers"`
		Options  []struct {
			Key, Destination, Default string
			Choices                   []struct{ Value string }
		}
	}
	decodeBody(t, r.Body, &body)
	if !body.Upgrade || len(body.Selections) != 1 || body.Selections[0].ID != "r-4" || body.Selections[0].Version != "uhd" || !body.Selections[0].Following || !slices.Equal(body.Selections[0].Seasons, []int{1, 3}) || body.Selections[0].Status != "pending" {
		t.Fatalf("missing active edition: %+v", body)
	}
	if body.Offer != "offer" || len(body.Options) != 1 || body.Options[0].Destination != "Destination 1" || body.Options[0].Default != "" || len(body.Options[0].Choices) != 1 || body.Options[0].Choices[0].Value != "opaque" {
		t.Fatal(r.Body.String())
	}
	if len(body.Versions) != 1 || len(body.Versions[0].Profiles) != 2 || !body.Versions[0].Profiles[0].Editable || body.Versions[0].Profiles[1].Label != "Ultra-HD" || body.Versions[0].Profiles[1].Editable || len(body.Versions[0].Options) != 1 || body.Versions[0].Options[0].Version != "standard" {
		t.Fatalf("version options: %+v", body.Versions)
	}
	want := []RequestResultOffer{{
		ID: offeredResult, Label: "Dub", Offer: "language", RequiresApproval: true,
		Includes: []string{"Original"}, AvailableSeasons: []int{3}, Options: []RequestOption{},
	}}
	if !reflect.DeepEqual(body.Results, want) {
		t.Fatalf("missing result options: %+v", body.Results)
	}
	for _, suffix := range []string{"1,0", "1,,3", "1,3,garbage"} {
		requireProblem(t, do(t, h, http.MethodGet, path+suffix, "", requestOwner), TypeValidationFailed)
	}
}

func TestRequestOptionVisibility(t *testing.T) {
	svc := fixtureRequests()
	r := svc.requests[0]
	r.RequesterChoices = mediarequests.RequesterChoices{Version: 1, Choices: []mediarequests.RequesterChoice{{Label: "Library folder", Key: "secret_key", Value: "/secret/path", ValueLabel: "Folder 1", Binding: "secret_binding", ByAdmin: true}}}
	h := NewHandler(requestDeps(svc))
	res := do(t, h, "GET", Prefix+"/requests/"+r.ID, "", requestOwner)
	if res.Code != 200 || !strings.Contains(res.Body.String(), `"value_label":"Folder 1"`) || !strings.Contains(res.Body.String(), `"by_admin":true`) || strings.Contains(res.Body.String(), "secret") {
		t.Fatal(res.Code, res.Body.String())
	}
	r.RequesterChoices.Version = 0
	r.RequesterChoices.Choices[0].ValueLabel = "/secret/path"
	res = do(t, h, "GET", Prefix+"/requests/"+r.ID, "", requestOwner)
	if res.Code != 200 || strings.Contains(res.Body.String(), "secret") {
		t.Fatal(res.Code, res.Body.String())
	}
	r.RequesterChoices = mediarequests.RequesterChoices{Intent: &mediarequests.VersionIntent{Selection: offeredResult, ResultLabel: "Dub", Includes: []string{"Original"}}}
	res = do(t, h, "GET", Prefix+"/requests/"+r.ID, "", requestOwner)
	if res.Code != 200 || !strings.Contains(res.Body.String(), `"result_labels":["Dub","Original"]`) || strings.Contains(res.Body.String(), offeredResult) || strings.Contains(res.Body.String(), `"included_versions"`) {
		t.Fatalf("provider result leaked into the legacy version fields: %s", res.Body)
	}
}

func (f *fakeRequests) PendingOptions(_ context.Context, v mediarequests.Viewer, id string) (mediarequests.RequesterOffer, error) {
	if id != "r-2" || v.ProfileID != "p-owner" {
		return mediarequests.RequesterOffer{}, mediarequests.ErrForbidden
	}
	return mediarequests.RequesterOffer{Token: "pending"}, nil
}

func (f *fakeRequests) UpdatePendingOptions(ctx context.Context, v mediarequests.Viewer, id, offer string, picks map[string]string) (*mediarequests.Request, error) {
	if offer != "pending" || picks["profile"] != "balanced" {
		return nil, mediarequests.ErrInvalidInput
	}
	return f.GetRequest(ctx, v, id)
}

func TestRequestOptionReselection(t *testing.T) {
	h := NewHandler(requestDeps(fixtureRequests()))
	path := Prefix + "/requests/r-2/options"
	requireProblem(t, do(t, h, "GET", path, "", actingRequestAdmin), TypePermissionDenied)
	r := do(t, h, "GET", path, "", requestOwner)
	if r.Code != 200 || !strings.Contains(r.Body.String(), `"offer":"pending"`) {
		t.Fatal(r.Code, r.Body.String())
	}
	body := `{"options":{"profile":"balanced"},"options_offer":"pending"}`
	r = do(t, h, "POST", path, body, requestOwner)
	if r.Code != 200 || !strings.Contains(r.Body.String(), `"status":"pending"`) {
		t.Fatal(r.Code, r.Body.String())
	}
}

func TestRequestOptionCreate(t *testing.T) {
	h := NewHandler(requestDeps(fixtureRequests()))
	const body = `{"media_type":"movie","tmdb_id":123,"title":"Film","options":{"profile":"balanced"},"options_offer":"offer"}`
	r := do(t, h, "POST", Prefix+"/requests", body, requestOwner)
	if r.Code != http.StatusCreated {
		t.Fatal(r.Code, r.Body.String())
	}
	for _, bad := range []string{strings.Replace(body, `"balanced"`, "1", 1), strings.Replace(body, "options_offer", "options_typo", 1)} {
		requireProblem(t, do(t, h, "POST", Prefix+"/requests", bad, requestOwner), TypeValidationFailed)
	}
}

const offeredResult = "result-0123456789abcdef0123456789abcdef"

func TestRequestVersionIntent(t *testing.T) {
	f := fixtureRequests()
	h := NewHandler(requestDeps(f))
	const valid = `{"media_type":"movie","tmdb_id":123,"title":"Film","intent":{"version":1,"selection":"both","offer":"scoped"}}`
	res := do(t, h, "POST", Prefix+"/requests", valid, requestOwner)
	if res.Code != http.StatusCreated || f.lastCreate.Intent == nil || f.lastCreate.Intent.Selection != "both" || f.lastCreate.Intent.Offer != "scoped" {
		t.Fatal(res.Code, res.Body.String())
	}
	for _, bad := range []string{strings.Replace(valid, "both", "bad", 1), strings.Replace(valid, "scoped", "", 1), strings.Replace(valid, `"version":1`, `"version":2`, 1)} {
		requireProblem(t, do(t, h, "POST", Prefix+"/requests", bad, requestOwner), TypeValidationFailed)
	}
	const result = `"result_intent":{"id":"` + offeredResult + `","offer":"bound"}`
	const choice = `{"media_type":"movie","tmdb_id":123,"title":"Film",` + result + `}`
	res = do(t, h, "POST", Prefix+"/requests", choice, requestOwner)
	if got := f.lastCreate.Intent; res.Code != http.StatusCreated || got == nil || got.Version != 2 || got.Selection != offeredResult || got.Offer != "bound" {
		t.Fatal(res.Code, res.Body.String(), got)
	}
	for _, body := range []string{strings.TrimSuffix(valid, "}") + "," + result + "}", strings.Replace(choice, offeredResult, "provider-id", 1)} {
		requireProblem(t, do(t, h, "POST", Prefix+"/requests", body, requestOwner), TypeValidationFailed)
	}
	f.err = &mediarequests.ValidationError{FieldErrors: map[string]string{"intent": "Expired offer"}}
	doc := requireProblem(t, do(t, h, "POST", Prefix+"/requests", choice, requestOwner), TypeValidationFailed)
	requireProblemAt(t, doc, "body.result_intent", codeInvalid)
}

func TestPreparedSelectionWithdrawalByProfile(t *testing.T) {
	r := &mediarequests.Request{RequestedByUserID: 1, RequestedByProfileID: "owner", GrantedAppKeyID: "app", Status: mediarequests.StatusQueued, Outcome: mediarequests.OutcomeActive,
		Targets: []mediarequests.Target{{Status: mediarequests.StatusQueued, OperationKey: "op", Dispatch: "prepared"}}}
	for _, tc := range []struct {
		viewer mediarequests.Viewer
		want   bool
	}{
		{mediarequests.Viewer{UserID: 1, ProfileID: "owner"}, true},
		{mediarequests.Viewer{UserID: 1, ProfileID: "sibling"}, false},
		{mediarequests.Viewer{UserID: 2, ProfileID: "owner"}, false},
		{mediarequests.Viewer{UserID: 1, ProfileID: "owner", GrantedAppKeyID: "app"}, true},
		{mediarequests.Viewer{UserID: 1, ProfileID: "owner", GrantedAppKeyID: "other"}, false},
	} {
		if got := mediaRequestOf(t.Context(), r, tc.viewer); got.CanWithdrawPrepared != tc.want {
			t.Errorf("wrong withdrawal hint for %+v", tc.viewer)
		}
	}
}

func TestGrantedAppRequestAttribution(t *testing.T) {
	service := fixtureRequests()
	deps := requestDeps(service)
	lifecycle := new(selectionLifecycle)
	deps.RequestLifecycle = lifecycle
	h := newTestHandler(t, deps)
	app := with(with(bearer(grantedAppToken), "X-Profile-Id", "p-owner"), "X-Silo-Client", "Fake Name")
	rec := do(t, h, http.MethodPost, Prefix+"/requests", `{"media_type":"movie","tmdb_id":952,"title":"Example"}`, app)
	viewer := service.lastViewer
	if rec.Code != http.StatusCreated || viewer.GrantedAppKeyID == "" || viewer.GrantedAppName != "Example Player" || viewer.ProfileID != "p-owner" {
		t.Fatalf("create: %d, viewer %+v", rec.Code, viewer)
	}
	for _, custom := range []string{`"intent":{"version":1,"selection":"uhd","offer":"stolen"}`, `"result_intent":{"id":"` + offeredResult + `","offer":"stolen"}`, `"options":{"profile":"1"}`, `"options_offer":"stolen"`} {
		body := `{"media_type":"movie","tmdb_id":952,"title":"Example",` + custom + `}`
		if denied := do(t, h, http.MethodPost, Prefix+"/requests", body, app); denied.Code != http.StatusForbidden {
			t.Errorf("connected app set %s: %d %s", custom, denied.Code, denied.Body)
		}
	}
	service.requests[0].GrantedAppName = viewer.GrantedAppName
	service.requests[0].GrantedAppKeyID = viewer.GrantedAppKeyID
	rec = do(t, h, http.MethodGet, Prefix+"/requests/r-1", "", with(bearer(memberToken), "X-Profile-Id", "p-owner"))
	var request MediaRequest
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &request) != nil || request.RequestedByApp != "Example Player" || strings.Contains(rec.Body.String(), viewer.GrantedAppKeyID) {
		t.Fatalf("account view: %d %s", rec.Code, rec.Body.String())
	}
	rec = do(t, h, http.MethodGet, Prefix+"/requests/status", "", app)
	var status FeatureStatus
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &status) != nil || status.Allowed == nil || !*status.Allowed || status.FollowSupported || status.RemoveFailedSupported || status.WatchlistRequests || status.RequestSelectionsSupported || status.RequestVersionsSupported || status.RequestOptionsSupported || status.RequestResultsSupported {
		t.Fatalf("app status: %d %s", rec.Code, rec.Body.String())
	}
	rec = do(t, h, http.MethodPost, Prefix+"/requests/r-1/cancel", "{}", app)
	if rec.Code != http.StatusOK || lifecycle.viewer != viewer {
		t.Fatalf("cancel: %d, viewer %+v", rec.Code, lifecycle.viewer)
	}
}

func TestCatalogRequestRejectsStaleOffer(t *testing.T) {
	deps, _ := catalogDeps(t)
	service := fixtureRequests()
	deps.Requests = service
	h := NewHandler(deps)
	viewer := with(bearer(memberToken), "X-Profile-Id", "p-owner")
	rec := do(t, h, http.MethodGet, Prefix+"/catalog/items/series:signal-harbor-S01/request-state", "", viewer)
	var offer struct {
		Request map[string]any `json:"request"`
	}
	decodeBody(t, rec.Body, &offer)
	if rec.Code != http.StatusOK || offer.Request == nil {
		t.Fatalf("reading offer: %d", rec.Code)
	}
	// The old card names a different provider title from the current catalog.
	offer.Request["tmdb_id"] = 900000044
	body, err := json.Marshal(offer.Request)
	if err != nil {
		t.Fatal(err)
	}
	rec = do(t, h, http.MethodPost, Prefix+"/requests", string(body), viewer)
	if rec.Code != http.StatusConflict || service.lastCreate.TMDBID != 0 {
		t.Fatalf("stale offer: HTTP %d, submitted TMDB ID %d", rec.Code, service.lastCreate.TMDBID)
	}

	// The main match is current, but provider IDs on the card are stale.
	offer.Request["tmdb_id"] = 900000041
	offer.Request["tvdb_id"] = 900000045
	offer.Request["imdb_id"] = "tt900000046"
	body, err = json.Marshal(offer.Request)
	if err != nil {
		t.Fatal(err)
	}
	rec = do(t, h, http.MethodPost, Prefix+"/requests", string(body), viewer)
	got := service.lastCreate
	if rec.Code != http.StatusCreated || got.CatalogSeason == nil || got.TVDBID == nil || *got.TVDBID != 900000042 || got.IMDbID != "tt900000043" {
		t.Fatalf("current offer: HTTP %d, submitted %+v", rec.Code, got)
	}
}

func TestCatalogFollowRejectsRematchedSeries(t *testing.T) {
	deps, _ := catalogDeps(t)
	service := fixtureRequests()
	deps.Requests = service
	h := NewHandler(deps)
	viewer := with(bearer(memberToken), "X-Profile-Id", "p-owner")
	for _, method := range []string{http.MethodPut, http.MethodDelete} {
		rec := do(t, h, method, Prefix+"/requests/follows/series/900000044?catalog_season_id=series:signal-harbor-S02", "", viewer)
		if rec.Code != http.StatusConflict {
			t.Errorf("%s stale follow: HTTP %d, want 409", method, rec.Code)
		}
		service.lastFollow = mediarequests.FollowTarget{}
		rec = do(t, h, method, Prefix+"/requests/follows/series/900000041?catalog_season_id=series:signal-harbor-S02", "", viewer)
		got := service.lastFollow
		if rec.Code >= 300 || got.Season != 2 || got.CatalogSeriesID != "series:signal-harbor" {
			t.Errorf("%s current season: HTTP %d, target %+v", method, rec.Code, got)
		}
	}
}
