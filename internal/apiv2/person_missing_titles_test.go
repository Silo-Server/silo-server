package apiv2

import (
	"context"
	"net/http"
	"reflect"
	"testing"

	mediarequests "github.com/Silo-Server/silo-server/internal/requests"
)

func (f *fakeRequests) PersonMissingTitles(_ context.Context, viewer mediarequests.Viewer, tmdbPersonID int, mediaType mediarequests.MediaType) ([]mediarequests.PersonTitle, error) {
	if err := f.record(viewer, "person_missing_titles", tmdbPersonID, mediaType); err != nil {
		return nil, err
	}
	return []mediarequests.PersonTitle{{MediaResult: fixtureResult(949), Roles: []string{"Lead Detective", "Producer"}}}, nil
}

func (f *fakeRequests) PersonMissingTitlesAllowed(context.Context, mediarequests.Viewer) (bool, error) {
	return !f.profileBlocked, nil
}

func personMissingDeps(svc *fakeRequests, people *fakeCatalogActions) Dependencies {
	deps := requestDeps(svc)
	deps.CatalogAccess = &fakeCatalog{}
	deps.People = people
	return deps
}

// The missing titles of a person the viewer can see come from the request
// service by the person's TMDB ID; a person the viewer cannot see is not
// found, and a person without a TMDB ID answers an empty, unlinked list.
func TestListPersonMissingTitles(t *testing.T) {
	svc := &fakeRequests{}
	rec := do(t, NewHandler(personMissingDeps(svc, &fakeCatalogActions{})), http.MethodGet,
		Prefix+"/catalog/people/7/missing-titles?media_type=movie", "", requestOwner)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d; body %s", rec.Code, rec.Body.String())
	}
	if want := []any{1158, mediarequests.MediaTypeMovie}; svc.lastCall != "person_missing_titles" || !reflect.DeepEqual(svc.lastArgs, want) {
		t.Fatalf("service call = %s %v, want person_missing_titles %v", svc.lastCall, svc.lastArgs, want)
	}
	var body PersonMissingTitles
	decodeBody(t, rec.Body, &body)
	if !body.TMDBLinked || len(body.Items) != 1 || body.Items[0].TMDBID != 949 ||
		!reflect.DeepEqual(body.Items[0].Roles, []string{"Lead Detective", "Producer"}) || !body.Items[0].Request.Requestable {
		t.Fatalf("body = %+v", body)
	}

	rec = do(t, NewHandler(personMissingDeps(&fakeRequests{}, &fakeCatalogActions{})), http.MethodGet,
		Prefix+"/catalog/people/8/missing-titles", "", requestOwner)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("hidden person status = %d, want 404; body %s", rec.Code, rec.Body.String())
	}

	svc = &fakeRequests{}
	rec = do(t, NewHandler(personMissingDeps(svc, &fakeCatalogActions{noTMDB: true})), http.MethodGet,
		Prefix+"/catalog/people/7/missing-titles", "", requestOwner)
	body = PersonMissingTitles{}
	decodeBody(t, rec.Body, &body)
	if rec.Code != http.StatusOK || body.TMDBLinked || body.Items == nil || len(body.Items) != 0 || svc.lastCall != "" {
		t.Fatalf("unlinked person: status %d, body %s, service call %q", rec.Code, rec.Body.String(), svc.lastCall)
	}

	// A blocked profile is refused whether or not the person is linked.
	rec = do(t, NewHandler(personMissingDeps(&fakeRequests{profileBlocked: true}, &fakeCatalogActions{noTMDB: true})), http.MethodGet,
		Prefix+"/catalog/people/7/missing-titles", "", requestOwner)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("blocked profile, unlinked person: status %d, want 403; body %s", rec.Code, rec.Body.String())
	}
}

// The capability tells the viewer's profile whether the list answers it, so
// a profile blocked from requests does not offer a view that is refused.
func TestPersonMissingTitlesCapabilityFollowsTheProfile(t *testing.T) {
	for _, blocked := range []bool{false, true} {
		rec := do(t, NewHandler(personMissingDeps(&fakeRequests{profileBlocked: blocked}, &fakeCatalogActions{})), http.MethodGet,
			Prefix+"/capabilities/person-missing-titles", "", requestOwner)
		var body PersonMissingTitlesCapability
		decodeBody(t, rec.Body, &body)
		if rec.Code != http.StatusOK || body.State != StateAvailable || body.Allowed == nil || *body.Allowed == blocked {
			t.Fatalf("blocked=%v: status %d, body %s", blocked, rec.Code, rec.Body.String())
		}
	}
}

func personMissingTitlesFixtureCases() []fixtureCase {
	problem := "#/components/schemas/Problem"
	viewer := with(bearer(memberToken), "X-Profile-Id", "p-owner")
	return []fixtureCase{
		{name: "list_person_missing_titles_ok", operationID: "listPersonMissingTitles",
			scenario: "A person's TMDB credits the library does not have, as request cards with the person's roles.",
			method:   http.MethodGet, path: "/api/v2/catalog/people/7/missing-titles", headers: viewer,
			status: http.StatusOK, assertHeaders: []string{"Content-Type", "Cache-Control"}, schema: "#/components/schemas/PersonMissingTitles"},
		{name: "list_person_missing_titles_not_found", operationID: "listPersonMissingTitles",
			scenario: "A person the viewer cannot see.",
			method:   http.MethodGet, path: "/api/v2/catalog/people/8/missing-titles", headers: viewer,
			status: http.StatusNotFound, assertHeaders: []string{"Content-Type", "Cache-Control"}, schema: problem},
		{name: "get_person_missing_titles_capability_ok", operationID: "getPersonMissingTitlesCapability",
			scenario: "The person missing-titles capability document.",
			method:   http.MethodGet, path: "/api/v2/capabilities/person-missing-titles", headers: viewer,
			status: http.StatusOK, assertHeaders: []string{"Content-Type", "Cache-Control", "ETag"}, schema: "#/components/schemas/PersonMissingTitlesCapability"},
	}
}
