package requests

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/metadata/tmdb"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

type creditsTMDBClient struct {
	certTMDBClient
	credits []tmdb.PersonCredit
	err     error
	// gone lists titles TMDB answers 404 for.
	gone map[int]bool
}

func (f *creditsTMDBClient) GetCertification(ctx context.Context, mediaType string, id int) (string, error) {
	if f.gone[id] {
		return "", tmdb.ErrNotFound
	}
	return f.certTMDBClient.GetCertification(ctx, mediaType, id)
}

func (f *creditsTMDBClient) PersonCredits(context.Context, int) ([]tmdb.PersonCredit, error) {
	return f.credits, f.err
}

func newPersonTitlesService(client *creditsTMDBClient, held map[int]bool, ceiling string) *Service {
	store := newFakeStore()
	store.settings.RequestsEnabled = true
	service := NewService(store, client, &fakePresence{available: map[MediaType]map[int]bool{MediaTypeMovie: held}})
	service.SetUserRepository(requestUserRepo{})
	service.SetEntitlementResolver(ratedCeiling{rating: ceiling})
	service.SetGroupPolicyProvider(requestGroupProvider{group: &access.GroupPolicy{RequestsAllowed: true}})
	service.SetProfileStores(profileBlockStores{profiles: map[string]*userstore.Profile{
		"parent": {ID: "parent"},
		"kid":    {ID: "kid", RequestsBlocked: true},
	}})
	return service
}

// Following Next reads every title the library lacks once and in order,
// whatever the page size and however many held titles lie between them.
func TestPersonMissingTitlesPagesReadEveryTitleOnce(t *testing.T) {
	client := &creditsTMDBClient{}
	held := map[int]bool{}
	var want []int
	for id := 1; id <= 250; id++ {
		// One date for all, so the order rests on the ID.
		client.credits = append(client.credits, tmdb.PersonCredit{MediaResult: tmdb.MediaResult{ID: id, MediaType: "movie", ReleaseDate: "2001-01-01"}})
		// More held titles in a row than one page may read.
		if held[id] = id > 30 && id <= 180; !held[id] {
			want = append(want, id)
		}
	}
	client.credits = append(client.credits, tmdb.PersonCredit{MediaResult: tmdb.MediaResult{ID: 900, MediaType: "movie"}})
	want = append(want, 900) // undated, so last
	service := newPersonTitlesService(client, held, "")

	for _, limit := range []int{1, 7, 200} {
		var got []int
		query := PersonTitlesQuery{TMDBPersonID: 5, Limit: limit}
		for reads := 0; reads == 0 || query.Offset > 0; reads++ {
			if reads > len(client.credits) {
				t.Fatalf("limit %d: paging does not end", limit)
			}
			page, err := service.PersonMissingTitles(t.Context(), parentViewer, query)
			if err != nil {
				t.Fatal(err)
			}
			// Apps take an empty page for the end of the list.
			if len(page.Titles) > min(limit, personTitlesPageSize) || len(page.Titles) == 0 {
				t.Fatalf("limit %d: page of %d titles", limit, len(page.Titles))
			}
			for _, title := range page.Titles {
				got = append(got, title.TMDBID)
			}
			query.Offset = page.Next
		}
		if !slices.Equal(got, want) {
			t.Fatalf("limit %d: titles = %v, want %v", limit, got, want)
		}
	}
}

func TestPersonMissingTitlesKeepsProfileLimits(t *testing.T) {
	movie := func(id int) tmdb.PersonCredit {
		return tmdb.PersonCredit{MediaResult: tmdb.MediaResult{ID: id, MediaType: "movie"}}
	}
	client := &creditsTMDBClient{credits: []tmdb.PersonCredit{movie(1), movie(2), movie(3), movie(4)}, gone: map[int]bool{4: true}}
	client.certs = map[int]string{1: "PG", 2: "R"} // 3 has no rating
	service := newPersonTitlesService(client, nil, "PG-13")
	query := PersonTitlesQuery{TMDBPersonID: 5, Limit: 20}

	page, err := service.PersonMissingTitles(t.Context(), parentViewer, query)
	if err != nil || len(page.Titles) != 1 || page.Titles[0].TMDBID != 1 {
		t.Fatalf("PG-13 profile: titles %+v, err %v; want only title 1", page.Titles, err)
	}
	// A strict limit does not make one page look up a whole filmography.
	long := &creditsTMDBClient{}
	for id := 1; id <= 1000; id++ {
		long.credits = append(long.credits, movie(id))
	}
	page, err = newPersonTitlesService(long, nil, "PG-13").PersonMissingTitles(t.Context(), parentViewer, query)
	if calls := long.certCalls.Load(); err != nil || page.Next == 0 || calls > personTitlesReadLimit {
		t.Fatalf("1,000 titles above the limit: next %d after %d lookups, err %v; want more to read after at most %d", page.Next, calls, err, personTitlesReadLimit)
	}

	service.store.(*fakeStore).settings.RequestsEnabled = false
	if _, err = service.PersonMissingTitles(t.Context(), parentViewer, query); !errors.Is(err, ErrRequestsDisabled) {
		t.Fatalf("requests off: err %v, want ErrRequestsDisabled", err)
	}
	service.store.(*fakeStore).settings.RequestsEnabled = true
	// Without ratings the list cannot tell what to hide: it fails as an outage
	// rather than showing them or an empty page.
	client.certErr = errors.New("502")
	if page, err := service.PersonMissingTitles(t.Context(), parentViewer, query); !errors.Is(err, ErrTMDBUnavailable) || len(page.Titles) != 0 {
		t.Fatalf("ratings down: titles %+v, err %v; want ErrTMDBUnavailable", page.Titles, err)
	}
	if _, err := service.PersonMissingTitles(t.Context(), kidViewer, query); !errors.Is(err, ErrForbidden) {
		t.Fatalf("profile blocked from requests: err %v, want ErrForbidden", err)
	}
}

// The list is refused wherever the request status says requests are off for the
// viewer, not only for a blocked profile.
func TestPersonMissingTitlesFollowsTheRequestStatus(t *testing.T) {
	off := false
	for name, block := range map[string]func(*Service){
		"account": func(s *Service) {
			s.SetUserRepository(requestUserRepo{user: &models.User{ID: 1, RequestsAllowed: &off}})
		},
		"access group": func(s *Service) {
			s.SetGroupPolicyProvider(requestGroupProvider{group: &access.GroupPolicy{RequestsAllowed: false}})
		},
		"limit":    func(s *Service) { s.store.(*fakeStore).limit = &UserLimit{LimitMode: LimitModeBlocked} },
		"approval": func(s *Service) { s.store.(*fakeStore).limit = &UserLimit{ApprovalMode: ApprovalModeBlocked} },
	} {
		service := newPersonTitlesService(&creditsTMDBClient{}, nil, "")
		block(service)
		if _, err := service.PersonMissingTitles(t.Context(), parentViewer, PersonTitlesQuery{TMDBPersonID: 5, Limit: 20}); !errors.Is(err, ErrForbidden) {
			t.Errorf("requests off by %s: err %v, want ErrForbidden", name, err)
		}
	}
}

// heldByTVDBID is a library that has every candidate under its TVDB ID only, and
// records the TMDB IDs written back to it.
type heldByTVDBID struct{ attached []int }

func (f *heldByTVDBID) LookupExternalIDs(_ context.Context, _ string, candidates []catalog.ExternalIDLookupCandidate) ([]catalog.ExternalIDMatchRow, error) {
	var rows []catalog.ExternalIDMatchRow
	for _, c := range candidates {
		if c.TVDBID != "" {
			rows = append(rows, catalog.ExternalIDMatchRow{QueryTMDBID: c.TMDBID, MediaID: "held", MatchedProvider: "tvdb"})
		}
	}
	return rows, nil
}

func (f *heldByTVDBID) AttachTMDBID(_ context.Context, _, _ string, tmdbID int) error {
	f.attached = append(f.attached, tmdbID)
	return nil
}

// Opening a person's list must not edit the library: a viewer could otherwise
// bring back a TMDB ID an administrator removed from a title.
func TestPersonMissingTitlesWritesNoProviderIDs(t *testing.T) {
	client := &creditsTMDBClient{credits: []tmdb.PersonCredit{{MediaResult: tmdb.MediaResult{ID: 8, MediaType: "series"}}}}
	client.externalIDs = &tmdb.ExternalIDs{TVDBID: 555008}
	service := newPersonTitlesService(client, nil, "")
	library := &heldByTVDBID{}
	service.presence = &CatalogPresence{items: library, tmdbBackfill: library}

	page, err := service.PersonMissingTitles(t.Context(), parentViewer, PersonTitlesQuery{TMDBPersonID: 5, Limit: 20})
	if err != nil || len(page.Titles) != 0 {
		t.Fatalf("title held by its TVDB ID: titles %+v, err %v; want none", page.Titles, err)
	}
	if len(library.attached) != 0 {
		t.Fatalf("reading the list wrote TMDB IDs %v to the library", library.attached)
	}
}
