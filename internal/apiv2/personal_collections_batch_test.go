package apiv2

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"testing"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	catalogpkg "github.com/Silo-Server/silo-server/internal/catalog"
)

type fakePersonalCollectionsBatch struct {
	*fakePersonalCollections
	calls      int
	lastAdd    []string
	lastRemove []string
	patchErr   error
}

func (f *fakePersonalCollectionsBatch) PatchPersonalCollectionItemsWithAccess(_ context.Context, _ int, _, _ string, add, remove []string, _ catalogpkg.AccessFilter) error {
	f.calls++
	f.lastAdd = append([]string(nil), add...)
	f.lastRemove = append([]string(nil), remove...)
	return f.patchErr
}

func TestPersonalCollectionPatchEndpoint(t *testing.T) {
	svc := &fakePersonalCollectionsBatch{fakePersonalCollections: &fakePersonalCollections{}}
	deps, _ := libraryDeps(t)
	deps.PersonalCollections = svc
	h := newTestHandler(t, deps)
	headers := with(bearer(memberToken), "X-Profile-Id", "p-owner")

	// Capabilities advertise items_batch and max_items_per_patch.
	capRes := do(t, h, http.MethodGet, Prefix+"/collections/capabilities", "", headers)
	if capRes.Code != http.StatusOK {
		t.Fatalf("capabilities status = %d: %s", capRes.Code, capRes.Body)
	}
	var caps CollectionCapabilities
	if err := json.Unmarshal(capRes.Body.Bytes(), &caps); err != nil {
		t.Fatalf("decode capabilities: %v", err)
	}
	if !caps.ItemsBatch || caps.MaxItemsPerPatch != handlers.PersonalCollectionMaxPatchItems {
		t.Fatalf("caps = %+v, want items_batch=true max=500", caps)
	}

	deps.DemoSettings = fakeSettings{demo: true}
	demo := newTestHandler(t, deps)
	if rec := do(t, demo, http.MethodPatch, Prefix+"/collections/c1/items", `{"add":["m1"]}`, headers); !isDemoRefusal(rec) || svc.calls != 0 {
		t.Errorf("demo patch status=%d calls=%d, want refusal before writing", rec.Code, svc.calls)
	}
	rec := do(t, demo, http.MethodGet, Prefix+"/collections/capabilities", "", headers)
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &caps) != nil || caps.ItemsBatch || caps.MaxItemsPerPatch != 0 {
		t.Errorf("demo capabilities offered a collection write: %s", rec.Body)
	}

	// Empty, duplicate, and overlapping deltas fail with 422 before hitting service.
	for _, body := range []string{
		`{}`,
		`{"add":["m1","m1"]}`,
		`{"add":["m1"],"remove":["m1"]}`,
		`{"add":[""]}`,
	} {
		res := do(t, h, http.MethodPatch, Prefix+"/collections/c1/items", body, headers)
		requireProblem(t, res, TypeValidationFailed)
	}
	if svc.calls != 0 {
		t.Fatalf("calls = %d, want 0", svc.calls)
	}

	// Valid patch returns 204 No Content with exact add & remove slices.
	res := do(t, h, http.MethodPatch, Prefix+"/collections/c1/items", `{"add":["m1","m2"],"remove":["m3"]}`, headers)
	if res.Code != http.StatusNoContent {
		t.Fatalf("patch status = %d: %s", res.Code, res.Body)
	}
	if svc.calls != 1 || !slices.Equal(svc.lastAdd, []string{"m1", "m2"}) || !slices.Equal(svc.lastRemove, []string{"m3"}) {
		t.Fatalf("calls=%d add=%v remove=%v", svc.calls, svc.lastAdd, svc.lastRemove)
	}

	// Conflict and not-found propagate cleanly.
	svc.patchErr = &handlers.APIError{Status: http.StatusConflict, Code: "collection_not_manual", Message: "Only manual"}
	requireProblem(t, do(t, h, http.MethodPatch, Prefix+"/collections/c1/items", `{"add":["m1"]}`, headers), TypeConflict)
	svc.patchErr = &handlers.APIError{Status: http.StatusNotFound, Code: "not_found", Message: "Item not found"}
	requireProblem(t, do(t, h, http.MethodPatch, Prefix+"/collections/c1/items", `{"add":["hidden"]}`, headers), TypeNotFound)
}
