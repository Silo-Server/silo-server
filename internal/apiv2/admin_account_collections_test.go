package apiv2

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	apimw "github.com/Silo-Server/silo-server/internal/api/middleware"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// fakeAccountCollections keeps one profile's collections by reference, the way
// the PostgreSQL store does.
type fakeAccountCollections struct {
	unavailable bool
	byRef       map[string]string
	last        handlers.AdminCollectionPutCommand
	writes      int
}

func (f *fakeAccountCollections) AdminCollectionsAvailable() bool { return !f.unavailable }

func (f *fakeAccountCollections) ListAdminOwnedCollections(_ context.Context, _ int, profileID string, _ *userstore.OwnedCollectionsPageKey, _ int) ([]handlers.AdminCollectionView, *userstore.OwnedCollectionsPageKey, error) {
	if profileID == "p-missing" {
		return nil, nil, &handlers.APIError{Status: http.StatusNotFound, Code: "not_found", Message: "Profile not found"}
	}
	return []handlers.AdminCollectionView{fixtureAdminCollection()}, nil, nil
}

func (f *fakeAccountCollections) GetAdminOwnedCollection(_ context.Context, _ int, id string) (handlers.AdminCollectionView, error) {
	if id != "c1" {
		return handlers.AdminCollectionView{}, &handlers.APIError{Status: http.StatusNotFound, Code: "not_found", Message: "Collection not found"}
	}
	view := fixtureAdminCollection()
	view.ItemIDs = []string{"i3", "i1", "i2"}
	return view, nil
}

func fixtureAdminCollection() handlers.AdminCollectionView {
	count := 3
	return handlers.AdminCollectionView{ID: "c1", ProfileID: "p-owner", ProfileName: "Main", Name: "Rainy days", CollectionType: "manual", QueryDefinition: "{}", SortConfig: `{"field":"title","order":"asc"}`, ItemCount: &count, PosterURL: "/api/v2/images/poster", PosterSource: handlers.CollectionPosterStored}
}

func (f *fakeAccountCollections) PutAdminCollection(_ context.Context, cmd handlers.AdminCollectionPutCommand) (handlers.AdminCollectionPutView, error) {
	f.last = cmd
	f.writes++
	if cmd.ProfileID != "p-friend" {
		return handlers.AdminCollectionPutView{}, &handlers.APIError{Status: http.StatusBadRequest, Code: "bad_request", Message: "The account has no such profile", Field: "profile_id"}
	}
	id, ok := f.byRef[cmd.ExternalRef]
	if !ok {
		id = "col-" + cmd.ExternalRef
		f.byRef[cmd.ExternalRef] = id
	}
	return handlers.AdminCollectionPutView{ID: id, Created: !ok, ItemsAdded: 2, Skipped: []handlers.AdminCollectionItemSkip{{ItemID: "i1", Reason: handlers.CollectionItemSkipNotVisible}}}, nil
}

func (f *fakeAccountCollections) DeleteAdminCollectionsByRef(_ context.Context, _ int, _, ref string) (int, error) {
	f.writes++
	if _, ok := f.byRef[ref]; !ok {
		return 0, nil
	}
	delete(f.byRef, ref)
	return 1, nil
}

const adminCollectionsBase = Prefix + "/admin/users/7/collections"

// TestAdminUserCollectionsOperations drives the read of one collection and
// its write onto a profile, a repeat write and the delete an admin API key
// makes, and pins that a member, or an admin key scoped to something else,
// reaches none of them.
func TestAdminUserCollectionsOperations(t *testing.T) {
	svc := &fakeAccountCollections{byRef: map[string]string{}}
	deps := requestDeps(fixtureRequests())
	deps.AdminAccounts = fixtureAdminAccounts()
	deps.AdminPersonalCollections = svc
	deps.Auth = apimw.NewAuthMiddleware(nil, nil, fakeAPIKeys{keys: map[string]*models.APIKey{
		"sa_admin":  {ID: 1, UserID: 2},
		"sa_scoped": {ID: 2, UserID: 2, Scopes: []string{auth.ScopeAdminUsers}},
		"sa_member": {ID: 3, UserID: 1},
	}}, fakeUsers{users: map[int]*models.User{1: {ID: 1, Role: "user", Enabled: true}, 2: {ID: 2, Role: "admin", Enabled: true}}})
	h := NewHandler(deps)
	refPath := adminCollectionsBase + "/by-ref/panel:share:1"
	putBody := `{"profile_id":"p-friend","name":"Rainy days","item_ids":["i3","i1","i2"]}`

	for _, key := range []string{"sa_member", "sa_scoped"} {
		for _, op := range []struct{ method, path, body string }{
			{http.MethodGet, adminCollectionsBase, ""},
			{http.MethodGet, adminCollectionsBase + "/c1", ""},
			{http.MethodPut, refPath, putBody},
			{http.MethodDelete, refPath + "?profile_id=p-friend", ""},
		} {
			if got := do(t, h, op.method, op.path, op.body, bearer(key)); got.Code != http.StatusForbidden {
				t.Fatalf("%s %s %s admitted: %d %s", key, op.method, op.path, got.Code, got.Body)
			}
		}
	}
	if svc.writes != 0 {
		t.Fatal("a refused credential reached the service")
	}

	admin := bearer("sa_admin")
	list := do(t, h, http.MethodGet, adminCollectionsBase+"?profile_id=p-owner", "", admin)
	if list.Code != 200 || !strings.Contains(list.Body.String(), `"profile_name":"Main"`) || !strings.Contains(list.Body.String(), `"item_count":3`) {
		t.Fatalf("list %d %s", list.Code, list.Body)
	}
	requireProblem(t, do(t, h, http.MethodGet, adminCollectionsBase+"?profile_id=p-missing", "", admin), TypeNotFound)
	one := do(t, h, http.MethodGet, adminCollectionsBase+"/c1", "", admin)
	if one.Code != 200 || !strings.Contains(one.Body.String(), `"item_ids":["i3","i1","i2"]`) || !strings.Contains(one.Body.String(), `"sort_config":{"field":"title","order":"asc"}`) || !strings.Contains(one.Body.String(), `"poster_source":"stored"`) {
		t.Fatalf("get %d %s", one.Code, one.Body)
	}
	requireProblem(t, do(t, h, http.MethodGet, adminCollectionsBase+"/c2", "", admin), TypeNotFound)

	first := do(t, h, http.MethodPut, refPath, putBody, admin)
	if first.Code != 200 || !strings.Contains(first.Body.String(), `"created":true`) || !strings.Contains(first.Body.String(), `"items_skipped":{"count":1,"items":[{"item_id":"i1","reason":"not_visible"}]}`) {
		t.Fatalf("first write %d %s", first.Code, first.Body)
	}
	if svc.last.UserID != 7 || svc.last.ExternalRef != "panel:share:1" || strings.Join(svc.last.ItemIDs, ",") != "i3,i1,i2" || svc.last.Request.Name != "Rainy days" {
		t.Fatalf("write command %+v", svc.last)
	}
	again := do(t, h, http.MethodPut, refPath, `{"profile_id":"p-friend","name":"Rainy days","is_shared":true}`, admin)
	if again.Code != 200 || !strings.Contains(again.Body.String(), `"created":false`) || !strings.Contains(again.Body.String(), `"id":"col-panel:share:1"`) || !svc.last.Request.IsShared {
		t.Fatalf("repeat write %d %s", again.Code, again.Body)
	}

	withPoster := do(t, h, http.MethodPut, refPath, `{"profile_id":"p-friend","name":"Rainy days","poster_from":{"user_id":"7","collection_id":"c1"}}`, admin)
	if withPoster.Code != 200 || svc.last.PosterFrom == nil || *svc.last.PosterFrom != (handlers.AdminCollectionPosterFrom{UserID: 7, CollectionID: "c1"}) {
		t.Fatalf("poster_from %d %s, command %+v", withPoster.Code, withPoster.Body, svc.last.PosterFrom)
	}
	requireProblem(t, do(t, h, http.MethodPut, refPath, `{"profile_id":"p-friend","name":"X","poster_from":{"user_id":"seven","collection_id":"c1"}}`, admin), TypeValidationFailed)
	requireProblem(t, do(t, h, http.MethodPut, refPath, `{"profile_id":"p-friend","name":"X","poster_source_url":"","poster_from":{"user_id":"7","collection_id":"c1"}}`, admin), TypeValidationFailed)
	requireProblem(t, do(t, h, http.MethodPut, refPath, `{"profile_id":"p-stranger","name":"X"}`, admin), TypeValidationFailed)
	requireProblem(t, do(t, h, http.MethodPut, adminCollectionsBase+"/by-ref/"+strings.Repeat("x", 256), `{"profile_id":"p-friend","name":"X"}`, admin), TypeValidationFailed)
	requireProblem(t, do(t, h, http.MethodPut, adminCollectionsBase+"/by-ref/has%20space", `{"profile_id":"p-friend","name":"X"}`, admin), TypeValidationFailed)
	requireProblem(t, do(t, h, http.MethodPut, adminCollectionsBase+"/by-ref/.hidden", `{"profile_id":"p-friend","name":"X"}`, admin), TypeValidationFailed)
	// A delete names its profile: an omitted or empty profile_id must not
	// reach the service, which would read it as every profile.
	for _, query := range []string{"", "?profile_id="} {
		requireProblem(t, do(t, h, http.MethodDelete, refPath+query, "", admin), TypeValidationFailed)
	}

	for range 2 {
		if got := do(t, h, http.MethodDelete, refPath+"?profile_id=p-friend", "", admin); got.Code != http.StatusNoContent {
			t.Fatalf("delete %d %s", got.Code, got.Body)
		}
	}
	if len(svc.byRef) != 0 {
		t.Fatalf("collections left %v", svc.byRef)
	}
}

func TestAdminUserCapabilitiesReportCollectionManagement(t *testing.T) {
	for _, svc := range []*fakeAccountCollections{nil, {unavailable: true}, {}} {
		deps := requestDeps(fixtureRequests())
		deps.AdminAccounts = fixtureAdminAccounts()
		want := `"personal_collection_management":false`
		if svc != nil {
			deps.AdminPersonalCollections = svc
			if !svc.unavailable {
				want = `"personal_collection_management":true`
			}
		}
		got := do(t, NewHandler(deps), http.MethodGet, Prefix+"/admin/users/capabilities", "", actingRequestAdmin)
		if got.Code != 200 || !strings.Contains(got.Body.String(), want) {
			t.Fatalf("capabilities %d %s, want %s", got.Code, got.Body, want)
		}
	}
}
