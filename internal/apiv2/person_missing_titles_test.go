package apiv2

import (
	"context"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"

	mediarequests "github.com/Silo-Server/silo-server/internal/requests"
)

// PersonMissingTitles answers two titles, 949 then 950, paged after
// query.After by TMDB ID.
func (f *fakeRequests) PersonMissingTitles(_ context.Context, viewer mediarequests.Viewer, query mediarequests.PersonTitlesQuery) (mediarequests.PersonTitlesPage, error) {
	if err := f.record(viewer, "person_missing_titles", query); err != nil {
		return mediarequests.PersonTitlesPage{}, err
	}
	var titles []mediarequests.PersonTitle
	for _, id := range []int{949, 950} {
		if query.After == nil || id > query.After.TMDBID {
			titles = append(titles, mediarequests.PersonTitle{MediaResult: fixtureResult(id), Roles: []string{"Lead Detective", "Producer"}})
		}
	}
	more := query.Limit > 0 && len(titles) > query.Limit
	if more {
		titles = titles[:query.Limit]
	}
	return mediarequests.PersonTitlesPage{Titles: titles, More: more}, nil
}

func (f *fakeRequests) PersonMissingTitlesAllowed(context.Context, mediarequests.Viewer) (bool, error) {
	return !f.profileBlocked, nil
}

func personMissingDeps(svc *fakeRequests, people *fakeCatalogActions) Dependencies {
	deps := requestDeps(svc)
	deps.CatalogAccess = &fakeCatalog{}
	deps.People = people
	deps.CursorSecret = []byte("synthetic-person-missing-secret")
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
	want := mediarequests.PersonTitlesQuery{TMDBPersonID: 1158, MediaType: mediarequests.MediaTypeMovie, Limit: 50}
	if svc.lastCall != "person_missing_titles" || !reflect.DeepEqual(svc.lastArgs, []any{want}) {
		t.Fatalf("service call = %s %v, want person_missing_titles %+v", svc.lastCall, svc.lastArgs, want)
	}
	var body PersonMissingTitles
	decodeBody(t, rec.Body, &body)
	if !body.TMDBLinked || len(body.Items) != 2 || body.Items[0].TMDBID != 949 || body.Page.HasMore ||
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
	if rec.Code != http.StatusOK || body.TMDBLinked || body.Items == nil || len(body.Items) != 0 || body.Page.HasMore || svc.lastCall != "" {
		t.Fatalf("unlinked person: status %d, body %s, service call %q", rec.Code, rec.Body.String(), svc.lastCall)
	}

	// A blocked profile is refused whether or not the person is linked.
	rec = do(t, NewHandler(personMissingDeps(&fakeRequests{profileBlocked: true}, &fakeCatalogActions{noTMDB: true})), http.MethodGet,
		Prefix+"/catalog/people/7/missing-titles", "", requestOwner)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("blocked profile, unlinked person: status %d, want 403; body %s", rec.Code, rec.Body.String())
	}

	// TMDB failing is a retryable dependency outage, not an internal error.
	rec = do(t, NewHandler(personMissingDeps(&fakeRequests{err: fmt.Errorf("%w: 502", mediarequests.ErrTMDBUnavailable)}, &fakeCatalogActions{})), http.MethodGet,
		Prefix+"/catalog/people/7/missing-titles", "", requestOwner)
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") != "30" ||
		!strings.Contains(rec.Body.String(), "/problems/dependency_unavailable") {
		t.Fatalf("tmdb down: status %d, Retry-After %q, body %s; want 503 dependency_unavailable after 30 s", rec.Code, rec.Header().Get("Retry-After"), rec.Body.String())
	}
}

// The list pages by an opaque cursor bound to the person and the media type
// filter: the next page resumes after the last title's key.
func TestListPersonMissingTitlesPages(t *testing.T) {
	svc := &fakeRequests{}
	handler := NewHandler(personMissingDeps(svc, &fakeCatalogActions{}))
	path := Prefix + "/catalog/people/7/missing-titles"
	rec := do(t, handler, http.MethodGet, path+"?limit=1", "", requestOwner)
	var first PersonMissingTitles
	decodeBody(t, rec.Body, &first)
	if rec.Code != http.StatusOK || len(first.Items) != 1 || first.Items[0].TMDBID != 949 || !first.Page.HasMore || first.Page.NextCursor == "" {
		t.Fatalf("first page: status %d, body %s", rec.Code, rec.Body.String())
	}

	rec = do(t, handler, http.MethodGet, path+"?limit=1&cursor="+first.Page.NextCursor, "", requestOwner)
	var second PersonMissingTitles
	decodeBody(t, rec.Body, &second)
	if rec.Code != http.StatusOK || len(second.Items) != 1 || second.Items[0].TMDBID != 950 || second.Page.HasMore || second.Page.NextCursor != "" {
		t.Fatalf("second page: status %d, body %s", rec.Code, rec.Body.String())
	}
	after := mediarequests.PersonTitleKey{ReleaseDate: "1995-12-15", MediaType: mediarequests.MediaTypeMovie, TMDBID: 949}
	if query := svc.lastArgs[0].(mediarequests.PersonTitlesQuery); query.After == nil || *query.After != after {
		t.Fatalf("second page resumed after %+v, want %+v", query.After, after)
	}

	for name, url := range map[string]string{
		"another media type": path + "?limit=1&media_type=movie&cursor=" + first.Page.NextCursor,
		"tampered":           path + "?limit=1&cursor=x" + first.Page.NextCursor,
	} {
		if rec := do(t, handler, http.MethodGet, url, "", requestOwner); rec.Code != http.StatusBadRequest {
			t.Fatalf("%s cursor: status %d, want 400; body %s", name, rec.Code, rec.Body.String())
		}
	}

	// An unlinked person has no pages, so any cursor is refused.
	unlinked := NewHandler(personMissingDeps(&fakeRequests{}, &fakeCatalogActions{noTMDB: true}))
	if rec := do(t, unlinked, http.MethodGet, path+"?limit=1&cursor="+first.Page.NextCursor, "", requestOwner); rec.Code != http.StatusBadRequest {
		t.Fatalf("cursor for an unlinked person: status %d, want 400; body %s", rec.Code, rec.Body.String())
	}

	// A corrected TMDB ID is another filmography: the old cursor is refused.
	relinked := NewHandler(personMissingDeps(&fakeRequests{}, &fakeCatalogActions{tmdbID: "2000"}))
	if rec := do(t, relinked, http.MethodGet, path+"?limit=1&cursor="+first.Page.NextCursor, "", requestOwner); rec.Code != http.StatusBadRequest {
		t.Fatalf("cursor after the TMDB ID changed: status %d, want 400; body %s", rec.Code, rec.Body.String())
	}

	// Without a signing secret the list cannot page: the capability says so,
	// and a blocked profile is still told it is refused.
	unsigned := func(svc *fakeRequests) http.Handler {
		deps := personMissingDeps(svc, &fakeCatalogActions{})
		deps.CursorSecret = nil
		return NewHandler(deps)
	}
	// Without catalog access the list cannot tell what the viewer may see.
	noAccess := func(svc *fakeRequests) http.Handler {
		deps := personMissingDeps(svc, &fakeCatalogActions{})
		deps.CatalogAccess = nil
		return NewHandler(deps)
	}
	for name, handler := range map[string]http.Handler{
		"signing secret": unsigned(&fakeRequests{}),
		"catalog access": noAccess(&fakeRequests{}),
	} {
		var capability PersonMissingTitlesCapability
		rec := do(t, handler, http.MethodGet, Prefix+"/capabilities/person-missing-titles", "", requestOwner)
		decodeBody(t, rec.Body, &capability)
		if capability.State == StateAvailable {
			t.Fatalf("capability without %s = %s", name, rec.Body.String())
		}
	}
	if rec := do(t, unsigned(&fakeRequests{profileBlocked: true}), http.MethodGet, path, "", requestOwner); rec.Code != http.StatusForbidden {
		t.Fatalf("blocked profile without a signing secret: status %d, want 403", rec.Code)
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
