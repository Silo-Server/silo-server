package requests

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/Silo-Server/silo-server/internal/metadata/tmdb"
)

// severanceDetail is a series with two aired seasons, one announced, and
// specials. The test clock (newTestService) is 2026-05-24.
func severanceDetail() *tmdb.MediaDetail {
	return &tmdb.MediaDetail{MediaType: "series", ID: 95396, Title: "Severance", Year: 2022, Seasons: []tmdb.SeasonSummary{
		{Number: 0, Name: "Specials", EpisodeCount: 3, AirDate: "2022-01-01"},
		{Number: 1, Name: "Season 1", EpisodeCount: 9, AirDate: "2022-02-18"},
		{Number: 2, Name: "Season 2", EpisodeCount: 10, AirDate: "2025-01-17"},
		{Number: 3, Name: "Season 3", EpisodeCount: 0, AirDate: ""},
	}}
}

// severanceInLibrary puts the series in the library with season 1 complete
// and season 2 partly present.
func severanceInLibrary() *fakePresence {
	return &fakePresence{
		available: map[MediaType]map[int]bool{MediaTypeSeries: {95396: true}},
		seasons: map[string]map[int]SeasonCounts{
			fakePresenceContentID(MediaTypeSeries, 95396): {1: {Aired: 9, Have: 9}, 2: {Aired: 10, Have: 4}},
		},
	}
}

func seasonService(store *fakeStore, presence *fakePresence) *Service {
	svc := NewService(store, &fakeTMDBClient{detail: severanceDetail()}, presence)
	svc.Now = newTestService(store).Now
	svc.SetUserRepository(requestUserRepo{})
	return svc
}

func TestCreateSeriesRequestForNamedSeasons(t *testing.T) {
	store := newFakeStore()
	svc := seasonService(store, &fakePresence{})

	req, err := svc.CreateRequest(context.Background(), testViewer(1), CreateRequestInput{MediaType: MediaTypeSeries, TMDBID: 95396, Title: "Severance", Seasons: []int{3, 1, 1}})
	if err != nil {
		t.Fatalf("CreateRequest: %v", err)
	}
	if !slices.Equal(req.Seasons, []int{1, 3}) {
		t.Fatalf("seasons = %v, want [1 3]", req.Seasons)
	}

	if _, err := svc.CreateRequest(context.Background(), testViewer(2), CreateRequestInput{MediaType: MediaTypeSeries, TMDBID: 95396, Title: "Severance", Seasons: []int{9}}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("unknown season: err = %v, want ErrInvalidInput", err)
	}
	if _, err := svc.CreateRequest(context.Background(), testViewer(2), CreateRequestInput{MediaType: MediaTypeMovie, TMDBID: 550, Title: "Fight Club", Seasons: []int{1}}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("movie with seasons: err = %v, want ErrInvalidInput", err)
	}
	// A season below 1 is refused on the seasons field, never dropped into a
	// request for every missing season.
	for _, seasons := range [][]int{{0}, {-1}, {2, 0}} {
		_, err := svc.CreateRequest(context.Background(), testViewer(2), CreateRequestInput{MediaType: MediaTypeSeries, TMDBID: 95396, Title: "Severance", Seasons: seasons})
		verr, ok := errors.AsType[*ValidationError](err)
		if !ok || verr.FieldErrors["seasons"] == "" {
			t.Fatalf("seasons %v: err = %v, want a validation error on seasons", seasons, err)
		}
	}
}

// A season request completes when its seasons are complete, not when the
// first episode of the series is scanned in.
func TestReconcileCompletesASeasonRequestOnlyWhenItsSeasonsAre(t *testing.T) {
	store := newFakeStore()
	presence := severanceInLibrary()
	store.waiting = []*Request{{ID: "r1", MediaType: MediaTypeSeries, TMDBID: 95396, Status: StatusPending, Outcome: OutcomeActive, Seasons: []int{2}}}
	svc := seasonService(store, presence)

	if _, err := svc.ReconcileRequests(context.Background(), 10); err != nil {
		t.Fatal(err)
	}
	if got := store.requests["r1"]; got != nil && got.Status == StatusCompleted {
		t.Fatalf("request = %+v, want still pending: season 2 is partial", got)
	}

	presence.seasons[fakePresenceContentID(MediaTypeSeries, 95396)][2] = SeasonCounts{Aired: 10, Have: 10}
	if _, err := svc.ReconcileRequests(context.Background(), 10); err != nil {
		t.Fatal(err)
	}
	if got := store.requests["r1"]; got == nil || got.Status != StatusCompleted {
		t.Fatalf("request = %+v, want completed once season 2 is", got)
	}
}

// A season request tells the router each season's first air date and episode
// count as TMDB has them, so a plugin whose download service numbers the
// series differently can find the same episodes. A season without an air
// date yet goes with neither.
func TestSeasonRequestDescribesItsSeasonsToTheRouter(t *testing.T) {
	store := newFakeStore()
	store.settings.RequestsEnabled = true
	store.settings.GlobalAutoApprovalEnabled = true
	store.integrations = []Integration{routerInst("router-1")}
	svc := seasonService(store, &fakePresence{})
	router := &fakeRouterProvider{seasonCapable: map[int]bool{1: true}}
	svc.SetRouterProvider(router)

	if _, err := svc.CreateRequest(context.Background(), testViewer(1), CreateRequestInput{MediaType: MediaTypeSeries, TMDBID: 95396, Title: "Severance", Seasons: []int{3, 2}}); err != nil {
		t.Fatalf("CreateRequest: %v", err)
	}
	if len(router.gotDescriptors) != 1 {
		t.Fatalf("fulfill calls = %d, want 1", len(router.gotDescriptors))
	}
	var got []string
	for _, d := range router.gotDescriptors[0].GetSeasonDetails() {
		got = append(got, fmt.Sprintf("%d %q %d", d.GetNumber(), d.GetFirstAirDate(), d.GetEpisodeCount()))
	}
	want := []string{`2 "2025-01-17" 10`, `3 "" 0`}
	if !slices.Equal(got, want) {
		t.Fatalf("season details = %v, want %v", got, want)
	}
}

// A season request made while TMDB was unreachable has no season details; the
// submission reads TMDB for the routing facts and fills them from that read.
// A season TMDB gives episodes but no air date goes with neither.
func TestSeasonDetailsAreFilledWithTheRoutingFacts(t *testing.T) {
	store := routingStore(RoutingFacts{})
	req := store.requests["r1"]
	req.MediaType, req.TMDBID, req.Seasons = MediaTypeSeries, 95396, []int{2, 3}
	detail := severanceDetail()
	detail.Seasons[3].EpisodeCount = 8
	svc := newTestServiceWithTMDB(store, &fakeTMDBClient{detail: detail})

	sent := *req
	if err := svc.ensureRoutingFacts(context.Background(), &sent, testRoutes()); err != nil {
		t.Fatal(err)
	}
	want := []SeasonDetail{{Number: 2, FirstAirDate: "2025-01-17", EpisodeCount: 10}, {Number: 3}}
	if !slices.Equal(sent.SeasonDetails, want) || !slices.Equal(store.requests["r1"].SeasonDetails, want) {
		t.Fatalf("season details = %+v sent, %+v stored; want %+v", sent.SeasonDetails, store.requests["r1"].SeasonDetails, want)
	}
}

func TestLegacyRouterWaitsForPremiere(t *testing.T) {
	store := newFakeStore()
	store.settings.RequestsEnabled = true
	store.settings.GlobalAutoApprovalEnabled = true
	store.integrations = []Integration{routerInst("router-1")}
	store.integrations[0].PluginConfig = map[string]any{"is_default": true, "is_default_4k": false}
	detail := severanceDetail()
	detail.Seasons = []tmdb.SeasonSummary{{Number: 1, EpisodeCount: 2, AirDate: "2999-01-01"}}
	svc := newTestServiceWithTMDB(store, &fakeTMDBClient{detail: detail})
	router := &fakeRouterProvider{
		targetsOverride: []RouterTarget{{Quality: Quality1080p, ConnectionID: "router-1", ExternalID: "external", Status: StatusCompleted}},
		statuses:        []RouterTargetStatus{{Quality: Quality1080p, ConnectionID: "router-1", Status: StatusCompleted}},
	}
	svc.SetRouterProvider(router)
	req, err := svc.CreateRequest(t.Context(), testViewer(1), CreateRequestInput{MediaType: MediaTypeSeries, TMDBID: 95396, Title: "Severance"})
	if err != nil {
		t.Fatal(err)
	}
	if req.Status != StatusQueued {
		t.Fatalf("router reported completion on submit: got %s, want queued", req.Status)
	}

	presence := severanceInLibrary()
	svc.presence = presence
	store.candidates = []*Request{req}
	store.targets[req.ID][0].UpdatedAt = svc.Now()
	for _, tc := range []struct {
		counts SeasonCounts
		want   Status
	}{
		{SeasonCounts{Have: 1, Upcoming: 2}, StatusQueued},
		{SeasonCounts{Have: 1, Aired: 1, Upcoming: 1}, StatusCompleted},
	} {
		presence.seasons[fakePresenceContentID(MediaTypeSeries, 95396)] = map[int]SeasonCounts{1: tc.counts}
		if _, err := svc.ReconcileRequests(t.Context(), 10); err != nil {
			t.Fatal(err)
		}
		if got := store.targets[req.ID][0].Status; got != tc.want {
			t.Fatalf("counts %+v: got %s, want %s", tc.counts, got, tc.want)
		}
	}
}

func TestAutomaticSeasonRequestWaitsForRequiredVersions(t *testing.T) {
	store := newFakeStore()
	svc := seasonService(store, severanceInLibrary())
	viewer := testViewer(1)
	req := &Request{ID: "dual", MediaType: MediaTypeSeries, TMDBID: 95396, Status: StatusQueued, Outcome: OutcomeActive, RequestedByUserID: viewer.UserID, RequestedByProfileID: viewer.ProfileID, Seasons: []int{1}, AutomaticSeasons: true}
	store.requests[req.ID] = req
	store.active[req.MediaType][req.TMDBID] = req
	store.targets = map[string][]Target{req.ID: {
		{OperationKey: "standard", Status: StatusCompleted, Dispatch: "verified"},
		{OperationKey: "uhd", Quality: Quality2160p, Status: StatusQueued, Dispatch: "accepted"},
	}}
	check := func(want State) {
		t.Helper()
		detail, err := svc.GetDetail(t.Context(), viewer, req.MediaType, req.TMDBID)
		if err != nil {
			t.Fatal(err)
		}
		row, err := svc.GetRequest(t.Context(), viewer, req.ID)
		if err != nil {
			t.Fatal(err)
		}
		if detail.Request.State != want || row.State() != want {
			t.Errorf("title %s, request %s, want %s", detail.Request.State, row.State(), want)
		}
	}
	// The library has every episode, but only one of two required versions.
	check(StatePartiallyAvailable)
	// Legacy season requests may still use ordinary episode counts.
	for i := range store.targets[req.ID] {
		store.targets[req.ID][i].OperationKey = ""
	}
	check(StateAvailable)
}
