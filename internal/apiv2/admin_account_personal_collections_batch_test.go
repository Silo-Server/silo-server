package apiv2

import (
	"context"
	"encoding/json"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	apimw "github.com/Silo-Server/silo-server/internal/api/middleware"
	catalogsvc "github.com/Silo-Server/silo-server/internal/catalog"
)

// batchCollections is fakeAdminProfileCollections with the batch add and the
// sort preference list.
type batchCollections struct {
	*fakeAdminProfileCollections
	batchIDs [][]string
	batchErr error
	prefs    []handlers.CollectionSortPreferenceResponse
}

// AddPersonalCollectionItemsWithAccess adds the first title and skips the
// last.
func (f *batchCollections) AddPersonalCollectionItemsWithAccess(_ context.Context, userID int, profileID, _ string, ids []string, filter catalogsvc.AccessFilter) (handlers.PersonalCollectionBatchAddView, error) {
	f.record("batch", userID, profileID, &filter)
	f.batchIDs = append(f.batchIDs, ids)
	if f.batchErr != nil {
		return handlers.PersonalCollectionBatchAddView{}, f.batchErr
	}
	return handlers.PersonalCollectionBatchAddView{
		Added: ids[:1], AlreadyPresent: []string{},
		Skipped: []handlers.PersonalCollectionBatchSkip{{ItemID: ids[len(ids)-1], Reason: handlers.CollectionBatchSkipNotFound}},
	}, nil
}

func (f *batchCollections) ListPersonalCollectionSortPreferences(_ context.Context, userID int, profileID string, filter catalogsvc.AccessFilter) ([]handlers.CollectionSortPreferenceResponse, error) {
	f.record("sorts", userID, profileID, &filter)
	return f.prefs, nil
}

func adminCollectionBatchHandler(t *testing.T) (http.Handler, *batchCollections, *fakeCollectionImports) {
	t.Helper()
	svc, imports := &batchCollections{fakeAdminProfileCollections: &fakeAdminProfileCollections{}}, &fakeCollectionImports{}
	deps := requestDeps(fixtureRequests())
	deps.AdminAccounts = accountsByID{}
	deps.PersonalCollections = svc
	deps.CollectionImports = imports
	deps.ViewerAccess = apimw.NewViewerAccessMiddleware(&profileLibraryResolver{})
	return NewHandler(deps), svc, imports
}

const adminCollectionBatchPath = adminProfileCollectionsBase + "/c1/items/batch"

// The batch add reaches the service with the addressed account, profile and
// that profile's access, the titles in request order, and answers each
// title's outcome.
func TestAdminProfileCollectionBatchAddActsAsTheProfile(t *testing.T) {
	h, svc, _ := adminCollectionBatchHandler(t)
	rec := do(t, h, http.MethodPut, adminCollectionBatchPath, `{"item_ids":["t1","t2"]}`, actingRequestAdmin)
	if rec.Code != http.StatusOK {
		t.Fatalf("batch = %d %s", rec.Code, rec.Body)
	}
	var got CollectionItemsBatchAddResult
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	want := CollectionItemsBatchAddResult{Added: []ID{"t1"}, AlreadyPresent: []ID{}, Skipped: []CollectionItemsBatchSkip{{ItemID: "t2", Reason: "not_found"}}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("body = %+v, want %+v", got, want)
	}
	kid := []int{profileLibraries["p-kid"]}
	if len(svc.calls) != 1 || svc.calls[0].userID != 7 || svc.calls[0].profileID != "p-kid" || !slices.Equal(svc.calls[0].libraries, kid) ||
		!reflect.DeepEqual(svc.batchIDs, [][]string{{"t1", "t2"}}) {
		t.Fatalf("calls %+v with %v", svc.calls, svc.batchIDs)
	}
}

// An empty list, one over 500 titles and a repeated title are validation
// failures that never reach the service.
func TestAdminProfileCollectionBatchAddValidatesTheList(t *testing.T) {
	h, svc, _ := adminCollectionBatchHandler(t)
	ids := make([]string, 501)
	for i := range ids {
		ids[i] = strconv.Quote("t" + strconv.Itoa(i))
	}
	for _, body := range []string{`{}`, `{"item_ids":[]}`, `{"item_ids":[` + strings.Join(ids, ",") + `]}`} {
		requireProblem(t, do(t, h, http.MethodPut, adminCollectionBatchPath, body, actingRequestAdmin), TypeValidationFailed)
	}
	p := requireProblem(t, do(t, h, http.MethodPut, adminCollectionBatchPath, `{"item_ids":["a","b","a"]}`, actingRequestAdmin), TypeValidationFailed)
	if len(p.Errors) != 1 || p.Errors[0].Location != "body.item_ids[2]" || p.Errors[0].Code != codeDuplicate {
		t.Fatalf("repeat errors = %+v", p.Errors)
	}
	if len(svc.calls) != 0 {
		t.Fatalf("an invalid list reached the service: %+v", svc.calls)
	}
}

// A member is refused, a profile of another account is not found, and the
// Owner rule keeps another admin account's collections from this
// administrator; none reaches the service. A collection kind the service
// refuses fails the whole request with its status.
func TestAdminProfileCollectionBatchAddRefusals(t *testing.T) {
	h, svc, _ := adminCollectionBatchHandler(t)
	body := `{"item_ids":["t1"]}`
	requireProblem(t, do(t, h, http.MethodPut, adminCollectionBatchPath, body, bearer(memberToken)), TypePermissionDenied)
	requireProblem(t, do(t, h, http.MethodPut, Prefix+"/admin/users/7/profiles/p-elsewhere/collections/c1/items/batch", body, actingRequestAdmin), TypeNotFound)
	requireProblem(t, do(t, h, http.MethodPut, Prefix+"/admin/users/9/profiles/p-owner/collections/c1/items/batch", body, actingRequestAdmin), TypePermissionDenied)
	if len(svc.calls) != 0 {
		t.Fatalf("a refused batch reached the service: %+v", svc.calls)
	}
	svc.batchErr = &handlers.APIError{Status: http.StatusConflict, Code: "collection_not_manual", Message: "Only manual collection membership can be edited"}
	requireProblem(t, do(t, h, http.MethodPut, adminCollectionBatchPath, body, actingRequestAdmin), TypeConflict)
}

// The sort preference list reads the addressed profile's preferences under
// its access, in the setAdminUserProfileCollectionSortPreference shape. It
// is a read: another admin account's profile is open to every administrator.
func TestAdminProfileCollectionSortPreferenceList(t *testing.T) {
	h, svc, _ := adminCollectionBatchHandler(t)
	svc.prefs = []handlers.CollectionSortPreferenceResponse{
		{CollectionKind: "user", CollectionID: "c1", Field: "title", Order: "asc"},
		{CollectionKind: "watchlist", CollectionID: "personal", Field: "", Order: ""},
	}
	path := adminProfileCollectionsBase + "/sort-preferences"
	requireProblem(t, do(t, h, http.MethodGet, path, "", bearer(memberToken)), TypePermissionDenied)
	requireProblem(t, do(t, h, http.MethodGet, Prefix+"/admin/users/7/profiles/p-elsewhere/collections/sort-preferences", "", actingRequestAdmin), TypeNotFound)
	if len(svc.calls) != 0 {
		t.Fatalf("a refused read reached the service: %+v", svc.calls)
	}
	rec := do(t, h, http.MethodGet, path, "", actingRequestAdmin)
	if rec.Code != http.StatusOK {
		t.Fatalf("list = %d %s", rec.Code, rec.Body)
	}
	var got Collection[CollectionSortPreference]
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	want := []CollectionSortPreference{{CollectionKind: "user", CollectionID: "c1", Field: "title", Order: "asc"}, {CollectionKind: "watchlist", CollectionID: "personal"}}
	if !reflect.DeepEqual(got.Items, want) {
		t.Fatalf("items = %+v", got.Items)
	}
	if len(svc.calls) != 1 || svc.calls[0].userID != 7 || svc.calls[0].profileID != "p-kid" || !slices.Equal(svc.calls[0].libraries, []int{profileLibraries["p-kid"]}) {
		t.Fatalf("calls = %+v", svc.calls)
	}
	if rec := do(t, h, http.MethodGet, Prefix+"/admin/users/9/profiles/p-owner/collections/sort-preferences", "", actingRequestAdmin); rec.Code != http.StatusOK {
		t.Fatalf("read of another admin account = %d %s", rec.Code, rec.Body)
	}
}

// Each admin import sets include_in_server_collections on the collection it
// creates, false when omitted, and refuses null as the admin PATCH does. The
// profile's own import body does not take the member.
func TestAdminProfileCollectionImportsListInServerCollections(t *testing.T) {
	h, _, imports := adminCollectionBatchHandler(t)
	listed := map[string]func() bool{
		"/import/mdblist":   func() bool { return imports.lastMDB.IncludeInServerCollections },
		"/import/tmdb":      func() bool { return imports.lastTMDB.IncludeInServerCollections },
		"/import/tmdb-list": func() bool { return imports.lastList.IncludeInServerCollections },
	}
	bodies := map[string]string{
		"/import/mdblist":   `"title":"Top","url":"https://mdblist.com/lists/u/top"`,
		"/import/tmdb":      `"title":"Trending","preset":"trending"`,
		"/import/tmdb-list": `"title":"Picks","url":"https://www.themoviedb.org/list/310"`,
	}
	for suffix, fields := range bodies {
		path := adminProfileCollectionsBase + suffix
		for _, tc := range []struct {
			extra string
			want  bool
		}{{`,"include_in_server_collections":true`, true}, {"", false}, {`,"include_in_server_collections":false`, false}} {
			*imports = fakeCollectionImports{}
			if rec := do(t, h, http.MethodPost, path, "{"+fields+tc.extra+"}", actingRequestAdmin); rec.Code != http.StatusCreated {
				t.Fatalf("%s%s = %d %s", suffix, tc.extra, rec.Code, rec.Body)
			}
			if got := listed[suffix](); got != tc.want {
				t.Fatalf("%s%s listed = %v, want %v", suffix, tc.extra, got, tc.want)
			}
		}
		p := requireProblem(t, do(t, h, http.MethodPost, path, "{"+fields+`,"include_in_server_collections":null}`, actingRequestAdmin), TypeValidationFailed)
		if len(p.Errors) != 1 || p.Errors[0].Location != "body.include_in_server_collections" {
			t.Fatalf("%s null errors = %+v", suffix, p.Errors)
		}
		p = requireProblem(t, do(t, h, http.MethodPost, Prefix+"/collections"+suffix, "{"+fields+`,"include_in_server_collections":true}`,
			with(bearer(memberToken), "X-Profile-Id", "p-owner")), TypeValidationFailed)
		if len(p.Errors) != 1 || p.Errors[0].Code != codeUnknownField {
			t.Fatalf("profile's own %s errors = %+v", suffix, p.Errors)
		}
	}
}
