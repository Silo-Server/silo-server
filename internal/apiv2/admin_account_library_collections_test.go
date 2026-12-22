package apiv2

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"testing"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	apimw "github.com/Silo-Server/silo-server/internal/api/middleware"
)

// recordingCollectionPager answers two pages of one collection each and
// records the query it was asked.
type recordingCollectionPager struct {
	*fakeLibraryViews
	calls int
	q     handlers.LibraryServerCollectionsQuery
}

func (f *recordingCollectionPager) PageLibraryServerCollections(_ context.Context, q handlers.LibraryServerCollectionsQuery) (handlers.LibraryServerCollectionsPage, error) {
	f.calls++
	f.q = q
	first := q.After == nil
	c := handlers.LibraryCollectionView{ID: "c-2", Title: "Westerns", Visibility: "visible", CreatedAt: "2026-01-02T03:04:05Z", UpdatedAt: "2026-01-02T03:04:05Z"}
	if first {
		c.ID, c.Title, c.Visibility = "c-1", "Oscar Winners", "hidden"
	}
	page := handlers.LibraryServerCollectionsPage{Collections: []handlers.LibraryCollectionView{c}}
	if first {
		page.Next = &handlers.LibraryServerCollectionKey{Featured: true, SortOrder: 2, Title: c.Title, ID: c.ID}
	}
	return page, nil
}

func adminLibraryCollectionsHandler(t *testing.T, secret []byte) (http.Handler, *recordingCollectionPager) {
	t.Helper()
	deps, _ := catalogDeps(t)
	deps.CursorSecret = secret
	deps.AdminAccounts = fixtureAdminAccounts()
	deps.ViewerAccess = apimw.NewViewerAccessMiddleware(adminCatalogResolver{})
	pager := &recordingCollectionPager{fakeLibraryViews: &fakeLibraryViews{}}
	deps.LibraryCollections = pager
	return NewHandler(deps), pager
}

// The page is read under the addressed profile's content access (its hidden
// library 4 included, its rating ceiling applied), never the administrator's,
// and its cursors continue only that profile's listing of that library.
func TestAdminProfileLibraryCollections(t *testing.T) {
	h, pager := adminLibraryCollectionsHandler(t, []byte("catalog-cursor-key"))
	path := func(profile, library, query string) string {
		return adminProfileCatalogBase + profile + "/libraries/" + library + "/collections" + query
	}

	requireProblem(t, do(t, h, http.MethodGet, path("p-kid", "3", ""), "", bearer(memberToken)), TypePermissionDenied)
	requireProblem(t, do(t, h, http.MethodGet, path("p-elsewhere", "3", ""), "", actingRequestAdmin), TypeNotFound)
	if pager.calls != 0 {
		t.Fatal("a member or a foreign profile reached the collection pager")
	}

	rec := do(t, h, http.MethodGet, path("p-kid", "3", "?include_hidden=true&limit=1"), "", actingRequestAdmin)
	var page struct {
		Items []CuratedCollection `json:"items"`
		Page  struct {
			NextCursor string `json:"next_cursor"`
		} `json:"page"`
	}
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &page) != nil || len(page.Items) != 1 || page.Items[0].Visibility != "hidden" || page.Page.NextCursor == "" {
		t.Fatalf("first page = %d: %s", rec.Code, rec.Body)
	}
	q := pager.q
	if q.LibraryID != 3 || !q.IncludeHidden || q.Limit != 1 || q.After != nil || q.Access.UserID != 7 || q.Access.ProfileID != "p-kid" ||
		!slices.Equal(q.Access.AllowedLibraryIDs, []int{3, 4}) || q.Access.MaxContentRating != "TV-Y7" {
		t.Fatalf("query = %+v, want library 3 for account 7's p-kid under its content access", q)
	}

	next := "?include_hidden=true&limit=1&cursor=" + url.QueryEscape(page.Page.NextCursor)
	if rec := do(t, h, http.MethodGet, path("p-kid", "3", next), "", actingRequestAdmin); rec.Code != http.StatusOK ||
		pager.q.After == nil || pager.q.After.ID != "c-1" || !pager.q.After.Featured || pager.q.After.SortOrder != 2 {
		t.Fatalf("next page = %d %s, after %+v", rec.Code, rec.Body, pager.q.After)
	}
	calls := pager.calls
	for _, other := range []string{path("p-owner", "3", next), path("p-kid", "4", next), path("p-kid", "3", "?limit=1&cursor="+url.QueryEscape(page.Page.NextCursor))} {
		requireProblem(t, do(t, h, http.MethodGet, other, "", actingRequestAdmin), TypeInvalidCursor)
	}
	if pager.calls != calls {
		t.Fatal("a cursor from another listing reached the pager")
	}

	h, pager = adminLibraryCollectionsHandler(t, nil)
	requireProblem(t, do(t, h, http.MethodGet, path("p-kid", "3", ""), "", actingRequestAdmin), TypeDependencyUnavailable)
	if pager.calls != 0 {
		t.Fatal("the pager was read without a cursor secret")
	}
}
