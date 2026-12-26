package catalog

import (
	"reflect"
	"slices"
	"strings"
	"testing"
)

// A viewer cannot tell a title they may not see from one that does not exist.
// Every search of an index of the whole shelf answers as if the index held only
// the titles they may see: the same titles, totals, pages and jumps.
//
// The index here knows no access at all and returns every match, so the filter
// Silo sends decides nothing. With SILO_TEST_MEILISEARCH_URL set, a Meilisearch
// that holds Silo's own documents takes its place.
func TestMeilisearchNeverTellsOfAHiddenTitleDB(t *testing.T) {
	shelf := newBookshelf(t)
	index := newSearchIndexOf(t, shelf.pool, shelf.prefix, shelf.visible(shelfViewer{}, forList, false))
	whole := index.search(t, index.ids)
	queries := []string{
		shelf.prefix,
		// The best match is a hidden title for some viewers. It must not make
		// the ones they may see look like poor matches.
		shelf.prefix + " adult", shelf.prefix + " rating or library", shelf.prefix + " rating or format",
		shelf.prefix + " zebra",
		// Only hidden titles have the last word for some viewers. How often a word is in
		// the index must not decide what they find.
		shelf.prefix + " fine movie", shelf.prefix + " movie adult", shelf.prefix + " fine adult", shelf.prefix + " fine zebra",
	}
	for account, viewer := range shelf.viewers {
		t.Run(viewer.name, func(t *testing.T) {
			t.Parallel()
			filter := shelf.filter(viewer)
			seen := shelf.visible(viewer, forList, false)
			only := index.search(t, shelf.visible(viewer, forList, true)) // with the documents of the editions they may see
			for _, query := range queries {
				got, want := searchShelfIndex(t, whole, account+1, query, filter), searchShelfIndex(t, only, account+1, query, filter)
				if !reflect.DeepEqual(got, want) {
					t.Errorf("%q tells of a hidden title:\n got %+v\nwant %+v", strings.TrimPrefix(query, shelf.prefix), got, want)
				}
			}
			found := slices.Sorted(slices.Values(searchShelfIndex(t, whole, account+1, shelf.prefix, filter)[0].ids))
			if !slices.Equal(found, seen) {
				t.Errorf("found %v, want %v", found, seen)
			}
		})
	}
}

// shelfSearch is everything one search tells its viewer.
type shelfSearch struct {
	how     string
	ids     []string
	total   int
	hasMore bool
	mode    string
	reason  string
}

// searchShelfIndex runs a query as a whole, page by page, by a jump, and by
// offset, as the older clients do. The account keeps the searches that later
// pages continue, a few at a time.
func searchShelfIndex(t *testing.T, provider *MeilisearchSearchProvider, account int, query string, filter AccessFilter) []shelfSearch {
	t.Helper()
	var told []shelfSearch
	search := func(how string, req CatalogSearchRequest) *CatalogSearchResult {
		t.Helper()
		req.Query, req.Access, req.SessionAccount = query, filter, account
		found, err := provider.Search(t.Context(), req)
		if err != nil {
			t.Fatalf("%s of %q: %v", how, query, err)
		}
		told = append(told, shelfSearch{how: how, ids: contentIDsFromMediaItems(found.Items), total: found.Total, hasMore: found.HasMore, mode: found.Mode, reason: found.FallbackReason})
		return found
	}
	page := search("whole", CatalogSearchRequest{CursorPaging: true, Limit: 200})
	scope, everything := page.CursorScope, len(page.Items)
	page = search("first page", CatalogSearchRequest{CursorPaging: true, Limit: 5})
	for page.Next != nil {
		page = search("next page", CatalogSearchRequest{CursorPaging: true, Limit: 5, Continuation: page.Next})
	}
	for _, position := range []int{1, everything, everything + 1} {
		search("jump", CatalogSearchRequest{CursorPaging: true, Limit: 5, Continuation: scope, Seek: &position})
	}
	for _, offset := range []int{0, 1, 5, 100} {
		search("offset", CatalogSearchRequest{Limit: 5, Offset: offset})
	}
	return told
}
