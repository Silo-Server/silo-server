package catalog

import (
	"encoding/json"
	"fmt"
	"slices"
	"testing"

	"github.com/Silo-Server/silo-server/internal/access"
)

// A smart collection's limit picks its members before a Jellyfin app's folder
// filter or named lookup narrows them, so neither lets in a title the limit
// left out. A named lookup keeps out members the viewer may not see too.
func TestSmartCollectionLimitHoldsUnderFolderFilterAndNamedLookupDB(t *testing.T) {
	f := newHideWatchedFixture(t)
	batchEquivExec(t, f.pool, `UPDATE media_items SET content_rating = 'PG', content_rating_age = 10 WHERE content_id = ANY($1)`, f.movies)
	batchEquivExec(t, f.pool, `UPDATE media_items SET type = 'series' WHERE content_id = $1`, f.movies[0])
	batchEquivExec(t, f.pool, `UPDATE media_items SET content_rating = 'R', content_rating_age = 17 WHERE content_id = $1`, f.movies[1])
	c, err := f.repo.Create(t.Context(), CreateLibraryCollectionInput{
		LibraryID: f.library, Slug: f.movies[0] + "-limit", Title: "limit", CollectionType: "smart", Visibility: "visible",
		QueryDefinition: json.RawMessage(fmt.Sprintf(`{"media_scope":"video","library_ids":[%d],"match":"all","groups":[],"limit":2,"sort":{"field":"title","order":"asc"}}`, f.library)),
	})
	if err != nil {
		t.Fatal(err)
	}

	movies, total, err := f.resolver.LibraryCollectionPageWithOptions(t.Context(), c, CollectionPageOptions{Access: f.other, Sort: LibraryCollectionOwnSort(c), OwnOrder: true, MoviesOnly: true}, 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(movies, f.movies[1:2]) || total != 1 {
		t.Errorf("movies = %v (total %d), want %v", movies, total, f.movies[1:2])
	}

	child := f.other
	child.MaturityLimits = access.MaturityLimits{MaxContentRating: "PG-13"}
	for name, tc := range map[string]struct {
		viewer AccessFilter
		want   []string
	}{
		"adult": {f.other, f.movies[:2]},
		// The limit counts what the viewer may see, as the listing does.
		"child": {child, []string{f.movies[0], f.movies[2]}},
	} {
		got, err := f.resolver.MatchingLibraryCollectionIDs(t.Context(), c, tc.viewer, f.movies, false)
		if err != nil {
			t.Fatal(err)
		}
		slices.Sort(got)
		if !slices.Equal(got, tc.want) {
			t.Errorf("%s: named members = %v, want %v", name, got, tc.want)
		}
	}
}
