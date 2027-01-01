package requests

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/metadata/tmdb"
	"github.com/Silo-Server/silo-server/internal/recommendations"
	"github.com/Silo-Server/silo-server/internal/requests/discoverrows"
)

// layoutStore is a fakeStore with a stored Discover layout.
type layoutStore struct {
	*fakeStore
	rows []discoverrows.Row
}

func (s *layoutStore) GetDiscoverLayout(context.Context) (DiscoverLayout, error) {
	return DiscoverLayout{Rows: s.rows, Customized: true, Revision: 1}, nil
}

func (s *layoutStore) ReplaceDiscoverLayoutConditional(context.Context, []discoverrows.Row, int64) (DiscoverLayout, error) {
	return DiscoverLayout{}, errors.New("not used")
}

func (s *layoutStore) ResetDiscoverLayoutConditional(context.Context, int64) error {
	return errors.New("not used")
}

// rowsTMDB serves empty charts, or chartErr.
type rowsTMDB struct {
	certTMDBClient
	chartErr error
}

func (f *rowsTMDB) ChartPage(context.Context, tmdb.ChartParams, int) (*tmdb.MediaPage, error) {
	if f.chartErr != nil {
		return nil, f.chartErr
	}
	return &tmdb.MediaPage{Page: 1, TotalPages: 1}, nil
}

func (f *rowsTMDB) DiscoverPage(context.Context, string, tmdb.DiscoverParams, int) (*tmdb.MediaPage, error) {
	return &tmdb.MediaPage{Page: 1, TotalPages: 1}, nil
}

func newLayoutService(t *testing.T, rows []discoverrows.Row, client *rowsTMDB, presence *fakePresence, ceiling string) *Service {
	t.Helper()
	normalized, errs := discoverrows.NormalizeLayout(rows)
	if len(errs) > 0 {
		t.Fatalf("layout: %v", errs)
	}
	store := &layoutStore{fakeStore: newFakeStore(), rows: normalized}
	store.settings.RequestsEnabled = true
	if presence == nil {
		presence = &fakePresence{}
	}
	service := NewService(store, client, presence)
	service.SetEntitlementResolver(ratedCeiling{rating: ceiling})
	service.SetUserRepository(requestUserRepo{})
	return service
}

func resultIDs(results []MediaResult) []int {
	ids := make([]int, 0, len(results))
	for _, r := range results {
		ids = append(ids, r.TMDBID)
	}
	return ids
}

// The default layout leads with personal rows, which never fail; a TMDB
// outage must still fail the page so clients offer a retry.
func TestDiscoverRowsFailWhenEveryTMDBRowFails(t *testing.T) {
	outage := errors.New("tmdb down")
	service := newLayoutService(t, discoverrows.DefaultRows(), &rowsTMDB{chartErr: outage}, nil, "")
	if _, err := service.DiscoverRows(t.Context(), testViewer(1)); !errors.Is(err, outage) {
		t.Fatalf("err = %v, want the TMDB error", err)
	}
}

// failingRecommendations is a recommendations reader whose reads fail.
type failingRecommendations struct{ err error }

func (failingRecommendations) ExternalRecommendationsEnabled() bool { return true }

func (f failingRecommendations) ExternalRecommendations(context.Context, int, string, string, catalog.AccessFilter) ([]recommendations.ExternalRecommendation, error) {
	return nil, f.err
}

// A layout of recommended rows only must not answer an outage with an
// empty page.
func TestDiscoverRowsFailWhenEveryPersonalRowFails(t *testing.T) {
	outage := errors.New("database down")
	var rows []discoverrows.Row
	for _, row := range discoverrows.DefaultRows() {
		if row.Type == discoverrows.TypeRecommended {
			rows = append(rows, row)
		}
	}
	service := newLayoutService(t, rows, &rowsTMDB{}, nil, "")
	service.SetRecommendations(failingRecommendations{err: outage})
	if _, err := service.DiscoverRows(t.Context(), testViewer(1)); !errors.Is(err, outage) {
		t.Fatalf("err = %v, want the read error", err)
	}
}

type staticRecommendations struct {
	titles []recommendations.ExternalRecommendation
}

func (r staticRecommendations) ExternalRecommendations(context.Context, int, string, string, catalog.AccessFilter) ([]recommendations.ExternalRecommendation, error) {
	return r.titles, nil
}

func TestPersonalRowDropsDeclinedAndDemotesActiveRequests(t *testing.T) {
	row := discoverrows.Row{
		ID:            "recommended_movies",
		Type:          discoverrows.TypeRecommended,
		Title:         "Recommended movies for you",
		Enabled:       true,
		Limit:         20,
		HideAvailable: true,
		Recommended:   &discoverrows.RecommendedSpec{MediaType: "movie"},
	}
	normalized, errs := discoverrows.NormalizeLayout([]discoverrows.Row{row})
	if len(errs) > 0 {
		t.Fatal(errs)
	}
	viewer := testViewer(1)
	base := &layoutStore{fakeStore: newFakeStore(), rows: normalized}
	base.settings.RequestsEnabled = true
	// Title 101 has an active request; title 102 was declined only; title 103
	// has both an earlier declined request and an active request (active wins);
	// titles 104 and 105 are fresh.
	req101 := &Request{ID: "req-101", MediaType: MediaTypeMovie, TMDBID: 101, Status: StatusPending, Outcome: OutcomeActive}
	req103 := &Request{ID: "req-103", MediaType: MediaTypeMovie, TMDBID: 103, Status: StatusApproved, Outcome: OutcomeActive}
	base.requests[req101.ID] = req101
	base.requests[req103.ID] = req103
	base.active[MediaTypeMovie][101] = req101
	base.active[MediaTypeMovie][103] = req103
	for _, id := range []int{102, 103} {
		key := fmt.Sprintf("declined-%d", id)
		base.requests[key] = &Request{ID: key, MediaType: MediaTypeMovie, TMDBID: id, Outcome: OutcomeDeclined,
			RequestedByUserID: viewer.UserID, RequestedByProfileID: viewer.ProfileID}
	}
	svc := NewService(base, &rowsTMDB{}, &fakePresence{})
	svc.SetUserRepository(requestUserRepo{})
	var recs []recommendations.ExternalRecommendation
	for _, id := range []int{101, 102, 103, 104, 105} {
		recs = append(recs, recommendations.ExternalRecommendation{
			Key:   recommendations.ExternalTitleKey{MediaType: recommendations.ExternalMediaMovie, TMDBID: id},
			Title: fmt.Sprintf("Movie %d", id),
		})
	}
	svc.SetRecommendations(staticRecommendations{titles: recs})

	section, err := svc.DiscoverRow(t.Context(), viewer, "recommended_movies", 1)
	if err != nil {
		t.Fatal(err)
	}
	// Fresh titles (104, 105) lead in original order, active requests (101, 103)
	// follow in original order, and declined-only title 102 is dropped.
	if got := resultIDs(section.Results); !slices.Equal(got, []int{104, 105, 101, 103}) {
		t.Fatalf("ordered personal IDs = %v, want [104 105 101 103]", got)
	}
}

func (r staticRecommendations) ExternalRecommendationsEnabled() bool { return true }
