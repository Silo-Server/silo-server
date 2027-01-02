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
		MediaType: mediarequests.MediaTypeMovie, TMDBID: 970000101, Title: "Copper Ferry", Year: 2025, ReleaseDate: "2025-05-06",
		Availability: mediarequests.AvailabilityMissing, Request: mediarequests.RequestState{Requestable: true},
	}, Roles: []string{"The Curator", "Producer"}}
	return mediarequests.PersonTitlesPage{Titles: []mediarequests.PersonTitle{title}, Next: query.Offset + 1}, nil
}

func (f *fakeRequests) EnsurePersonMissingTitlesAllowed(context.Context, mediarequests.Viewer) error {
	return f.personTitlesErr
}

// While requests are off for the server or the viewer, the capability says so
// and the list is refused the same way for every person, so apps can hide it.
func TestPersonMissingTitlesWithRequestsOff(t *testing.T) {
	for name, tc := range map[string]struct {
		err     error
		state   string
		allowed bool
		list    int
	}{
		"on":             {nil, StateAvailable, true, http.StatusOK},
		"off for all":    {mediarequests.ErrRequestsDisabled, StateDisabled, false, http.StatusConflict},
		"off for viewer": {mediarequests.ErrForbidden, StateAvailable, false, http.StatusForbidden},
	} {
		handler := NewHandler(personMissingDeps(&fakeRequests{personTitlesErr: tc.err}))
		rec := do(t, handler, http.MethodGet, Prefix+"/capabilities/person-missing-titles", "", requestOwner)
		var capability PersonMissingTitlesCapability
		if err := json.NewDecoder(rec.Body).Decode(&capability); err != nil {
			t.Fatal(err)
		}
		if capability.State != tc.state || capability.Allowed == nil || *capability.Allowed != tc.allowed {
			t.Errorf("%s: capability %+v, want state %s, allowed %v", name, capability, tc.state, tc.allowed)
		}
		if rec := do(t, handler, http.MethodGet, Prefix+"/catalog/people/7/missing-titles", "", requestOwner); rec.Code != tc.list {
			t.Errorf("%s: list status %d, want %d", name, rec.Code, tc.list)
		}
		if tc.err != nil {
			if rec := do(t, handler, http.MethodGet, Prefix+"/catalog/people/8/missing-titles", "", requestOwner); rec.Code != tc.list {
				t.Errorf("%s: hidden person's list status %d, want %d", name, rec.Code, tc.list)
			}
		}
	}
}

func personMissingDeps(svc *fakeRequests) Dependencies {
	deps := requestDeps(svc)
	deps.CatalogAccess = &fakeCatalog{}
	deps.People = &fakeCatalogActions{}
	deps.CursorSecret = []byte("synthetic-person-missing-secret")
	return deps
}

// The list refuses a person the profile cannot see, and its cursor resumes only
// the list it came from.
func TestListPersonMissingTitlesAccess(t *testing.T) {
	get := func(svc *fakeRequests, path string) (int, PersonMissingTitles) {
		t.Helper()
		rec := do(t, NewHandler(personMissingDeps(svc)), http.MethodGet, Prefix+path, "", requestOwner)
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
