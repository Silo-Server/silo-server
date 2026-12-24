package apiv2

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/api/handlers"
	apimw "github.com/Silo-Server/silo-server/internal/api/middleware"
	catalogpkg "github.com/Silo-Server/silo-server/internal/catalog"
)

// adminCatalogResolver gives account 7's profiles access of their own, unlike
// the acting administrator's (account 2, unrestricted), so a test can tell
// whose filter reached the catalog. p-kid is limited to libraries 3 and 4 and
// a TV-Y7 ceiling and hides library 4; p-owner is unrestricted and hides 2;
// p-unread's settings cannot be read.
type adminCatalogResolver struct{}

func (adminCatalogResolver) Resolve(ctx context.Context, in access.ResolveInput) (access.Scope, error) {
	scope, err := fakeResolver{}.Resolve(ctx, in)
	if err != nil || in.UserID != 7 {
		return scope, err
	}
	switch in.ProfileID {
	case "p-kid":
		scope.LibrariesRestricted, scope.AllowedLibraryIDs = true, []int{3, 4}
		scope.MaxContentRating, scope.PreferredMetadataLanguage, scope.CardAvailability = "TV-Y7", "de", true
	case "p-owner":
	}
	return scope, nil
}

// adminCatalogFake records the viewer each catalog seam received.
type adminCatalogFake struct {
	*fakeCatalog
	filtersViewer handlers.ItemViewer
}

func (f *adminCatalogFake) Filters(ctx context.Context, v handlers.ItemViewer, req catalogpkg.CatalogRequest, technical bool) (handlers.CatalogFiltersView, error) {
	f.filtersViewer = v
	return f.fakeCatalog.Filters(ctx, v, req, technical)
}

// fakeProfileLibraries records the scope the profile library list received.
type fakeProfileLibraries struct {
}

func (*fakeProfileLibraries) ListUserLibraries(context.Context, int, bool) ([]handlers.UserLibraryView, error) {
	panic("unused")
}

func (f *fakeProfileLibraries) ListProfileLibraries(_ context.Context, scope access.Scope, includeHidden bool) ([]handlers.UserLibraryView, error) {
	panic("unused")
}

func adminProfileCatalogHandler(t *testing.T) (http.Handler, *adminCatalogFake, *fakeProfileLibraries) {
	t.Helper()
	deps, base := catalogDeps(t)
	fake := &adminCatalogFake{fakeCatalog: base}
	libraries := &fakeProfileLibraries{}
	deps.CatalogBrowse, deps.CatalogItems = fake, fake
	deps.AdminAccounts = fixtureAdminAccounts()
	deps.UserLibraries = libraries
	deps.ViewerAccess = apimw.NewViewerAccessMiddleware(adminCatalogResolver{})
	return NewHandler(deps), fake, libraries
}

const adminProfileCatalogBase = Prefix + "/admin/users/7/profiles/"

// adminProfileCatalogRequests is one request per operation, for profile.
func adminProfileCatalogRequests(profile string) []struct{ method, path, body string } {
	base := adminProfileCatalogBase + profile
	return []struct{ method, path, body string }{
		{http.MethodGet, base + "/catalog?q=heat&type=movie", ""},
		{http.MethodPost, base + "/catalog/query", `{"q":"heat","type":"movie"}`},
		{http.MethodGet, base + "/catalog/filters?type=movie", ""},
		{http.MethodGet, base + "/catalog/items/movie:heat-1995", ""},
		{http.MethodGet, base + "/libraries", ""},
	}
}

// The catalog reads run under the addressed profile's own access, content
// access only (its hidden library 4 included), and report its account's
// state, never the acting administrator's.
func TestAdminProfileCatalogReadsAsTheTargetProfile(t *testing.T) {
	h, fake, _ := adminProfileCatalogHandler(t)
	for _, c := range adminProfileCatalogRequests("p-kid")[:4] {
		fake.lastViewer, fake.filtersViewer = handlers.ItemViewer{}, handlers.ItemViewer{}
		rec := do(t, h, c.method, c.path, c.body, actingRequestAdmin)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s %s = %d: %s", c.method, c.path, rec.Code, rec.Body.String())
		}
		v := fake.lastViewer
		if strings.Contains(c.path, "/filters") {
			v = fake.filtersViewer
		}
		if v.UserID != 7 || v.ProfileID != "p-kid" || v.Access.UserID != 7 || v.Access.ProfileID != "p-kid" ||
			!slices.Equal(v.Access.AllowedLibraryIDs, []int{3, 4}) || v.Access.MaxContentRating != "TV-Y7" ||
			v.Access.ProfilePreferredLanguage != "de" || !v.IncludeCardAvailability || !v.SkipWatchlistPromotion {
			t.Fatalf("%s %s: viewer = %+v, want account 7's p-kid, read-only", c.method, c.path, v)
		}
	}
}
