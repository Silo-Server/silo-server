package requests

import (
	"context"
	"errors"
	"fmt"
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
				if target.Quality == Quality1080p && target.LastError != msgOnlyAboveLimit {
					t.Errorf("submission lost the hold on the HD target: %q", target.LastError)
				}
			}
			if got[Quality1080p] != StatusQueued || got[Quality2160p] != StatusCompleted {
				t.Fatalf("target statuses = %v, want HD queued and 4K completed", got)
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
	svc, router := seasonService(store, severanceInLibrary()), &fakeRouterProvider{}
	svc.SetRouterProvider(router)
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
// another. Its HD target fails once a pass has seen the library hold only that
// copy for a day, so the request can be retried or closed. A delivery that is
// merely slow keeps its target.
func TestHeldCompletionFailsOnceItIsStuck(t *testing.T) {
	now := time.Date(2026, 7, 25, 12, 0, 0, 0, time.UTC)
	movie := Request{MediaType: MediaTypeMovie, TMDBID: 603}
	season := Request{MediaType: MediaTypeSeries, TMDBID: 95396, Seasons: []int{1}}
	for _, tc := range []struct {
		name     string
		req      Request
		since    time.Duration
		seenHeld bool
		hdCopy   bool
		reported Status
		want     Status
		wantHeld bool
	}{
		{"movie held for an hour", movie, time.Hour, true, false, StatusCompleted, StatusQueued, true},
		{"movie held for a day", movie, 25 * time.Hour, true, false, StatusCompleted, StatusFailed, true},
		{"playable copy arrives while router is silent", movie, time.Hour, true, true, "", StatusCompleted, false},
		{"router stops returning the held target", movie, 25 * time.Hour, true, false, "", StatusFailed, true},
		{"season held for a day", season, 25 * time.Hour, true, false, StatusCompleted, StatusFailed, true},
		// Its server said done with the same raw status before the hold began:
		// all through the download, or while the season was in no version yet.
		{"long download that just finished", movie, 25 * time.Hour, false, false, StatusCompleted, StatusQueued, true},
		{"4K season arrived after a day's wait", season, 25 * time.Hour, false, false, StatusCompleted, StatusQueued, true},
		{"playable copy arrived", movie, 25 * time.Hour, true, true, StatusCompleted, StatusCompleted, false},
		{"server took its report back", movie, 25 * time.Hour, true, false, StatusQueued, StatusQueued, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newFakeStore()
			store.integrations = []Integration{routerInst("router-1")}
			req := tc.req
			req.ID, req.Status, req.Outcome = "r1", StatusQueued, OutcomeActive
			req.RequestedByUserID, req.RequestedByProfileID = standardUser, "profile-1"
			store.requests["r1"] = &req
			store.candidates = []*Request{&req}
			target := Target{RequestID: "r1", IntegrationID: "router-1", Quality: Quality1080p,
				Status: StatusQueued, ExternalStatus: "imported", UpdatedAt: now.Add(-tc.since)}
			if tc.seenHeld {
				target.LastError = msgOnlyAboveLimit
			}
			if _, err := store.CreateTarget(t.Context(), target); err != nil {
				t.Fatal(err)
			}
			presence := severanceS1InUHDOnly()
			presence.available[MediaTypeMovie] = map[int]bool{603: true}
			presence.uhdOnly = map[MediaType]map[int]bool{MediaTypeMovie: {603: !tc.hdCopy}}
			svc := seasonService(store, presence)
			svc.Now = func() time.Time { return now }
			svc.SetEntitlementResolver(userCeilings{standardUser: "1080p"})
			router := &fakeRouterProvider{seasonCapable: map[int]bool{1: true}}
			if tc.reported != "" {
				router.statuses = []RouterTargetStatus{{Quality: Quality1080p, ConnectionID: "router-1", Status: tc.reported, ExternalStatus: "imported"}}
			}
			svc.SetRouterProvider(router)
			// A second pass must not fail a hold the first one just saw begin.
			for range 2 {
				if _, err := svc.ReconcileRequests(t.Context(), 10); err != nil {
					t.Fatal(err)
				}
			}
			targets, _ := store.ListTargets(t.Context(), "r1")
			if held := targets[0].LastError == msgOnlyAboveLimit; targets[0].Status != tc.want || held != tc.wantHeld {
				t.Fatalf("target = %s, reason %q, want %s with the reason: %v", targets[0].Status, targets[0].LastError, tc.want, tc.wantHeld)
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
		"no regular season":      {ID: 95396, MediaType: "tv", Title: "Severance"},
		"TMDB lists no air date": {ID: 95396, MediaType: "tv", Title: "Severance", Seasons: []tmdb.SeasonSummary{{Number: 1}}},
	} {
		t.Run(name, func(t *testing.T) {
			store := newFakeStore()
			presence := severanceS1InUHDOnly()
			presence.uhdOnly = map[MediaType]map[int]bool{MediaTypeSeries: {95396: true}}
			svc := qualityTestService(store, presence, &fakeTMDBClient{detail: detail})
			if detail != nil {
				got, err := svc.GetDetail(t.Context(), testViewer(standardUser), MediaTypeSeries, 95396)
				if err != nil {
					t.Fatal(err)
				}
				if got.Request.Requestable != (len(detail.Seasons) > 0) {
					t.Errorf("requestable with %d selectable seasons = %v", len(detail.Seasons), got.Request.Requestable)
				}
			}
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

// A completion can be reported exactly once while the library's season
// counts cannot be read. The next pass has no new status to apply.
func TestRecheckSingleCompletionAfterSeasonReadFailure(t *testing.T) {
	store := newFakeStore()
	req := Request{ID: "r1", MediaType: MediaTypeSeries, TMDBID: 95396, Seasons: []int{1}, Status: StatusDownloading, Outcome: OutcomeActive, RequestedByUserID: standardUser, RequestedByProfileID: "profile"}
	store.requests[req.ID] = &req
	target, err := store.CreateTarget(t.Context(), Target{RequestID: req.ID, Quality: Quality1080p, Status: StatusDownloading, UpdatedAt: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	presence := severanceInLibrary()
	presence.seasonErr = errors.New("season read failed")
	svc := qualityTestService(store, presence, &fakeTMDBClient{})
	_, err = svc.applyTargetStatuses(t.Context(), newCompletionCheck(req, nil), []Target{target}, []RouterTargetStatus{{Quality: Quality1080p, Status: StatusCompleted}})
	if !errors.Is(err, presence.seasonErr) {
		t.Fatalf("completion check returned %v", err)
	}
	presence.seasonErr = nil
	store.candidates = []*Request{&req}
	if _, err := svc.ReconcileRequests(t.Context(), 10); err != nil {
		t.Fatal(err)
	}
	targets, _ := store.ListTargets(t.Context(), req.ID)
	if targets[0].Status != StatusCompleted {
		t.Fatalf("target is %s after the season read recovered", targets[0].Status)
	}
}
