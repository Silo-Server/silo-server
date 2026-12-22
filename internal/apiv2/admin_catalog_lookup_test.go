package apiv2

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	catalogpkg "github.com/Silo-Server/silo-server/internal/catalog"
)

type fakeAdminCatalogLookup struct {
	AdminCatalogItemsService
	calls int
	res   catalogpkg.AdminCatalogLookupResult
}

func (f *fakeAdminCatalogLookup) LookupAdminCatalogItems(_ context.Context, _ []catalogpkg.AdminCatalogLookupRef, _ catalogpkg.AdminCatalogItemFilter) (catalogpkg.AdminCatalogLookupResult, error) {
	f.calls++
	return f.res, nil
}

func TestAdminCatalogLookupEndpoint(t *testing.T) {
	svc := &fakeAdminCatalogLookup{
		res: catalogpkg.AdminCatalogLookupResult{
			Items:     []catalogpkg.AdminCatalogItem{{ContentID: "m1", Type: "movie", Title: "Heat", LibraryIDs: []int{1}, AddedAt: fixedTime()}},
			Unmatched: []catalogpkg.AdminCatalogLookupUnmatched{{Index: 1, Reason: "not_found", Ref: "imdb:tt999"}},
		},
	}
	deps, _ := libraryDeps(t)
	deps.AdminCatalogItems = svc
	h := newTestHandler(t, deps)

	// Invalid refs fail with 422 before calling service.
	for _, body := range []string{
		`{"items":[]}`,
		`{"items":[{}]}`,
		`{"items":[{"tmdb_id":"550"}]}`,
		`{"items":[{"content_id":"m1","imdb_id":"tt0137523"}]}`,
	} {
		requireProblem(t, do(t, h, http.MethodPost, Prefix+"/admin/catalog/items/lookup", body, bearer(adminToken)), TypeValidationFailed)
	}
	if svc.calls != 0 {
		t.Fatalf("calls = %d, want 0", svc.calls)
	}

	res := do(t, h, http.MethodPost, Prefix+"/admin/catalog/items/lookup", `{"items":[{"tmdb_id":"949","type":"movie"},{"imdb_id":"tt999"}]}`, bearer(adminToken))
	if res.Code != http.StatusOK {
		t.Fatalf("lookup status = %d: %s", res.Code, res.Body)
	}
	var out AdminCatalogLookupResult
	if err := json.Unmarshal(res.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode lookup: %v", err)
	}
	if len(out.Items) != 1 || out.Items[0].ContentID != "m1" || len(out.Unmatched) != 1 || out.Unmatched[0].Index != 1 {
		t.Fatalf("lookup body = %+v", out)
	}
}
