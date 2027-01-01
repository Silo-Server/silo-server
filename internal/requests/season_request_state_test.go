package requests

import (
	"context"
	"testing"
)

func severanceSeasonTitle(season int) SeasonRequestTitle {
	year := 2022
	return SeasonRequestTitle{SeriesContentID: fakePresenceContentID(MediaTypeSeries, 95396), TMDBID: 95396, Title: "Severance", Year: &year, Season: season}
}

// Creation refuses a season while the series has an open request under an ID
// TMDB replaced, so the season page must not offer it.
func TestSeasonRequestStateReadsStoredAliases(t *testing.T) {
	store := newFakeStore()
	store.active[MediaTypeSeries][95395] = &Request{
		ID: "r1", MediaType: MediaTypeSeries, TMDBID: 95395, Status: StatusPending, Outcome: OutcomeActive, Seasons: []int{2},
		RequestedByUserID: 2, RequestedByProfileID: "profile-1",
	}
	store.aliases = map[int][]int{95396: {95395}}
	svc := seasonService(store, severanceInLibrary())
	got, err := svc.SeasonRequestState(context.Background(), testViewer(1), severanceSeasonTitle(2))
	if err != nil || got.State != SeasonRequestRequested || got.TMDBID != 95396 || got.RequestedByViewer {
		t.Fatalf("state = %+v, err = %v; want requested by another account under the series' own id", got, err)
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
