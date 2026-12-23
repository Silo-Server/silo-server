package requests

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/metadata/tmdb"
)

// userCeilings is an entitlement resolver with a playback-quality ceiling per
// account; an account it does not name has none.
type userCeilings map[int]string

func (c userCeilings) MaxPlaybackQuality(_ context.Context, userID int, _ string) (string, error) {
	return c[userID], nil
}

const (
	unlimitedUser = 1
	standardUser  = 2
)

// uhdOnlyMovie is a presence where movie 603 is held only in 4K.
func uhdOnlyMovie() *fakePresence {
	return &fakePresence{
		available: map[MediaType]map[int]bool{MediaTypeMovie: {603: true}},
		uhdOnly:   map[MediaType]map[int]bool{MediaTypeMovie: {603: true}},
	}
}

func qualityTestService(store *fakeStore, presence *fakePresence, client *fakeTMDBClient) *Service {
	store.settings.RequestsEnabled = true
	service := NewService(store, client, presence)
	service.SetUserRepository(requestUserRepo{})
	service.SetEntitlementResolver(userCeilings{standardUser: "1080p"})
	return service
}

func TestSearchShowsA4KOnlyTitleRequestableUnderAStandardCeiling(t *testing.T) {
	client := &fakeTMDBClient{externalIDs: &tmdb.ExternalIDs{IMDbID: "tt0133093"}, page: &tmdb.MediaPage{Page: 1, TotalPages: 1, TotalResults: 1,
		Results: []tmdb.MediaResult{{ID: 603, MediaType: "movie", Title: "The Matrix", Year: 1999}}}}
	service := qualityTestService(newFakeStore(), uhdOnlyMovie(), client)

	for _, tc := range []struct {
		name      string
		user      int
		available bool
	}{
		{"standard viewer", standardUser, false},
		{"unlimited viewer", unlimitedUser, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			page, err := service.Search(context.Background(), testViewer(tc.user), "matrix", MediaTypeMovie, 1)
			if err != nil {
				t.Fatalf("Search: %v", err)
			}
			got := page.Results[0]
			if (got.Availability == AvailabilityAvailable) != tc.available {
				t.Fatalf("availability = %q, want available=%v", got.Availability, tc.available)
			}
			if tc.available != (got.LibraryContentID != "") {
				t.Fatalf("library content id = %q, want set=%v", got.LibraryContentID, tc.available)
			}
			// Without the content ID, its watchlist mark is found by these.
			if got.IMDbID != "tt0133093" {
				t.Fatalf("imdb id = %q, want the one TMDB has", got.IMDbID)
			}
			if got.Request.Requestable == tc.available {
				t.Fatalf("requestable = %v, want %v", got.Request.Requestable, !tc.available)
			}
		})
	}
}

func TestDetailShowsA4KOnlyTitleRequestableUnderAStandardCeiling(t *testing.T) {
	client := &fakeTMDBClient{detail: &tmdb.MediaDetail{ID: 603, MediaType: "movie", Title: "The Matrix", Year: 1999}}
	service := qualityTestService(newFakeStore(), uhdOnlyMovie(), client)

	detail, err := service.GetDetail(context.Background(), testViewer(standardUser), MediaTypeMovie, 603)
	if err != nil {
		t.Fatalf("GetDetail: %v", err)
	}
	if detail.Availability != AvailabilityMissing || detail.LibraryContentID != "" || !detail.Request.Requestable {
		t.Fatalf("detail = %+v / %+v, want missing and requestable", detail.Availability, detail.Request)
	}
}

func TestCreateRequestForA4KOnlyTitleUnderAStandardCeiling(t *testing.T) {
	for _, tc := range []struct {
		name    string
		user    int
		wantErr error
	}{
		{"standard viewer gets the request", standardUser, nil},
		{"unlimited viewer is told it is available", unlimitedUser, ErrAlreadyAvailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newFakeStore()
			service := qualityTestService(store, uhdOnlyMovie(), &fakeTMDBClient{})

			_, err := service.CreateRequest(context.Background(), testViewer(tc.user), CreateRequestInput{
				MediaType: MediaTypeMovie, TMDBID: 603, Title: "The Matrix",
			})
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
			if created := len(store.created) == 1; created != (tc.wantErr == nil) {
				t.Fatalf("created %d requests, want one=%v", len(store.created), tc.wantErr == nil)
			}
		})
	}
}

// A request waits for a version its requester may play: a 4K copy completes
// an unlimited requester's request, not a Standard requester's, for a movie
// and for a season held only in 4K alike.
func TestLibraryCompletionFollowsTheRequesterCeiling(t *testing.T) {
	movie := Request{MediaType: MediaTypeMovie, TMDBID: 603}
	season := Request{MediaType: MediaTypeSeries, TMDBID: 95396, Seasons: []int{1}}
	for _, tc := range []struct {
		name          string
		req           Request
		user          int
		wantCompleted bool
	}{
		{"standard requester keeps waiting for a movie", movie, standardUser, false},
		{"unlimited requester's movie completes", movie, unlimitedUser, true},
		{"standard requester keeps waiting for a season", season, standardUser, false},
		{"unlimited requester's season completes", season, unlimitedUser, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newFakeStore()
			req := tc.req
			req.ID, req.Status, req.Outcome = "r1", StatusPending, OutcomeActive
			req.RequestedByUserID, req.RequestedByProfileID = tc.user, "profile-1"
			store.requests["r1"] = &req
			store.waiting = []*Request{&req}
			presence := severanceS1InUHDOnly()
			presence.available[MediaTypeMovie] = map[int]bool{603: true}
			presence.uhdOnly = map[MediaType]map[int]bool{MediaTypeMovie: {603: true}}
			service := qualityTestService(store, presence, &fakeTMDBClient{})

			if _, err := service.ReconcileRequests(context.Background(), 10); err != nil {
				t.Fatalf("ReconcileRequests: %v", err)
			}
			if got := store.requests["r1"].Status == StatusCompleted; got != tc.wantCompleted {
				t.Fatalf("status = %q, want completed=%v", store.requests["r1"].Status, tc.wantCompleted)
			}
		})
	}
}

// The fulfilled notification waits for a version the requester may play: a
// request the router reported complete is not announced off a 4K copy to a
// Standard requester.
func TestFulfilledNotificationFollowsTheRequesterCeiling(t *testing.T) {
	for _, tc := range []struct {
		name         string
		user         int
		wantNotified bool
	}{
		{"standard requester is not told yet", standardUser, false},
		{"unlimited requester is told", unlimitedUser, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newFakeStore()
			req := completedRequestFixture("r1", 603)
			req.RequestedByUserID = tc.user
			store.requests["r1"] = req
			store.unnotified = []string{"r1"}
			notifier := &fakeNotifier{}
			service := qualityTestService(store, uhdOnlyMovie(), &fakeTMDBClient{})
			service.SetFulfillmentNotifier(notifier)

			service.notifyFulfilledPending(context.Background())
			if notified := len(notifier.requestIDs) == 1; notified != tc.wantNotified {
				t.Fatalf("notified %v, want notified=%v", notifier.requestIDs, tc.wantNotified)
			}
		})
	}
}

// severanceS1InUHDOnly is Severance with season 1 complete, but only in 4K,
// and season 2 partly present in HD.
func severanceS1InUHDOnly() *fakePresence {
	presence := severanceInLibrary()
	presence.uhdSeasons = map[string][]int{fakePresenceContentID(MediaTypeSeries, 95396): {1}}
	return presence
}

func seasonQualityService(store *fakeStore) *Service {
	svc := seasonService(store, severanceS1InUHDOnly())
	svc.SetEntitlementResolver(userCeilings{standardUser: "1080p"})
	store.settings.RequestsEnabled = true
	return svc
}

func TestDetailSeasonsCountOnlyVersionsTheViewerMayPlay(t *testing.T) {
	for _, tc := range []struct {
		name string
		user int
		want Availability
	}{
		{"standard viewer", standardUser, AvailabilityMissing},
		{"unlimited viewer", unlimitedUser, AvailabilityAvailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := seasonQualityService(newFakeStore())
			detail, err := svc.GetDetail(context.Background(), testViewer(tc.user), MediaTypeSeries, 95396)
			if err != nil {
				t.Fatalf("GetDetail: %v", err)
			}
			i := slices.IndexFunc(detail.Seasons, func(season RequestSeason) bool { return season.Number == 1 })
			if i < 0 {
				t.Fatalf("seasons = %+v, want season 1", detail.Seasons)
			}
			if got := detail.Seasons[i].Availability; got != tc.want {
				t.Fatalf("season 1 availability = %q, want %q", got, tc.want)
			}
		})
	}
}

// A router's word that a season request finished stands only once its seasons
// are complete in versions the requester may play.
func TestPluginCompletionOfASeasonRequestFollowsTheRequesterCeiling(t *testing.T) {
	for _, tc := range []struct {
		name string
		user int
		want bool
	}{
		{"standard requester", standardUser, false},
		{"unlimited requester", unlimitedUser, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := seasonQualityService(newFakeStore())
			stands, err := svc.pluginCompletionStands(context.Background(), Request{ID: "r1", MediaType: MediaTypeSeries, TMDBID: 95396,
				Seasons: []int{1}, RequestedByUserID: tc.user, RequestedByProfileID: "profile-1"})
			if err != nil {
				t.Fatal(err)
			}
			if stands != tc.want {
				t.Fatalf("completion stands = %v, want %v", stands, tc.want)
			}
		})
	}
}

// A router's word that a movie completed stands for a Standard requester only
// once a version they may play is in, or while the library holds no copy at
// all: a 4K copy already there says nothing about the HD one they asked for.
func TestPluginCompletionOfAMovieFollowsTheRequesterCeiling(t *testing.T) {
	inHD := &fakePresence{available: map[MediaType]map[int]bool{MediaTypeMovie: {603: true}}}
	for _, tc := range []struct {
		name     string
		user     int
		presence *fakePresence
		want     bool
	}{
		{"standard requester, movie held only in 4K", standardUser, uhdOnlyMovie(), false},
		{"standard requester, movie in HD", standardUser, inHD, true},
		{"standard requester, movie not in the library", standardUser, &fakePresence{}, true},
		{"unlimited requester, movie held only in 4K", unlimitedUser, uhdOnlyMovie(), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := qualityTestService(newFakeStore(), tc.presence, &fakeTMDBClient{})
			stands, err := svc.pluginCompletionStands(context.Background(), Request{ID: "r1", MediaType: MediaTypeMovie, TMDBID: 603,
				RequestedByUserID: tc.user, RequestedByProfileID: "profile-1"})
			if err != nil {
				t.Fatal(err)
			}
			if stands != tc.want {
				t.Fatalf("completion stands = %v, want %v", stands, tc.want)
			}
		})
	}
}

// The hold covers only the version a Standard requester asked for: with dual
// quality forced, the 4K target's completion stands, because the 4K copy is
// what that target asked for.
func TestPluginCompletionOfAForcedUHDTargetStands(t *testing.T) {
	for _, tc := range []struct {
		name string
		req  Request
		svc  func(*fakeStore) *Service
	}{
		{"movie held only in 4K", Request{MediaType: MediaTypeMovie, TMDBID: 603, Title: "The Matrix"},
			func(store *fakeStore) *Service { return qualityTestService(store, uhdOnlyMovie(), &fakeTMDBClient{}) }},
		{"season held only in 4K", Request{MediaType: MediaTypeSeries, TMDBID: 95396, Title: "Severance", Seasons: []int{1}},
			seasonQualityService},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newFakeStore()
			store.integrations = []Integration{routerInst("router-1")}
			router := &fakeRouterProvider{seasonCapable: map[int]bool{1: true}, targetsOverride: []RouterTarget{
				{Quality: Quality1080p, ConnectionID: "router-1", ExternalID: "hd", Status: StatusCompleted},
				{Quality: Quality2160p, ConnectionID: "router-1", ExternalID: "uhd", Status: StatusCompleted},
			}}
			svc := tc.svc(store)
			store.settings.ForceDualQuality = true
			svc.SetRouterProvider(router)
			req := tc.req
			req.ID, req.Status, req.Outcome = "r1", StatusApproved, OutcomeActive
			req.RequestedByUserID, req.RequestedByProfileID = standardUser, "profile-1"
			store.requests["r1"] = &req

			if _, err := svc.submitApprovedRequest(context.Background(), req, Viewer{UserID: unlimitedUser, IsAdmin: true}, nil); err != nil {
				t.Fatal(err)
			}
			targets, _ := store.ListTargets(context.Background(), "r1")
			got := map[Quality]Status{}
			for _, target := range targets {
				got[target.Quality] = target.Status
			}
			if got[Quality1080p] != StatusQueued || got[Quality2160p] != StatusCompleted {
				t.Fatalf("target statuses = %v, want HD queued and 4K completed", got)
			}
		})
	}
}

// A Standard requester's request for a season held only in 4K is sent to the
// download server rather than left waiting on the 4K copy.
func TestSeasonRequestHeldOnlyIn4KIsSentForAStandardRequester(t *testing.T) {
	store := newFakeStore()
	store.settings.GlobalAutoApprovalEnabled = true
	store.integrations = []Integration{routerInst("router-1")}
	svc := seasonQualityService(store)
	router := &fakeRouterProvider{seasonCapable: map[int]bool{1: true}}
	svc.SetRouterProvider(router)

	if _, err := svc.CreateRequest(context.Background(), testViewer(standardUser), CreateRequestInput{
		MediaType: MediaTypeSeries, TMDBID: 95396, Title: "Severance", Seasons: []int{1},
	}); err != nil {
		t.Fatalf("CreateRequest: %v", err)
	}
	if len(router.gotDescriptors) != 1 {
		t.Fatalf("fulfill calls = %d, want 1", len(router.gotDescriptors))
	}
}

// A request list links a request to the library item, and counts its
// seasons, by the versions its requester may play.
func TestRequestListFollowsTheRequesterCeiling(t *testing.T) {
	for _, tc := range []struct {
		name     string
		user     int
		wantLink bool
		wantHave int
	}{
		{"standard requester", standardUser, false, 0},
		{"unlimited requester", unlimitedUser, true, 9},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newFakeStore()
			movie := &Request{ID: "m1", MediaType: MediaTypeMovie, TMDBID: 603, Status: StatusPending, Outcome: OutcomeActive,
				RequestedByUserID: tc.user, RequestedByProfileID: "profile-1"}
			series := &Request{ID: "s1", MediaType: MediaTypeSeries, TMDBID: 95396, Status: StatusPending, Outcome: OutcomeActive,
				Seasons: []int{1}, RequestedByUserID: tc.user, RequestedByProfileID: "profile-1"}
			store.mine = []*Request{movie, series}
			presence := severanceS1InUHDOnly()
			presence.available[MediaTypeMovie] = map[int]bool{603: true}
			presence.uhdOnly = map[MediaType]map[int]bool{MediaTypeMovie: {603: true}}
			svc := seasonService(store, presence)
			svc.SetEntitlementResolver(userCeilings{standardUser: "1080p"})
			store.settings.RequestsEnabled = true

			reqs, err := svc.ListMine(context.Background(), testViewer(tc.user), ListFilter{})
			if err != nil {
				t.Fatalf("ListMine: %v", err)
			}
			byID := map[string]*Request{}
			for _, r := range reqs {
				byID[r.ID] = r
			}
			if linked := byID["m1"].LibraryContentID != ""; linked != tc.wantLink {
				t.Fatalf("movie library content id = %q, want linked=%v", byID["m1"].LibraryContentID, tc.wantLink)
			}
			progress := byID["s1"].SeasonProgress
			if len(progress) != 1 || progress[0].Have != tc.wantHave {
				t.Fatalf("season progress = %+v, want season 1 with %d episodes", progress, tc.wantHave)
			}
		})
	}
}

func TestWatchlistStatesFollowTheViewerCeiling(t *testing.T) {
	for _, tc := range []struct {
		name            string
		user            int
		wantRequestable bool
	}{
		{"standard viewer may request it", standardUser, true},
		{"unlimited viewer has it", unlimitedUser, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			service := qualityTestService(newFakeStore(), uhdOnlyMovie(), &fakeTMDBClient{})
			states, err := service.WatchlistRequestStates(context.Background(), testViewer(tc.user),
				[]WatchlistTitle{{MediaType: MediaTypeMovie, TMDBID: 603, Title: "The Matrix"}})
			if err != nil {
				t.Fatalf("WatchlistRequestStates: %v", err)
			}
			state := states[WatchlistKey{MediaType: MediaTypeMovie, TMDBID: 603}]
			if state.Requestable != tc.wantRequestable {
				t.Fatalf("state = %+v, want requestable=%v", state, tc.wantRequestable)
			}
		})
	}
}

// A playback-quality lookup that fails never fails a viewer's read, which
// counts every version, and never completes a request on a guess.
func TestUnreadableCeilingKeepsReadsAndDefersCompletion(t *testing.T) {
	client := &fakeTMDBClient{page: &tmdb.MediaPage{Page: 1, TotalPages: 1, TotalResults: 1,
		Results: []tmdb.MediaResult{{ID: 603, MediaType: "movie", Title: "The Matrix", Year: 1999}}}}
	store := newFakeStore()
	req := &Request{ID: "r1", MediaType: MediaTypeMovie, TMDBID: 603, Status: StatusPending, Outcome: OutcomeActive,
		RequestedByUserID: standardUser, RequestedByProfileID: "profile-1"}
	store.requests["r1"] = req
	store.waiting = []*Request{req}
	service := qualityTestService(store, uhdOnlyMovie(), client)
	service.SetEntitlementResolver(failingCeiling{})

	page, err := service.Search(context.Background(), testViewer(standardUser), "matrix", MediaTypeMovie, 1)
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if page.Results[0].Availability != AvailabilityAvailable {
		t.Fatalf("availability = %q, want available (every version counts)", page.Results[0].Availability)
	}
	if _, err := service.ReconcileRequests(context.Background(), 10); err != nil {
		t.Fatalf("ReconcileRequests: %v", err)
	}
	if store.requests["r1"].Status == StatusCompleted {
		t.Fatal("request completed while its requester's ceiling was unreadable")
	}
}

// Every request's IDs reach the presence lookup: a series the library matches
// only by a TVDB ID one request of the title carries completes both requests,
// not only the one that happens to be checked first.
func TestLibraryCompletionUsesEveryRequestsProviderIDs(t *testing.T) {
	store := newFakeStore()
	tvdbID := 371980
	first := &Request{ID: "r1", MediaType: MediaTypeSeries, TMDBID: 95396, Status: StatusPending, Outcome: OutcomeActive,
		RequestedByUserID: unlimitedUser, RequestedByProfileID: "profile-1"}
	second := &Request{ID: "r2", MediaType: MediaTypeSeries, TMDBID: 95396, TVDBID: &tvdbID, Status: StatusPending, Outcome: OutcomeActive,
		RequestedByUserID: unlimitedUser, RequestedByProfileID: "profile-2"}
	store.requests["r1"], store.requests["r2"] = first, second
	store.waiting = []*Request{first, second}
	presence := &fakePresence{byTVDB: map[MediaType]map[int]int{MediaTypeSeries: {tvdbID: 95396}}}
	service := qualityTestService(store, presence, &fakeTMDBClient{})

	if _, err := service.ReconcileRequests(context.Background(), 10); err != nil {
		t.Fatalf("ReconcileRequests: %v", err)
	}
	for _, id := range []string{"r1", "r2"} {
		if store.requests[id].Status != StatusCompleted {
			t.Fatalf("%s status = %q, want completed", id, store.requests[id].Status)
		}
	}
}

// deletedProfileCeilings resolves account ceilings and reports the profile
// "deleted" as gone, as the access resolver does after a household deletes it.
type deletedProfileCeilings map[int]string

func (c deletedProfileCeilings) MaxPlaybackQuality(_ context.Context, userID int, profileID string) (string, error) {
	if profileID == "deleted" {
		return "", access.ErrProfileNotFound
	}
	return c[userID], nil
}

// A request outlives a deleted profile: it is judged by its account's
// playback-quality limit, so it still completes, rather than waiting forever.
func TestRequestOfADeletedProfileFollowsItsAccountCeiling(t *testing.T) {
	for _, tc := range []struct {
		name          string
		user          int
		wantCompleted bool
	}{
		{"standard account keeps waiting for a version it may play", standardUser, false},
		{"unlimited account completes", unlimitedUser, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newFakeStore()
			req := &Request{ID: "r1", MediaType: MediaTypeMovie, TMDBID: 603, Status: StatusPending, Outcome: OutcomeActive,
				RequestedByUserID: tc.user, RequestedByProfileID: "deleted"}
			store.requests["r1"] = req
			store.waiting = []*Request{req}
			service := qualityTestService(store, uhdOnlyMovie(), &fakeTMDBClient{})
			service.SetEntitlementResolver(deletedProfileCeilings{standardUser: "1080p"})

			if _, err := service.ReconcileRequests(context.Background(), 10); err != nil {
				t.Fatalf("ReconcileRequests: %v", err)
			}
			if got := store.requests["r1"].Status == StatusCompleted; got != tc.wantCompleted {
				t.Fatalf("status = %q, want completed=%v", store.requests["r1"].Status, tc.wantCompleted)
			}
		})
	}
}

// Presence never retires a Standard requester's stalled download off a 4K
// copy: the HD version it waits on has not arrived.
func TestStalledTargetRetirementFollowsTheRequesterCeiling(t *testing.T) {
	for _, tc := range []struct {
		name        string
		user        int
		wantRetired bool
	}{
		{"standard requester keeps the target", standardUser, false},
		{"unlimited requester retires it", unlimitedUser, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Date(2026, 7, 25, 12, 0, 0, 0, time.UTC)
			store := newFakeStore()
			req := &Request{ID: "r1", MediaType: MediaTypeMovie, TMDBID: 603, Status: StatusQueued, Outcome: OutcomeActive,
				RequestedByUserID: tc.user, RequestedByProfileID: "profile-1"}
			store.requests["r1"] = req
			store.candidates = []*Request{req}
			if _, err := store.CreateTarget(context.Background(), Target{
				RequestID: "r1", IntegrationID: "router-1", IntegrationKind: "radarr",
				Quality: Quality1080p, Status: StatusQueued, ExternalID: "123", ExternalStatus: "queued",
				UpdatedAt: now.Add(-48 * time.Hour),
			}); err != nil {
				t.Fatalf("seed target: %v", err)
			}
			service := qualityTestService(store, uhdOnlyMovie(), &fakeTMDBClient{})
			service.Now = func() time.Time { return now }

			if _, err := service.ReconcileRequests(context.Background(), 10); err != nil {
				t.Fatalf("ReconcileRequests: %v", err)
			}
			targets, _ := store.ListTargets(context.Background(), "r1")
			if retired := targets[0].Status == StatusCompleted; retired != tc.wantRetired {
				t.Fatalf("target = %+v, want retired=%v", targets[0], tc.wantRetired)
			}
		})
	}
}

// profileCeilings is an entitlement resolver with a ceiling per profile.
type profileCeilings map[string]string

func (c profileCeilings) MaxPlaybackQuality(_ context.Context, _ int, profileID string) (string, error) {
	return c[profileID], nil
}

// Two profiles of one account each see presence by their own limit, within
// one call as well: the parent's 4K copy is the kid profile's missing title.
func TestProfilesOfOneAccountSeePresenceByTheirOwnCeiling(t *testing.T) {
	client := &fakeTMDBClient{page: &tmdb.MediaPage{Page: 1, TotalPages: 1, TotalResults: 1,
		Results: []tmdb.MediaResult{{ID: 603, MediaType: "movie", Title: "The Matrix", Year: 1999}}}}
	service := qualityTestService(newFakeStore(), uhdOnlyMovie(), client)
	service.SetEntitlementResolver(profileCeilings{"kid": "1080p"})
	ctx := withPolicyCache(context.Background())

	for _, tc := range []struct {
		profile string
		want    Availability
	}{
		{"parent", AvailabilityAvailable},
		{"kid", AvailabilityMissing},
	} {
		page, err := service.Search(ctx, Viewer{UserID: unlimitedUser, ProfileID: tc.profile}, "matrix", MediaTypeMovie, 1)
		if err != nil {
			t.Fatalf("Search as %s: %v", tc.profile, err)
		}
		if got := page.Results[0].Availability; got != tc.want {
			t.Fatalf("%s sees %q, want %q", tc.profile, got, tc.want)
		}
	}
}

// A mutation response keeps the library link it found when the season counts
// that follow cannot be read: the mutation committed, so the response shows
// as much of the library state as was read.
func TestMutationResponseKeepsTheLibraryLinkWhenSeasonCountsFail(t *testing.T) {
	presence := severanceInLibrary()
	presence.seasonErr = errors.New("season counts timed out")
	svc := seasonService(newFakeStore(), presence)
	req := &Request{ID: "r1", MediaType: MediaTypeSeries, TMDBID: 95396, Seasons: []int{2},
		RequestedByUserID: unlimitedUser, Status: StatusApproved, Outcome: OutcomeActive}

	got := svc.withLibraryContent(context.Background(), req)
	if want := fakePresenceContentID(MediaTypeSeries, 95396); got.LibraryContentID != want {
		t.Fatalf("library_content_id = %q, want %q", got.LibraryContentID, want)
	}
	if got.SeasonProgress != nil {
		t.Fatalf("season progress = %+v, want none after the failed read", got.SeasonProgress)
	}
}

// A watchlist title a quota held back is requested on a later run once room
// frees up, judged by the requester's playback quality limit: a copy that
// arrived only in 4K meanwhile leaves the title requestable for someone
// limited to Standard, and nothing to request for anyone else.
func TestQueuedWatchlistRetryFollowsTheRequesterCeiling(t *testing.T) {
	for _, tc := range []struct {
		name string
		user int
		want bool
	}{
		{"standard requester", standardUser, true},
		{"unlimited requester", unlimitedUser, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newFakeStore()
			store.settings.WatchlistRequests = true
			store.trackActive = true
			svc := qualityTestService(store, uhdOnlyMovie(), &fakeTMDBClient{})
			queued := []WatchlistTitle{{MediaType: MediaTypeMovie, TMDBID: 603, Title: "The Matrix", Year: 1999}}
			if err := svc.RequestQueuedWatchlistTitles(context.Background(), testViewer(tc.user), queued); err != nil {
				t.Fatalf("RequestQueuedWatchlistTitles: %v", err)
			}
			req := store.active[MediaTypeMovie][603]
			if got := req != nil && req.Source == SourceWatchlist; got != tc.want {
				t.Fatalf("watchlist request made = %v (%+v), want %v", got, req, tc.want)
			}
		})
	}
}

// A retry resends only the failed HD tier. Even when the delivered 4K
// season is above the requester's limit, the new backend must take seasons.
func TestSeasonRetryRequiresSeasonSupportAfterForced4KDelivery(t *testing.T) {
	store := newFakeStore()
	store.settings.ForceDualQuality = true
	store.integrations = []Integration{routerInst("replacement")}
	req := &Request{ID: "r1", MediaType: MediaTypeSeries, TMDBID: 95396, Seasons: []int{1},
		Status: StatusApproved, Outcome: OutcomeActive, RequestedByUserID: standardUser, RequestedByProfileID: "p1"}
	store.requests[req.ID] = req
	for q, status := range map[Quality]Status{Quality1080p: StatusFailed, Quality2160p: StatusCompleted} {
		if _, err := store.CreateTarget(t.Context(), Target{RequestID: req.ID, Quality: q, Status: status}); err != nil {
			t.Fatal(err)
		}
	}
	presence := severanceS1InUHDOnly()
	presence.uhdOnly = map[MediaType]map[int]bool{MediaTypeSeries: {95396: true}}
	svc := seasonService(store, presence)
	router := &fakeRouterProvider{}
	svc.SetEntitlementResolver(userCeilings{standardUser: "1080p"})
	svc.SetRouterProvider(router)
	got, err := svc.submitApprovedRequest(t.Context(), *req, Viewer{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if router.fulfillCalls != 0 || got.NextSubmitAt == nil {
		t.Fatalf("got %d submissions and retry time %v, want a deferred retry", router.fulfillCalls, got.NextSubmitAt)
	}
}

// With HD delivered and 4K no longer requested, there is nothing to send.
// A replacement backend that cannot take seasons must not block settlement.
func TestSeasonRetryDropsUnwanted4KWithoutSubmitting(t *testing.T) {
	store := newFakeStore()
	store.integrations = []Integration{routerInst("replacement")}
	svc, router := newRoutedService(store)
	svc.SetEntitlementResolver(fixedCeiling{q: "1080p"})
	store.requests["r1"] = &Request{ID: "r1", MediaType: MediaTypeSeries, TMDBID: 95396, Seasons: []int{1}, Status: StatusQueued, Outcome: OutcomeFailed}
	store.targets = map[string][]Target{"r1": {
		{ID: 1, RequestID: "r1", Quality: Quality1080p, Status: StatusCompleted},
		{ID: 2, RequestID: "r1", Quality: Quality2160p, Status: StatusFailed},
	}}
	req, err := svc.Retry(t.Context(), Viewer{UserID: 1, IsAdmin: true}, "r1")
	if err != nil {
		t.Fatal(err)
	}
	if req.Status != StatusCompleted || req.Outcome != OutcomeActive || router.fulfillCalls != 0 {
		t.Fatalf("retry = %s/%s, submissions = %d, want completed/active without sending", req.Status, req.Outcome, router.fulfillCalls)
	}
}

func TestCreateNeedsQualityToRefuseAnExistingCopy(t *testing.T) {
	store := newFakeStore()
	svc := qualityTestService(store, uhdOnlyMovie(), &fakeTMDBClient{})
	svc.SetEntitlementResolver(failingCeiling{})
	input := CreateRequestInput{MediaType: MediaTypeMovie, TMDBID: 603, Title: "The Matrix"}
	_, err := svc.CreateRequest(t.Context(), testViewer(standardUser), input)
	if err == nil || errors.Is(err, ErrAlreadyAvailable) || len(store.created) != 0 {
		t.Fatalf("create = %v, rows = %d, want a transient lookup failure and no write", err, len(store.created))
	}
	svc.SetEntitlementResolver(userCeilings{standardUser: "1080p"})
	if _, err := svc.CreateRequest(t.Context(), testViewer(standardUser), input); err != nil {
		t.Fatalf("retry: %v", err)
	}
}

func TestFirstSeasonSubmissionRequiresSupportForAnExisting4KSeries(t *testing.T) {
	for _, routed := range []bool{false, true} {
		store := newFakeStore()
		store.integrations = []Integration{routerInst("series")}
		if routed {
			store.routes = []Route{{ID: "fallback", Enabled: true, IsFallback: true, MediaType: MediaTypeSeries, HD: RouteDestination{IntegrationID: "series"}}}
		}
		req := &Request{ID: "r1", MediaType: MediaTypeSeries, TMDBID: 95396, Seasons: []int{1},
			Status: StatusApproved, Outcome: OutcomeActive, RequestedByUserID: standardUser, RequestedByProfileID: "p1", RoutingFacts: capturedFacts(RoutingFacts{})}
		store.requests[req.ID] = req
		presence := severanceS1InUHDOnly()
		presence.uhdOnly = map[MediaType]map[int]bool{MediaTypeSeries: {95396: true}}
		svc := seasonService(store, presence)
		router := &fakeRouterProvider{}
		svc.SetEntitlementResolver(userCeilings{standardUser: "1080p"})
		svc.SetRouterProvider(router)
		got, err := svc.submitApprovedRequest(t.Context(), *req, Viewer{}, nil)
		if err != nil || router.fulfillCalls != 0 || got.Status != StatusApproved || got.SubmitAttempts != 0 {
			t.Errorf("routed=%v: %d submissions, request=%+v, err=%v, want approved without submitting", routed, router.fulfillCalls, got, err)
		}
		router.seasonCapable = map[int]bool{1: true}
		if _, err := svc.submitApprovedRequest(t.Context(), *req, Viewer{}, nil); err != nil || router.fulfillCalls != 1 {
			t.Errorf("routed=%v: capable router got %d submissions, err=%v", routed, router.fulfillCalls, err)
		}
	}
}

// A series held only above the viewer's limit can be requested only when every
// series server fetches seasons. Otherwise no server would ever be sent the
// request, so create refuses it without using quota and every surface agrees.
func TestSeriesHeldOnlyIn4KNeedsASeasonRouter(t *testing.T) {
	for _, capable := range []bool{false, true} {
		t.Run(fmt.Sprintf("season router %v", capable), func(t *testing.T) {
			store := newFakeStore()
			store.integrations = []Integration{routerInst("series")}
			presence := severanceS1InUHDOnly()
			presence.uhdOnly = map[MediaType]map[int]bool{MediaTypeSeries: {95396: true}}
			client := &fakeTMDBClient{detail: severanceDetail(), page: &tmdb.MediaPage{Page: 1, TotalPages: 1, TotalResults: 1,
				Results: []tmdb.MediaResult{{ID: 95396, MediaType: "tv", Title: "Severance"}}}}
			svc := qualityTestService(store, presence, client)
			svc.SetRouterProvider(&fakeRouterProvider{seasonCapable: map[int]bool{1: capable}})
			store.settings.WatchlistRequests = true
			viewer := testViewer(standardUser)
			check := func(surface string, state RequestState) {
				t.Helper()
				if state.Requestable != capable || (!capable && state.Reason != reasonAlreadyAvailable) {
					t.Errorf("%s = %+v, want requestable=%v", surface, state, capable)
				}
			}

			detail, err := svc.GetDetail(t.Context(), viewer, MediaTypeSeries, 95396)
			if err != nil {
				t.Fatal(err)
			}
			check("detail", detail.Request)
			page, err := svc.Search(t.Context(), viewer, "severance", MediaTypeSeries, 1)
			if err != nil {
				t.Fatal(err)
			}
			check("card", page.Results[0].Request)
			title := WatchlistTitle{MediaType: MediaTypeSeries, TMDBID: 95396, Title: "Severance", LibraryItem: true}
			states, err := svc.WatchlistRequestStates(t.Context(), viewer, []WatchlistTitle{title})
			if err != nil {
				t.Fatal(err)
			}
			check("watchlist title", states[WatchlistKey{MediaType: MediaTypeSeries, TMDBID: 95396}])
			if !capable {
				added, err := svc.RequestFromWatchlist(t.Context(), viewer, title)
				if err != nil {
					t.Fatal(err)
				}
				check("watchlist add", added)
			}
			_, err = svc.CreateRequest(t.Context(), viewer, CreateRequestInput{MediaType: MediaTypeSeries, TMDBID: 95396, Title: "Severance", Seasons: []int{1}})
			if capable && err != nil || !capable && !errors.Is(err, ErrAlreadyAvailable) {
				t.Errorf("create: %v", err)
			}
			if created := len(store.created) == 1; created != capable {
				t.Errorf("created %d requests, want one=%v", len(store.created), capable)
			}
		})
	}
}

// A server that counts the 4K copy it already has as the delivery never sends
// another. Its HD target fails once it was held for a day, so the request can
// be retried or closed, unless a playable copy arrived or this is the first
// time the server says so.
func TestHeldCompletionFailsOnceItIsStuck(t *testing.T) {
	now := time.Date(2026, 7, 25, 12, 0, 0, 0, time.UTC)
	movie := Request{MediaType: MediaTypeMovie, TMDBID: 603}
	season := Request{MediaType: MediaTypeSeries, TMDBID: 95396, Seasons: []int{1}}
	for _, tc := range []struct {
		name     string
		req      Request
		held     time.Duration
		reported string
		hdCopy   bool
		want     Status
	}{
		{"movie held for an hour", movie, time.Hour, "imported", false, StatusQueued},
		{"movie held for a day", movie, 25 * time.Hour, "imported", false, StatusFailed},
		{"season held for a day", season, 25 * time.Hour, "imported", false, StatusFailed},
		{"long download that just finished", movie, 25 * time.Hour, "queued", false, StatusQueued},
		{"playable copy arrived", movie, 25 * time.Hour, "imported", true, StatusCompleted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newFakeStore()
			store.integrations = []Integration{routerInst("router-1")}
			req := tc.req
			req.ID, req.Status, req.Outcome = "r1", StatusQueued, OutcomeActive
			req.RequestedByUserID, req.RequestedByProfileID = standardUser, "profile-1"
			store.requests["r1"] = &req
			store.candidates = []*Request{&req}
			if _, err := store.CreateTarget(t.Context(), Target{RequestID: "r1", IntegrationID: "router-1", Quality: Quality1080p,
				Status: StatusQueued, ExternalStatus: tc.reported, UpdatedAt: now.Add(-tc.held)}); err != nil {
				t.Fatal(err)
			}
			presence := severanceS1InUHDOnly()
			presence.available[MediaTypeMovie] = map[int]bool{603: true}
			presence.uhdOnly = map[MediaType]map[int]bool{MediaTypeMovie: {603: !tc.hdCopy}}
			svc := seasonService(store, presence)
			svc.Now = func() time.Time { return now }
			svc.SetEntitlementResolver(userCeilings{standardUser: "1080p"})
			svc.SetRouterProvider(&fakeRouterProvider{seasonCapable: map[int]bool{1: true}, statuses: []RouterTargetStatus{
				{Quality: Quality1080p, ConnectionID: "router-1", Status: StatusCompleted, ExternalStatus: "imported"}}})
			// A second pass must not fail a hold the first one just saw begin.
			for range 2 {
				if _, err := svc.ReconcileRequests(t.Context(), 10); err != nil {
					t.Fatal(err)
				}
			}
			targets, _ := store.ListTargets(t.Context(), "r1")
			if targets[0].Status != tc.want {
				t.Fatalf("target = %s, want %s", targets[0].Status, tc.want)
			}
		})
	}
}

// With 4K forced and the HD target failed, a 4K target its server never
// reports as done still closes on the 4K copy, or the HD one could not be
// retried.
func TestStalled4KTargetClosesForAStandardRequester(t *testing.T) {
	now := time.Date(2026, 7, 25, 12, 0, 0, 0, time.UTC)
	store := newFakeStore()
	store.settings.ForceDualQuality = true
	store.integrations = []Integration{routerInst("router-1")}
	req := &Request{ID: "r1", MediaType: MediaTypeMovie, TMDBID: 603, Status: StatusQueued, Outcome: OutcomeActive,
		RequestedByUserID: standardUser, RequestedByProfileID: "profile-1"}
	store.requests["r1"] = req
	store.candidates = []*Request{req}
	for q, status := range map[Quality]Status{Quality1080p: StatusFailed, Quality2160p: StatusQueued} {
		if _, err := store.CreateTarget(t.Context(), Target{RequestID: "r1", IntegrationID: "router-1", Quality: q, Status: status, UpdatedAt: now.Add(-25 * time.Hour)}); err != nil {
			t.Fatal(err)
		}
	}
	svc := qualityTestService(store, uhdOnlyMovie(), &fakeTMDBClient{})
	store.settings.ForceDualQuality = true
	svc.Now = func() time.Time { return now }
	if _, err := svc.ReconcileRequests(t.Context(), 10); err != nil {
		t.Fatal(err)
	}
	targets, _ := store.ListTargets(t.Context(), "r1")
	for _, target := range targets {
		if target.Quality == Quality2160p && target.Status != StatusCompleted {
			t.Fatalf("4K target = %s, want completed", target.Status)
		}
	}
}

// While the requester's limit cannot be read, an approved movie the library
// holds waits instead of being downloaded again; one it lacks is sent.
func TestUnreadableCeilingDefersSendingAHeldMovie(t *testing.T) {
	for _, tc := range []struct {
		name     string
		presence *fakePresence
		want     int
	}{
		{"held", uhdOnlyMovie(), 0},
		{"not in the library", &fakePresence{}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newFakeStore()
			store.integrations = []Integration{routerInst("router-1")}
			req := &Request{ID: "r1", MediaType: MediaTypeMovie, TMDBID: 603, Status: StatusApproved, Outcome: OutcomeActive,
				RequestedByUserID: standardUser, RequestedByProfileID: "profile-1"}
			store.requests["r1"] = req
			store.candidates = []*Request{req}
			svc := qualityTestService(store, tc.presence, &fakeTMDBClient{})
			svc.SetEntitlementResolver(failingCeiling{})
			router := &fakeRouterProvider{}
			svc.SetRouterProvider(router)
			if _, err := svc.ReconcileRequests(t.Context(), 10); err != nil {
				t.Fatal(err)
			}
			if router.fulfillCalls != tc.want {
				t.Fatalf("submissions = %d, want %d", router.fulfillCalls, tc.want)
			}
		})
	}
}

// Without seasons from TMDB, a request naming none cannot become a whole-series
// request for a series held above the limit: one episode would fulfill it.
func TestSeriesHeldOnlyIn4KIsNotRequestedWholeWithoutSeasons(t *testing.T) {
	for name, detail := range map[string]*tmdb.MediaDetail{
		"TMDB is down":           nil,
		"TMDB lists no air date": {ID: 95396, MediaType: "tv", Title: "Severance", Seasons: []tmdb.SeasonSummary{{Number: 1}}},
	} {
		t.Run(name, func(t *testing.T) {
			store := newFakeStore()
			presence := severanceS1InUHDOnly()
			presence.uhdOnly = map[MediaType]map[int]bool{MediaTypeSeries: {95396: true}}
			svc := qualityTestService(store, presence, &fakeTMDBClient{detail: detail})
			_, err := svc.CreateRequest(t.Context(), testViewer(standardUser), CreateRequestInput{MediaType: MediaTypeSeries, TMDBID: 95396, Title: "Severance"})
			if !errors.Is(err, ErrAlreadyAvailable) || len(store.created) != 0 {
				t.Fatalf("create = %v with %d requests, want already available and none", err, len(store.created))
			}
		})
	}
}

// A server whose season support cannot be read must not fail a page that shows
// a series held above the viewer's limit. Creating a request still reports it.
func TestPagesSurviveUnreadableSeasonSupport(t *testing.T) {
	store := newFakeStore()
	store.integrations = []Integration{routerInst("series")}
	presence := severanceS1InUHDOnly()
	presence.uhdOnly = map[MediaType]map[int]bool{MediaTypeSeries: {95396: true}}
	svc := qualityTestService(store, presence, &fakeTMDBClient{detail: severanceDetail(), page: &tmdb.MediaPage{Page: 1, TotalPages: 1, TotalResults: 1,
		Results: []tmdb.MediaResult{{ID: 95396, MediaType: "tv", Title: "Severance"}}}})
	svc.SetRouterProvider(&fakeRouterProvider{featuresErr: errors.New("capability unreadable")})
	viewer := testViewer(standardUser)
	page, err := svc.Search(t.Context(), viewer, "severance", MediaTypeSeries, 1)
	if err != nil {
		t.Fatal(err)
	}
	detail, err := svc.GetDetail(t.Context(), viewer, MediaTypeSeries, 95396)
	if err != nil {
		t.Fatal(err)
	}
	if page.Results[0].Request.Requestable || detail.Request.Requestable {
		t.Fatal("offered a request no server is known to take")
	}
	if _, err := svc.CreateRequest(t.Context(), viewer, CreateRequestInput{MediaType: MediaTypeSeries, TMDBID: 95396, Title: "Severance", Seasons: []int{1}}); err == nil || errors.Is(err, ErrAlreadyAvailable) {
		t.Fatalf("create = %v, want the lookup failure", err)
	}
}
