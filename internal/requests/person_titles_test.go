package requests

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"testing"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/metadata/tmdb"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// creditsTMDBClient layers person credits onto the certification fake.
type creditsTMDBClient struct {
	certTMDBClient
	credits   []tmdb.PersonCredit
	err       error
	gotPerson int
}

func (f *creditsTMDBClient) PersonCredits(_ context.Context, personID int) ([]tmdb.PersonCredit, error) {
	f.gotPerson = personID
	return f.credits, f.err
}

func personCredit(id int, mediaType, title string, roles ...string) tmdb.PersonCredit {
	return tmdb.PersonCredit{MediaResult: tmdb.MediaResult{ID: id, MediaType: mediaType, Title: title}, Roles: roles}
}

func newPersonTitlesService(store *fakeStore, client *creditsTMDBClient, presence *fakePresence) *Service {
	service := NewService(store, client, presence)
	service.SetUserRepository(requestUserRepo{})
	service.SetGroupPolicyProvider(requestGroupProvider{group: &access.GroupPolicy{RequestsAllowed: true}})
	service.SetProfileStores(profileBlockStores{profiles: map[string]*userstore.Profile{
		"parent": {ID: "parent"},
		"kid":    {ID: "kid", RequestsBlocked: true},
	}})
	return service
}

type personTitleRow struct {
	TMDBID      int
	MediaType   MediaType
	Roles       []string
	Requestable bool
	Reason      string
}

func personTitleRows(titles []PersonTitle) []personTitleRow {
	rows := make([]personTitleRow, 0, len(titles))
	for _, title := range titles {
		rows = append(rows, personTitleRow{title.TMDBID, title.MediaType, title.Roles, title.Request.Requestable, title.Request.Reason})
	}
	return rows
}

// The missing list is the person's credits the library does not have, each
// with the request state the viewer would see on discovery. Turning requests
// off keeps the list and only takes the request action away.
func TestPersonMissingTitlesListsCreditsTheLibraryLacks(t *testing.T) {
	client := &creditsTMDBClient{credits: []tmdb.PersonCredit{
		personCredit(10, "movie", "Owned Movie", "Lead"),
		personCredit(20, "series", "Missing Series", "Guest", "Writer"),
		personCredit(30, "movie", "Missing Movie", "Director"),
	}}
	presence := &fakePresence{available: map[MediaType]map[int]bool{MediaTypeMovie: {10: true}}}

	for _, tc := range []struct {
		name    string
		enabled bool
		scope   MediaType
		want    []personTitleRow
	}{
		{"requests on", true, "", []personTitleRow{
			{20, MediaTypeSeries, []string{"Guest", "Writer"}, true, ""},
			{30, MediaTypeMovie, []string{"Director"}, true, ""},
		}},
		{"requests off", false, "", []personTitleRow{
			{20, MediaTypeSeries, []string{"Guest", "Writer"}, false, "requests_disabled"},
			{30, MediaTypeMovie, []string{"Director"}, false, "requests_disabled"},
		}},
		{"movies only", true, MediaTypeMovie, []personTitleRow{
			{30, MediaTypeMovie, []string{"Director"}, true, ""},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newFakeStore()
			store.settings.RequestsEnabled = tc.enabled
			service := newPersonTitlesService(store, client, presence)

			titles, err := service.PersonMissingTitles(t.Context(), parentViewer, 1223786, tc.scope)
			if err != nil {
				t.Fatalf("PersonMissingTitles: %v", err)
			}
			if client.gotPerson != 1223786 {
				t.Fatalf("asked TMDB for person %d", client.gotPerson)
			}
			if got := personTitleRows(titles); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("titles =\n%+v\nwant\n%+v", got, tc.want)
			}
			// The library is matched by TMDB ID alone: a person page must not
			// ask TMDB for every credit's IMDb and TVDB IDs.
			if len(client.externalIDCalls) != 0 {
				t.Fatalf("looked up external IDs for %v", client.externalIDCalls)
			}
		})
	}
}

// A profile kept out of requests is kept out of TMDB browsing, and a
// rating ceiling hides titles above it, as on discovery.
func TestPersonMissingTitlesFollowsTheProfileLimits(t *testing.T) {
	client := &creditsTMDBClient{
		certTMDBClient: certTMDBClient{certs: map[int]string{20: "R", 30: "PG"}},
		credits: []tmdb.PersonCredit{
			personCredit(20, "movie", "Rated R", "Lead"),
			personCredit(30, "movie", "Rated PG", "Lead"),
		},
	}
	store := newFakeStore()
	store.settings.RequestsEnabled = true

	service := newPersonTitlesService(store, client, &fakePresence{})
	if _, err := service.PersonMissingTitles(t.Context(), kidViewer, 1, ""); !errors.Is(err, ErrForbidden) {
		t.Fatalf("blocked profile err = %v, want ErrForbidden", err)
	}
	for viewer, want := range map[Viewer]bool{parentViewer: true, kidViewer: false} {
		if allowed, err := service.PersonMissingTitlesAllowed(t.Context(), viewer); err != nil || allowed != want {
			t.Fatalf("PersonMissingTitlesAllowed(%s) = %v, %v; want %v", viewer.ProfileID, allowed, err, want)
		}
	}

	service.SetEntitlementResolver(ratedCeiling{rating: "PG-13"})
	titles, err := service.PersonMissingTitles(t.Context(), parentViewer, 1, "")
	if err != nil {
		t.Fatalf("PersonMissingTitles: %v", err)
	}
	if len(titles) != 1 || titles[0].TMDBID != 30 {
		t.Fatalf("titles under a PG-13 ceiling = %+v, want only 30", personTitleRows(titles))
	}
}

// A TMDB ID that TMDB no longer knows (the person was merged or removed)
// has no filmography to list, which is an empty list rather than a failure.
func TestPersonMissingTitlesOfAPersonTMDBDoesNotHave(t *testing.T) {
	client := &creditsTMDBClient{err: fmt.Errorf("person 9: %w", tmdb.ErrNotFound)}
	store := newFakeStore()
	store.settings.RequestsEnabled = true
	titles, err := newPersonTitlesService(store, client, &fakePresence{}).PersonMissingTitles(t.Context(), parentViewer, 9, "")
	if err != nil || titles == nil || len(titles) != 0 {
		t.Fatalf("titles = %+v, %v; want an empty list", titles, err)
	}
}
