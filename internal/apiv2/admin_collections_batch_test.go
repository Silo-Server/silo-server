package apiv2

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	catalogsvc "github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

type fakeAdminCollectionsBatch struct {
	*fakeAdminCollections
	interveningEdit bool
	replaceCalls    int
	patchCalls      int
	lastReplace     []handlers.AdminCollectionItemRef
	lastAdd         []handlers.AdminCollectionItemRef
	lastRemove      []handlers.AdminCollectionItemRef
	lastExpected    *int64
	replaceErr      error
	patchErr        error
	replaceRes      handlers.AdminCollectionItemsSyncResult
	patchRes        handlers.AdminCollectionItemsSyncResult
}

func (f *fakeAdminCollectionsBatch) AdminCollectionItemsOrder(_ context.Context, id string) (handlers.AdminCollectionOrderView, error) {
	if id != "c1" {
		return handlers.AdminCollectionOrderView{}, catalogsvc.ErrLibraryCollectionNotFound
	}
	return handlers.AdminCollectionOrderView{Revision: f.revision, OrderedIDs: []string{"m1"}}, nil
}

func (f *fakeAdminCollectionsBatch) AdminCollectionFeatures(context.Context) userstore.CollectionFeatures {
	return userstore.CollectionFeatures{Groups: true, Imports: true, Artwork: true, ItemReorder: true}
}

func (f *fakeAdminCollectionsBatch) ReplaceAdminCollectionItems(ctx context.Context, _ string, refs []handlers.AdminCollectionItemRef) (handlers.AdminCollectionItemsSyncResult, error) {
	f.replaceCalls++
	f.lastReplace = refs
	if exp := handlers.AdminCollectionExpectedRevisionForTest(ctx); exp != nil {
		v := *exp
		f.lastExpected = &v
	} else {
		f.lastExpected = nil
	}
	if f.replaceErr != nil {
		err := f.replaceErr
		f.replaceErr = nil
		return handlers.AdminCollectionItemsSyncResult{}, err
	}
	f.revision++
	f.replaceRes.Revision = f.revision
	if f.interveningEdit {
		f.revision++
	}
	return f.replaceRes, nil
}

func (f *fakeAdminCollectionsBatch) PatchAdminCollectionItems(_ context.Context, _ string, add, remove []handlers.AdminCollectionItemRef) (handlers.AdminCollectionItemsSyncResult, error) {
	f.patchCalls++
	f.lastAdd = add
	f.lastRemove = remove
	if f.patchErr != nil {
		return handlers.AdminCollectionItemsSyncResult{}, f.patchErr
	}
	return f.patchRes, nil
}

func TestAdminCollectionBatchReplaceAndPatch(t *testing.T) {
	svc := &fakeAdminCollectionsBatch{
		fakeAdminCollections: newFakeAdminCollections(),
		replaceRes:           handlers.AdminCollectionItemsSyncResult{ItemCount: 2, Matched: 2, Unmatched: 1, Removed: 1, UnmatchedSample: []handlers.AdminCollectionUnmatchedItem{{Index: 2, Reason: "not_found", Ref: "imdb:tt999"}}},
		patchRes:             handlers.AdminCollectionItemsSyncResult{ItemCount: 3, Matched: 2, Unmatched: 0, Removed: 1, UnmatchedSample: []handlers.AdminCollectionUnmatchedItem{}},
	}
	deps, _ := libraryDeps(t)
	deps.AdminCollections = svc
	h := newTestHandler(t, deps)

	// Capabilities advertise batch support and limits.
	capRes := do(t, h, http.MethodGet, Prefix+"/admin/collections/capabilities", "", bearer(adminToken))
	if capRes.Code != http.StatusOK {
		t.Fatalf("capabilities status = %d: %s", capRes.Code, capRes.Body)
	}
	var caps AdminCollectionCapabilityOutputBody
	if err := json.Unmarshal(capRes.Body.Bytes(), &caps); err != nil {
		t.Fatalf("decode capabilities: %v", err)
	}
	if !caps.ItemsBatch || caps.MaxItemsPerReplace != handlers.AdminCollectionMaxReplaceItems || caps.MaxItemsPerPatch != handlers.AdminCollectionMaxPatchItems {
		t.Fatalf("capabilities = %+v, want items_batch=true and configured caps", caps)
	}

	// Capture items-order ETag.
	orderRes := do(t, h, http.MethodGet, Prefix+"/admin/collections/c1/items/order", "", bearer(adminToken))
	if orderRes.Code != http.StatusOK {
		t.Fatalf("items/order status = %d: %s", orderRes.Code, orderRes.Body)
	}
	etag := orderRes.Header().Get("ETag")
	if etag == "" {
		t.Fatal("missing items-order ETag")
	}

	// Missing If-Match -> 428 precondition required.
	res := do(t, h, http.MethodPut, Prefix+"/admin/collections/c1/items", `{"items":[{"content_id":"m1"}]}`, bearer(adminToken))
	requireProblem(t, res, TypePreconditionRequired)

	// Null or omitted items -> 422 before hitting service.
	withMatch := with(bearer(adminToken), "If-Match", etag)
	res = do(t, h, http.MethodPut, Prefix+"/admin/collections/c1/items", `{"items":null}`, withMatch)
	requireProblem(t, res, TypeValidationFailed)
	res = do(t, h, http.MethodPut, Prefix+"/admin/collections/c1/items", `{}`, withMatch)
	requireProblem(t, res, TypeValidationFailed)
	if svc.replaceCalls != 0 {
		t.Fatalf("replaceCalls = %d, want 0 after validation refusals", svc.replaceCalls)
	}

	// Valid guarded replace succeeds and returns updated ETag.
	res = do(t, h, http.MethodPut, Prefix+"/admin/collections/c1/items", `{"items":[{"content_id":"m1"},{"tmdb_id":"550","type":"movie"},{"imdb_id":"tt999"}]}`, withMatch)
	if res.Code != http.StatusOK {
		t.Fatalf("replace status = %d: %s", res.Code, res.Body)
	}
	newETag := res.Header().Get("ETag")
	if newETag == "" || newETag == etag {
		t.Fatalf("expected updated ETag, got %q (was %q)", newETag, etag)
	}
	if svc.lastExpected == nil || *svc.lastExpected != 1 {
		t.Fatalf("expected revision = %v, want 1", svc.lastExpected)
	}
	var body AdminOverlayItemsSyncResult
	if err := json.Unmarshal(res.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode replace response: %v", err)
	}
	if body.ItemCount != 2 || body.Matched != 2 || body.Unmatched != 1 || body.Removed != 1 {
		t.Fatalf("replace body = %+v", body)
	}

	// Another editor adds a member after commit but before PUT returns.
	svc.interveningEdit = true
	stale := do(t, h, http.MethodPut, Prefix+"/admin/collections/c1/items", `{"items":[{"content_id":"m1"}]}`, with(bearer(adminToken), "If-Match", newETag))
	if stale.Code != http.StatusOK || stale.Header().Get("ETag") == "" {
		t.Fatalf("replace: %d %s", stale.Code, stale.Body)
	}
	svc.interveningEdit = false
	retry := do(t, h, http.MethodPut, Prefix+"/admin/collections/c1/items", `{"items":[]}`, with(bearer(adminToken), "If-Match", stale.Header().Get("ETag")))
	requireProblem(t, retry, TypePreconditionFailed)

	// Wildcard If-Match: * with explicit empty array clears cleanly.
	wildcardHeaders := with(bearer(adminToken), "If-Match", "*")
	res = do(t, h, http.MethodPut, Prefix+"/admin/collections/c1/items", `{"items":[]}`, wildcardHeaders)
	if res.Code != http.StatusOK {
		t.Fatalf("wildcard clear status = %d: %s", res.Code, res.Body)
	}
	if svc.lastExpected == nil || *svc.lastExpected != -1 {
		t.Fatalf("wildcard revision = %v, want -1", svc.lastExpected)
	}

	// Stale revision mismatch returns 412 with current validator.
	svc.replaceErr = catalogsvc.ErrLibraryCollectionRevisionMismatch
	withCurrent := with(bearer(adminToken), "If-Match", res.Header().Get("ETag"))
	res = do(t, h, http.MethodPut, Prefix+"/admin/collections/c1/items", `{"items":[{"content_id":"m1"}]}`, withCurrent)
	requireProblem(t, res, TypePreconditionFailed)

	// PATCH is unguarded and forwards add & remove refs.
	res = do(t, h, http.MethodPatch, Prefix+"/admin/collections/c1/items", `{"add":[{"imdb_id":"tt0137523"}],"remove":[{"content_id":"m1"}]}`, bearer(adminToken))
	if res.Code != http.StatusOK {
		t.Fatalf("patch status = %d: %s", res.Code, res.Body)
	}
	if svc.patchCalls != 1 || len(svc.lastAdd) != 1 || len(svc.lastRemove) != 1 {
		t.Fatalf("patch calls=%d add=%d remove=%d", svc.patchCalls, len(svc.lastAdd), len(svc.lastRemove))
	}

	// Non-manual collection returns 409 conflict.
	svc.patchErr = catalogsvc.ErrLibraryCollectionNotManual
	res = do(t, h, http.MethodPatch, Prefix+"/admin/collections/c1/items", `{"add":[{"content_id":"m1"}]}`, bearer(adminToken))
	requireProblem(t, res, TypeConflict)
}
