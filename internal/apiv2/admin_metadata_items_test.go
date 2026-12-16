package apiv2

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"testing"

	apimw "github.com/Silo-Server/silo-server/internal/api/middleware"
	catalogpkg "github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
)

type fakeAdminMetadataItems struct {
	calls  int
	filter catalogpkg.AdminMetadataItemFilter
	after  *catalogpkg.AdminMetadataItemCursor
	limit  int
}

func (f *fakeAdminMetadataItems) ListAdminMetadataItems(_ context.Context, filter catalogpkg.AdminMetadataItemFilter, after *catalogpkg.AdminMetadataItemCursor, limit int) (catalogpkg.AdminMetadataItemPage, error) {
	f.calls++
	f.filter, f.after, f.limit = filter, after, limit
	if after != nil {
		return catalogpkg.AdminMetadataItemPage{Items: []catalogpkg.AdminMetadataItem{}}, nil
	}
	return catalogpkg.AdminMetadataItemPage{Items: []catalogpkg.AdminMetadataItem{{
		ContentID: "series-1", Type: "series", Title: "Show", Year: 2010, Status: "matched", LibraryIDs: []int{3, 4},
		LockCount: 2, MissingArtwork: true, SortKey: "show",
	}}, HasMore: true}, nil
}

func adminMetadataItemsFixtureCases() []fixtureCase {
	return []fixtureCase{{name: "admin_metadata_items", operationID: "listAdminMetadataItems", method: http.MethodGet, path: Prefix + "/admin/metadata/items?limit=1&filter=locked", headers: bearer(adminToken), status: 200, schema: "#/components/schemas/AdminMetadataItemCollection", assertHeaders: []string{"Content-Type"}, scenario: "Metadata Manager rows carry lock and artwork facts with a filter-bound cursor."}}
}

// The listing passes its filters through, binds its cursor to them, rejects
// malformed filters before the service runs, and refuses non-administrators.
func TestListAdminMetadataItems(t *testing.T) {
	deps := pilotDeps(nil, nil)
	f := &fakeAdminMetadataItems{}
	deps.AdminMetadataItems = f
	deps.PermissionLibraryGates = curationLibraryGates(&models.User{ID: 1, Role: "user", Enabled: true, Permissions: []string{}})
	h := newTestHandler(t, deps)
	path := Prefix + "/admin/metadata/items"
	query := "?limit=1&library_id=3&q=+Show+&type=series&filter=locked&filter=missing_artwork"

	rec := do(t, h, http.MethodGet, path+query, "", bearer(adminToken))
	var out struct {
		Items []AdminMetadataItem `json:"items"`
		Page  struct {
			NextCursor string `json:"next_cursor"`
		} `json:"page"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("first page %d %s", rec.Code, rec.Body)
	}
	// An acting admin carries no curation scope: every library.
	wantFilter := catalogpkg.AdminMetadataItemFilter{LibraryID: 3, Type: "series", Search: "Show", Locked: true, MissingArtwork: true}
	if f.filter != wantFilter || f.limit != 1 || f.after != nil {
		t.Fatalf("service got filter %+v limit %d after %+v", f.filter, f.limit, f.after)
	}
	if len(out.Items) != 1 || out.Items[0].ContentID != "series-1" || out.Items[0].LockCount != 2 || !out.Items[0].MissingArtwork ||
		len(out.Items[0].LibraryIDs) != 2 || out.Items[0].LibraryIDs[0] != "3" || out.Page.NextCursor == "" {
		t.Fatalf("first page body %s", rec.Body)
	}

	rec = do(t, h, http.MethodGet, path+query+"&cursor="+out.Page.NextCursor, "", bearer(adminToken))
	if rec.Code != http.StatusOK || f.after == nil || *f.after != (catalogpkg.AdminMetadataItemCursor{SortKey: "show", ContentID: "series-1"}) {
		t.Fatalf("next page %d %s after %+v", rec.Code, rec.Body, f.after)
	}

	before := f.calls
	refused := []struct {
		name, url, token string
		status           int
	}{
		{"cursor from another filter", path + "?limit=1&filter=locked&cursor=" + out.Page.NextCursor, adminToken, http.StatusBadRequest},
		{"unknown filter", path + "?filter=hidden", adminToken, http.StatusUnprocessableEntity},
		{"episode type", path + "?type=episode", adminToken, http.StatusUnprocessableEntity},
		{"bad library", path + "?library_id=x", adminToken, http.StatusUnprocessableEntity},
		{"neither administrator nor curator", path, memberToken, http.StatusForbidden},
	}
	for _, tc := range refused {
		if rec := do(t, h, http.MethodGet, tc.url, "", bearer(tc.token)); rec.Code != tc.status {
			t.Errorf("%s: %d %s, want %d", tc.name, rec.Code, rec.Body, tc.status)
		}
	}
	if f.calls != before {
		t.Fatalf("refused requests reached the service %d times", f.calls-before)
	}
}

// A metadata curator lists too, held to the libraries assigned to them.
func TestListAdminMetadataItemsCurator(t *testing.T) {
	deps := pilotDeps(nil, nil)
	f := &fakeAdminMetadataItems{}
	deps.AdminMetadataItems = f
	deps.PermissionLibraryGates = curationLibraryGates(&models.User{ID: 1, Role: "user", Enabled: true, LibraryIDs: []int{3, 4}, Permissions: []string{"metadata_curation"}})
	h := newTestHandler(t, deps)

	rec := do(t, h, http.MethodGet, Prefix+"/admin/metadata/items?limit=1", "", bearer(memberToken))
	if rec.Code != http.StatusOK {
		t.Fatalf("curator listing %d %s", rec.Code, rec.Body)
	}
	if f.filter.CurationScope == nil || !slices.Equal(f.filter.CurationScope.LibraryIDs, []int{3, 4}) {
		t.Fatalf("service got curation scope %+v, want libraries [3 4]", f.filter.CurationScope)
	}
}

// curationLibraryGates wires the real listing gate over one member account.
func curationLibraryGates(member *models.User) map[string]func(http.Handler) http.Handler {
	users := fakeUsers{map[int]*models.User{1: member, 2: {ID: 2, Role: "admin", Enabled: true}}}
	return map[string]func(http.Handler) http.Handler{
		"metadata_curation": apimw.NewPermissionMiddleware(users, nil, nil, nil).RequireMetadataCurationLibraries,
	}
}
