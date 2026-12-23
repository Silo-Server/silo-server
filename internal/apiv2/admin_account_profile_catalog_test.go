package apiv2

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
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
	if in.UserID == 7 && in.ProfileID == "p-unread" {
		// p-unread's settings could not be read, so its hidden libraries are
		// unknown (access.ViewerPreferences.Degraded).
		return access.Scope{UserID: 7, ProfileID: in.ProfileID, ProfileVerified: true, PreferencesDegraded: true}, nil
	}
	scope, err := fakeResolver{}.Resolve(ctx, in)
	if err != nil || in.UserID != 7 {
		return scope, err
	}
	switch in.ProfileID {
	case "p-kid":
		scope.LibrariesRestricted, scope.AllowedLibraryIDs = true, []int{3, 4}
		scope.MaxContentRating, scope.PreferredMetadataLanguage, scope.CardAvailability = "TV-Y7", "de", true
		if !in.ContentAccessOnly {
			scope.AllowedLibraryIDs, scope.HiddenLibraryIDs = []int{3}, []int{4}
		}
	case "p-owner":
		if !in.ContentAccessOnly {
			scope.DisabledLibraryIDs = []int{2}
		}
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
	calls         int
	scope         access.Scope
	includeHidden bool
}

func (*fakeProfileLibraries) ListUserLibraries(context.Context, int, bool) ([]handlers.UserLibraryView, error) {
	return nil, nil
}

func (f *fakeProfileLibraries) ListProfileLibraries(_ context.Context, scope access.Scope, includeHidden bool) ([]handlers.UserLibraryView, error) {
	f.calls++
	f.scope, f.includeHidden = scope, includeHidden
	views := []handlers.UserLibraryView{{ID: 3, Name: "Kids", Type: "movies"}}
	if includeHidden {
		views = append(views, handlers.UserLibraryView{ID: 4, Name: "Cartoons", Type: "series", HiddenByProfile: true})
	}
	return views, nil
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

func TestAdminProfileCatalogRequiresAnAdministrator(t *testing.T) {
	h, fake, libraries := adminProfileCatalogHandler(t)
	for _, c := range adminProfileCatalogRequests("p-kid") {
		requireProblem(t, do(t, h, c.method, c.path, c.body, bearer(memberToken)), TypePermissionDenied)
	}
	if fake.lastViewer.ProfileID != "" || fake.filtersViewer.ProfileID != "" || libraries.calls != 0 {
		t.Fatalf("a member reached the services: %+v %+v %d", fake.lastViewer, fake.filtersViewer, libraries.calls)
	}
}

func TestAdminProfileCatalogUnknownProfileIsNotFound(t *testing.T) {
	h, fake, libraries := adminProfileCatalogHandler(t)
	for _, c := range adminProfileCatalogRequests("p-elsewhere") {
		requireProblem(t, do(t, h, c.method, c.path, c.body, actingRequestAdmin), TypeNotFound)
	}
	if fake.lastViewer.ProfileID != "" || fake.filtersViewer.ProfileID != "" || libraries.calls != 0 {
		t.Fatalf("a foreign profile reached the services: %+v %+v %d", fake.lastViewer, fake.filtersViewer, libraries.calls)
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

// An administrator's catalog read never promotes the profile's watchlist
// titles (a write), on item detail or on a watchlist-source page; the
// profile's own reads still do.
func TestAdminProfileCatalogReadsDoNotPromoteTheWatchlist(t *testing.T) {
	h, fake, _ := adminProfileCatalogHandler(t)
	base := adminProfileCatalogBase + "p-owner/catalog"
	for _, path := range []string{base + "/items/movie:heat-1995", base + "?source=watchlist"} {
		fake.lastViewer = handlers.ItemViewer{}
		if rec := do(t, h, http.MethodGet, path, "", actingRequestAdmin); rec.Code != http.StatusOK || !fake.lastViewer.SkipWatchlistPromotion {
			t.Fatalf("%s = %d, viewer %+v: want a read that skips promotion", path, rec.Code, fake.lastViewer)
		}
	}
	for _, path := range []string{Prefix + "/catalog/items/movie:heat-1995", Prefix + "/catalog?source=watchlist"} {
		fake.lastViewer = handlers.ItemViewer{SkipWatchlistPromotion: true}
		if rec := do(t, h, http.MethodGet, path, "", actingRequestAdmin); rec.Code != http.StatusOK || fake.lastViewer.SkipWatchlistPromotion {
			t.Fatalf("own read %s = %d, viewer %+v: want promotion kept", path, rec.Code, fake.lastViewer)
		}
	}
}

// Without a cursor signing secret no catalog page can carry its cursors:
// the profile's own and the administrator's lists answer 503 before the
// catalog is read, not 500 after.
func TestCatalogPagesWithoutCursorSecretAreUnavailable(t *testing.T) {
	deps, base := catalogDeps(t)
	deps.CursorSecret = nil
	deps.AdminAccounts = fixtureAdminAccounts()
	deps.ViewerAccess = apimw.NewViewerAccessMiddleware(adminCatalogResolver{})
	h := NewHandler(deps)
	for _, c := range []struct{ method, path, body string }{
		{http.MethodGet, Prefix + "/catalog?type=movie", ""},
		{http.MethodGet, adminProfileCatalogBase + "p-kid/catalog?type=movie", ""},
		{http.MethodPost, adminProfileCatalogBase + "p-kid/catalog/query", `{"type":"movie"}`},
	} {
		requireProblem(t, do(t, h, c.method, c.path, c.body, actingRequestAdmin), TypeDependencyUnavailable)
	}
	if base.lastViewer.ProfileID != "" {
		t.Fatalf("the catalog was read without a secret: %+v", base.lastViewer)
	}
}

func TestAdminProfileCatalogRefusesSectionSource(t *testing.T) {
	h, fake, _ := adminProfileCatalogHandler(t)
	base := adminProfileCatalogBase + "p-kid/catalog"
	requireProblemAt(t, requireProblem(t, do(t, h, http.MethodGet, base+"?source=section&section_id=s-continue", "", actingRequestAdmin), TypeValidationFailed), "query.source", codeInvalid)
	requireProblemAt(t, requireProblem(t, do(t, h, http.MethodPost, base+"/query", `{"source":"section","section_id":"s-continue"}`, actingRequestAdmin), TypeValidationFailed), "body.source", codeInvalid)
	if fake.lastViewer.ProfileID != "" {
		t.Fatalf("a section browse reached the catalog: %+v", fake.lastViewer)
	}
}

// A page cursor continues only the listing of the profile it was minted for:
// not another profile's, and not the administrator's own catalog.
func TestAdminProfileCatalogCursorsStayWithTheirTarget(t *testing.T) {
	h, _, _ := adminProfileCatalogHandler(t)
	query := "?type=movie&limit=1"
	rec := do(t, h, http.MethodGet, adminProfileCatalogBase+"p-owner/catalog"+query, "", actingRequestAdmin)
	var page struct {
		Page struct {
			NextCursor string `json:"next_cursor"`
		} `json:"page"`
	}
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &page) != nil || page.Page.NextCursor == "" {
		t.Fatalf("first page = %d: %s", rec.Code, rec.Body.String())
	}
	next := query + "&cursor=" + url.QueryEscape(page.Page.NextCursor)
	if rec := do(t, h, http.MethodGet, adminProfileCatalogBase+"p-owner/catalog"+next, "", actingRequestAdmin); rec.Code != http.StatusOK {
		t.Fatalf("same profile, next page = %d: %s", rec.Code, rec.Body.String())
	}
	// p-primary reads the catalog with the same access as p-owner, so only
	// the profile in the binding tells the two apart; p-kid's access differs.
	for _, profile := range []string{"p-primary", "p-kid"} {
		requireProblem(t, do(t, h, http.MethodGet, adminProfileCatalogBase+profile+"/catalog"+next, "", actingRequestAdmin), TypeInvalidCursor)
	}
	requireProblem(t, do(t, h, http.MethodGet, Prefix+"/catalog"+next, "", actingRequestAdmin), TypeInvalidCursor)
}

// The library list gets the profile's browsing scope, hidden libraries
// applied, so the service can tell them apart; include_hidden passes through.
func TestAdminProfileLibrariesResolveTheBrowsingScope(t *testing.T) {
	h, _, libraries := adminProfileCatalogHandler(t)
	path := adminProfileCatalogBase + "p-kid/libraries"
	rec := do(t, h, http.MethodGet, path, "", actingRequestAdmin)
	if rec.Code != http.StatusOK || libraries.includeHidden || libraries.scope.UserID != 7 || libraries.scope.ProfileID != "p-kid" ||
		!slices.Equal(libraries.scope.AllowedLibraryIDs, []int{3}) || !slices.Equal(libraries.scope.HiddenLibraryIDs, []int{4}) {
		t.Fatalf("list = %d %s; scope %+v include_hidden %v", rec.Code, rec.Body.String(), libraries.scope, libraries.includeHidden)
	}
	rec = do(t, h, http.MethodGet, path+"?include_hidden=true", "", actingRequestAdmin)
	var body struct {
		Items []struct {
			ID     string `json:"id"`
			Hidden bool   `json:"hidden_by_profile"`
		} `json:"items"`
	}
	if rec.Code != http.StatusOK || !libraries.includeHidden || json.Unmarshal(rec.Body.Bytes(), &body) != nil ||
		len(body.Items) != 2 || body.Items[0].Hidden || body.Items[1].ID != "4" || !body.Items[1].Hidden {
		t.Fatalf("include_hidden = %d: %s", rec.Code, rec.Body.String())
	}
	// Without the profile's settings the hidden libraries are unknown; the
	// list refuses rather than report them as browsed.
	rec = do(t, h, http.MethodGet, adminProfileCatalogBase+"p-unread/libraries?include_hidden=true", "", actingRequestAdmin)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("unreadable settings = %d: %s", rec.Code, rec.Body.String())
	}
}
