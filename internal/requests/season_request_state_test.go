package requests

import (
	"context"
	"testing"
)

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
	svc := NewService(store, &fakeTMDBClient{}, presence)
	svc.SetPluginSupport(func(context.Context) (bool, bool, error) { return true, true, nil })
	svc.SetUserRepository(requestUserRepo{})
	return svc
}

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

func TestActiveRequestSystemOwnsMissingSeasonSupport(t *testing.T) {
	store := newFakeStore()
	svc := seasonService(store, severanceInLibrary())
	svc.SetEntitlementResolver(ratedCeiling{})
	active := false
	svc.SetPluginSupport(func(context.Context) (bool, bool, error) { return active, true, nil })
	for _, active = range []bool{false, true} {
		status, err := svc.GetFeatureStatus(t.Context(), testViewer(1))
		if err != nil || status.MissingSeasonsRequestable != active {
			t.Fatalf("active %v: status %+v, err %v", active, status, err)
		}
		got, err := svc.SeasonRequestState(t.Context(), testViewer(1), severanceSeasonTitle(2))
		if err != nil || (got.State == SeasonRequestRequestable) != active {
			t.Fatalf("active %v: state %+v, err %v", active, got, err)
		}
	}
}
