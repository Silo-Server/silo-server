package apiv2

import (
	"context"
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
	return catalogpkg.AdminMetadataItemPage{Items: []catalogpkg.AdminMetadataItem{{
		ContentID: "series-1", Type: "series", Title: "Show", Year: 2010, Status: "matched", LibraryIDs: []int{3, 4},
		LockCount: 2, MissingArtwork: true, SortKey: "show",
	}}, HasMore: true}, nil
}

func adminMetadataItemsFixtureCases() []fixtureCase {
	return []fixtureCase{{name: "admin_metadata_items", operationID: "listAdminMetadataItems", method: http.MethodGet, path: Prefix + "/admin/metadata/items?limit=1&filter=locked", headers: bearer(adminToken), status: 200, schema: "#/components/schemas/AdminMetadataItemCollection", assertHeaders: []string{"Content-Type"}, scenario: "Metadata Manager rows carry lock and artwork facts with a filter-bound cursor."}}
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
