package requests

import (
	"context"
	"fmt"
	"testing"
)

// requestPageAnswer is what a client's series request page offers for one
// season (web/src/lib/mediaRequests.ts seasonRequestable, gated like
// useMissingSeasonsRequestable): Requested when the active request covers the
// season, Request when the title is requestable and the season is neither
// complete nor requested, nothing otherwise.
func requestPageAnswer(t *testing.T, svc *Service, viewer Viewer, season int) SeasonRequestStateKind {
	t.Helper()
	ctx := context.Background()
	status, err := svc.GetFeatureStatus(ctx, viewer)
	if err != nil {
		t.Fatalf("GetFeatureStatus: %v", err)
	}
	allowed, err := svc.RequestCapabilityAllowed(ctx, viewer)
	if err != nil {
		t.Fatalf("RequestCapabilityAllowed: %v", err)
	}
	if !status.RequestsEnabled || !allowed || !status.MissingSeasonsRequestable {
		return SeasonRequestNone
	}
	detail, err := svc.GetDetail(ctx, viewer, MediaTypeSeries, 95396)
	if err != nil {
		return SeasonRequestNone
	}
	for _, s := range detail.Seasons {
		if s.Number != season {
			continue
		}
		if s.Requested {
			return SeasonRequestRequested
		}
		if detail.Request.Requestable && s.Availability != AvailabilityAvailable {
			return SeasonRequestRequestable
		}
	}
	return SeasonRequestNone
}

func severanceSeasonTitle(season int) SeasonRequestTitle {
	year := 2022
	return SeasonRequestTitle{SeriesContentID: fakePresenceContentID(MediaTypeSeries, 95396), TMDBID: 95396, Title: "Severance", Year: &year, Season: season}
}

func season1OnlyIn4K() *fakePresence {
	p := severanceInLibrary()
	p.uhdSeasons = map[string][]int{fakePresenceContentID(MediaTypeSeries, 95396): {1}}
	return p
}

// The season request state a season page reads answers exactly what the
// series request page offers for that season, without asking TMDB.
func TestSeasonRequestStateMatchesTheSeriesRequestPage(t *testing.T) {
	cases := []struct {
		name     string
		setup    func(*fakeStore)
		presence func() *fakePresence
		quality  string
	}{
		{name: "in library, nothing requested", presence: severanceInLibrary},
		{name: "not in library", presence: func() *fakePresence { return &fakePresence{} }},
		{name: "season 2 requested", presence: severanceInLibrary, setup: func(s *fakeStore) {
			s.active[MediaTypeSeries][95396] = &Request{ID: "r1", MediaType: MediaTypeSeries, TMDBID: 95396, Title: "Severance", Seasons: []int{2}, Status: StatusPending, RequestedByUserID: 2}
		}},
		{name: "whole series requested", presence: severanceInLibrary, setup: func(s *fakeStore) {
			s.active[MediaTypeSeries][95396] = &Request{ID: "r1", MediaType: MediaTypeSeries, TMDBID: 95396, Title: "Severance", Status: StatusPending, RequestedByUserID: 2}
		}},
		{name: "requests disabled", presence: severanceInLibrary, setup: func(s *fakeStore) {
			s.settings.RequestsEnabled = false
		}},
		{name: "season 1 only in 4K, Standard viewer", presence: season1OnlyIn4K, quality: "1080p"},
		{name: "season 1 only in 4K, unlimited viewer", presence: season1OnlyIn4K},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := newFakeStore()
			if tc.setup != nil {
				tc.setup(store)
			}
			presence := tc.presence()
			svc := seasonService(store, presence)
			svc.SetEntitlementResolver(userCeilings{1: tc.quality})
			tmdbClient := svc.tmdb.(*fakeTMDBClient)
			for _, season := range []int{0, 1, 2, 3} {
				want := requestPageAnswer(t, svc, testViewer(1), season)
				tmdbClient.detailCalls, tmdbClient.externalIDCalls = 0, nil
				got, err := svc.SeasonRequestState(context.Background(), testViewer(1), severanceSeasonTitle(season))
				if err != nil {
					t.Fatalf("season %d: SeasonRequestState: %v", season, err)
				}
				if got.State != want {
					t.Errorf("season %d: state = %q, request page offers %q", season, got.State, want)
				}
				if tmdbClient.detailCalls != 0 || len(tmdbClient.externalIDCalls) != 0 {
					t.Errorf("season %d: asked TMDB (%d detail, %d external ID calls)", season, tmdbClient.detailCalls, len(tmdbClient.externalIDCalls))
				}
			}
		})
	}
}

// A requestable season carries the create body that requests exactly it.
func TestSeasonRequestStateCarriesTheSeasonRequest(t *testing.T) {
	svc := seasonService(newFakeStore(), severanceInLibrary())
	tvdb := 371980
	title := severanceSeasonTitle(2)
	title.TVDBID, title.IMDbID = &tvdb, "tt11280740"
	got, err := svc.SeasonRequestState(context.Background(), testViewer(1), title)
	if err != nil {
		t.Fatalf("SeasonRequestState: %v", err)
	}
	if got.State != SeasonRequestRequestable || got.Request == nil {
		t.Fatalf("state = %q, request = %v; want requestable with a request", got.State, got.Request)
	}
	req := got.Request
	if req.MediaType != MediaTypeSeries || req.TMDBID != 95396 || req.Title != "Severance" ||
		req.Year == nil || *req.Year != 2022 || req.TVDBID == nil || *req.TVDBID != tvdb ||
		req.IMDbID != "tt11280740" || fmt.Sprint(req.Seasons) != "[2]" {
		t.Fatalf("request = %+v", *req)
	}

	// A title still has a follow target when its episode order no longer
	// permits a request for this season number.
	title.Order.Renumbered = true
	got, err = svc.SeasonRequestState(t.Context(), testViewer(1), title)
	if err != nil || got.State != SeasonRequestNone || got.Request != nil {
		t.Fatalf("renumbered: state = %q, request = %v, err = %v; want none", got.State, got.Request, err)
	}
	title.Order.Renumbered = false

	// Without a TMDB ID nothing can be requested.
	title.TMDBID = 0
	got, err = svc.SeasonRequestState(context.Background(), testViewer(1), title)
	if err != nil || got.State != SeasonRequestNone || got.Request != nil {
		t.Fatalf("no TMDB ID: state = %q, request = %v, err = %v; want none", got.State, got.Request, err)
	}
}

// A profile with an age-rating limit gets nothing from the season read: the
// read cannot check the title's certification without TMDB, and a request
// above the limit would be refused.
func TestSeasonRequestStateOffersNothingUnderAnAgeRatingLimit(t *testing.T) {
	svc := seasonService(newFakeStore(), severanceInLibrary())
	svc.SetEntitlementResolver(ratedCeiling{rating: "TV-14"})
	got, err := svc.SeasonRequestState(context.Background(), testViewer(1), severanceSeasonTitle(2))
	if err != nil || got.State != SeasonRequestNone || got.Request != nil {
		t.Fatalf("state = %q, request = %v, err = %v; want none", got.State, got.Request, err)
	}

	svc.SetEntitlementResolver(ratedCeiling{})
	got, err = svc.SeasonRequestState(context.Background(), testViewer(1), severanceSeasonTitle(2))
	if err != nil || got.State != SeasonRequestRequestable {
		t.Fatalf("no limit: state = %q, err = %v; want requestable", got.State, err)
	}
}

// A requested season says, as the series request page does, whether the
// viewer made the request and whether they follow it, so a season page can
// offer following someone else's request.
func TestSeasonRequestStateSaysWhoRequestedAndWhoFollows(t *testing.T) {
	requester, other := testViewer(2), testViewer(1)
	cases := []struct {
		name          string
		viewer        Viewer
		follow        bool
		wantRequester bool
		wantFollowing bool
	}{
		{name: "the requester", viewer: requester, wantRequester: true, wantFollowing: true},
		{name: "another profile", viewer: other},
		{name: "another profile that follows", viewer: other, follow: true, wantFollowing: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := newFakeStore()
			store.active[MediaTypeSeries][95396] = &Request{ID: "r1", MediaType: MediaTypeSeries, TMDBID: 95396, Title: "Severance", Seasons: []int{2}, Status: StatusPending, RequestedByUserID: 2, RequestedByProfileID: "profile-1"}
			if tc.follow {
				store.seedFollow(MediaTypeSeries, 95396, tc.viewer)
			}
			svc := seasonService(store, severanceInLibrary())
			got, err := svc.SeasonRequestState(context.Background(), tc.viewer, severanceSeasonTitle(2))
			if err != nil {
				t.Fatalf("SeasonRequestState: %v", err)
			}
			if got.State != SeasonRequestRequested || got.RequestedByViewer != tc.wantRequester || got.Following != tc.wantFollowing || got.TMDBID != 95396 {
				t.Fatalf("got %+v; want requested, requested_by_viewer=%v, following=%v, tmdb 95396", got, tc.wantRequester, tc.wantFollowing)
			}
			detail, err := svc.GetDetail(context.Background(), tc.viewer, MediaTypeSeries, 95396)
			if err != nil {
				t.Fatalf("GetDetail: %v", err)
			}
			if detail.Request.RequestedByViewer != got.RequestedByViewer || detail.Request.Following != got.Following {
				t.Fatalf("request page says requested_by_viewer=%v following=%v; season read %+v", detail.Request.RequestedByViewer, detail.Request.Following, got)
			}
		})
	}
}

type readOnlySeasonPresence struct {
	*fakePresence
	t *testing.T
}

func (p readOnlySeasonPresence) Lookup(ctx context.Context, kind MediaType, candidates []PresenceCandidate, quality string) (map[int]PresenceMatch, error) {
	if presenceBackfillAllowed(ctx) {
		p.t.Fatal("season state allowed a provider ID write")
	}
	return p.fakePresence.Lookup(ctx, kind, candidates, quality)
}

func TestSeasonRequestStateCountsTheCopyUsedByCreate(t *testing.T) {
	svc := seasonService(newFakeStore(), severanceInLibrary())
	svc.presence = readOnlySeasonPresence{severanceInLibrary(), t}
	title := severanceSeasonTitle(1)
	title.SeriesContentID = "other-copy"
	got, err := svc.SeasonRequestState(t.Context(), testViewer(1), title)
	if err != nil || got.State != SeasonRequestNone {
		t.Fatalf("season complete on the copy used by create: state = %q, err = %v", got.State, err)
	}
}
