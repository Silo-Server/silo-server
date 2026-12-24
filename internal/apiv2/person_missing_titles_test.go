package apiv2

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	mediarequests "github.com/Silo-Server/silo-server/internal/requests"
)

func (f *fakeRequests) PersonMissingTitles(_ context.Context, viewer mediarequests.Viewer, query mediarequests.PersonTitlesQuery) (mediarequests.PersonTitlesPage, error) {
	if err := f.record(viewer, "person_missing_titles", query); err != nil {
		return mediarequests.PersonTitlesPage{}, err
	}
	title := mediarequests.PersonTitle{MediaResult: mediarequests.MediaResult{
		MediaType: mediarequests.MediaTypeMovie, TMDBID: 949, Title: "Heat", Year: 1995, ReleaseDate: "1995-12-15",
		Availability: mediarequests.AvailabilityMissing, Request: mediarequests.RequestState{Requestable: true},
	}, Roles: []string{"Lead Detective", "Producer"}}
	return mediarequests.PersonTitlesPage{Titles: []mediarequests.PersonTitle{title}, Next: query.Offset + 1}, nil
}

func (f *fakeRequests) PersonMissingTitlesAllowed(context.Context, mediarequests.Viewer) (bool, error) {
	return !f.profileBlocked, nil
}

// The list refuses a profile blocked from requests and a person the profile
// cannot see, and its cursor resumes only the list it came from.
func TestListPersonMissingTitlesAccess(t *testing.T) {
	get := func(svc *fakeRequests, path string) (int, PersonMissingTitles) {
		t.Helper()
		deps := requestDeps(svc)
		deps.CatalogAccess = &fakeCatalog{}
		deps.People = &fakeCatalogActions{}
		deps.CursorSecret = []byte("synthetic-person-missing-secret")
		rec := do(t, NewHandler(deps), http.MethodGet, Prefix+path, "", requestOwner)
		var body PersonMissingTitles
		if rec.Code == http.StatusOK {
			if err := json.NewDecoder(rec.Body).Decode(&body); err != nil {
				t.Fatal(err)
			}
		}
		return rec.Code, body
	}
	const list = "/catalog/people/7/missing-titles"
	status, first := get(&fakeRequests{}, list)
	if status != http.StatusOK || !first.Page.HasMore {
		t.Fatalf("first page: status %d, body %+v", status, first)
	}
	svc := &fakeRequests{}
	if status, _ := get(svc, list+"?cursor="+first.Page.NextCursor); status != http.StatusOK || svc.lastArgs[0].(mediarequests.PersonTitlesQuery).Offset != 1 {
		t.Fatalf("second page: status %d, query %+v; want offset 1", status, svc.lastArgs)
	}
	svc = &fakeRequests{}
	if status, body := get(svc, "/catalog/people/9/missing-titles"); status != http.StatusOK || body.TMDBLinked || svc.lastCall != "" {
		t.Fatalf("person with an unusable TMDB ID: status %d, linked %v, service call %q; want unlinked and no read", status, body.TMDBLinked, svc.lastCall)
	}
	for name, tc := range map[string]struct {
		svc  fakeRequests
		path string
		want int
	}{
		"blocked profile":                {fakeRequests{profileBlocked: true}, list, http.StatusForbidden},
		"hidden person":                  {fakeRequests{}, "/catalog/people/8/missing-titles", http.StatusNotFound},
		"cursor for another type":        {fakeRequests{}, list + "?media_type=movie&cursor=" + first.Page.NextCursor, http.StatusBadRequest},
		"TMDB down, which clients retry": {fakeRequests{err: mediarequests.ErrTMDBUnavailable}, list, http.StatusServiceUnavailable},
	} {
		if status, _ := get(&tc.svc, tc.path); status != tc.want {
			t.Errorf("%s: status %d, want %d", name, status, tc.want)
		}
	}
}

func personMissingTitlesFixtureCases() []fixtureCase {
	viewer := with(bearer(memberToken), "X-Profile-Id", "p-owner")
	return []fixtureCase{
		{name: "list_person_missing_titles_ok", operationID: "listPersonMissingTitles",
			scenario: "A person's TMDB credits the library does not have, as request cards with the person's roles.",
			method:   http.MethodGet, path: "/api/v2/catalog/people/7/missing-titles", headers: viewer,
			status: http.StatusOK, assertHeaders: []string{"Content-Type", "Cache-Control"}, schema: "#/components/schemas/PersonMissingTitles"},
		{name: "list_person_missing_titles_not_found", operationID: "listPersonMissingTitles",
			scenario: "A person the viewer cannot see.",
			method:   http.MethodGet, path: "/api/v2/catalog/people/8/missing-titles", headers: viewer,
			status: http.StatusNotFound, assertHeaders: []string{"Content-Type", "Cache-Control"}, schema: "#/components/schemas/Problem"},
		{name: "get_person_missing_titles_capability_ok", operationID: "getPersonMissingTitlesCapability",
			scenario: "The person missing-titles capability document.",
			method:   http.MethodGet, path: "/api/v2/capabilities/person-missing-titles", headers: viewer,
			status: http.StatusOK, assertHeaders: []string{"Content-Type", "Cache-Control", "ETag"}, schema: "#/components/schemas/PersonMissingTitlesCapability"},
	}
}
