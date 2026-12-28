package requests

import (
	"context"
	"testing"
)

func severanceSeasonTitle(season int) SeasonRequestTitle {
	year := 2022
	return SeasonRequestTitle{SeriesContentID: fakePresenceContentID(MediaTypeSeries, 95396), TMDBID: 95396, Title: "Severance", Year: &year, Season: season}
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
