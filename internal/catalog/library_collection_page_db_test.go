package catalog

import (
	"encoding/json"
	"fmt"
	"slices"
	"testing"

	"github.com/Silo-Server/silo-server/internal/access"
)

// A Jellyfin app's folder filter and named lookup read a smart collection's
// members as its page does. A limit picks them first, so neither lets in a
// title it left out, and neither returns one the viewer may not see. With no
// limit the members are matched by a separate query.
func TestSmartCollectionFolderFilterAndNamedLookupKeepItsMembersDB(t *testing.T) {
	f := newHideWatchedFixture(t)
	batchEquivExec(t, f.pool, `UPDATE media_items SET content_rating = 'PG', content_rating_age = 10 WHERE content_id = ANY($1)`, f.movies)
	batchEquivExec(t, f.pool, `UPDATE media_items SET type = 'series' WHERE content_id = $1`, f.movies[0])
	batchEquivExec(t, f.pool, `UPDATE media_items SET content_rating = 'R', content_rating_age = 17 WHERE content_id = $1`, f.movies[1])
	child := f.other
	child.MaturityLimits = access.MaturityLimits{MaxContentRating: "PG-13"}
	series, restricted, last := f.movies[0], f.movies[1], f.movies[2]

	for name, tc := range map[string]struct {
		limit                string
		viewer               AccessFilter
		wantMovies, wantName []string
	}{
		"limited, adult": {`"limit":2,`, f.other, []string{restricted}, []string{series, restricted}},
		// The limit counts what the viewer may see, as the page does.
		"limited, child":   {`"limit":2,`, child, []string{last}, []string{series, last}},
		"unlimited, adult": {``, f.other, []string{restricted, last}, f.movies},
		"unlimited, child": {``, child, []string{last}, []string{series, last}},
	} {
		t.Run(name, func(t *testing.T) {
			c, err := f.repo.Create(t.Context(), CreateLibraryCollectionInput{
				LibraryID: f.library, Slug: f.movies[0] + "-" + name, Title: name, CollectionType: "smart", Visibility: "visible",
				QueryDefinition: json.RawMessage(fmt.Sprintf(`{"media_scope":"video","library_ids":[%d],"match":"all","groups":[],%s"sort":{"field":"title","order":"asc"}}`, f.library, tc.limit)),
			})
			if err != nil {
				t.Fatal(err)
			}
			movies, total, err := f.resolver.LibraryCollectionPageWithOptions(t.Context(), c, CollectionPageOptions{Access: tc.viewer, Sort: LibraryCollectionOwnSort(c), OwnOrder: true, MoviesOnly: true}, 0, 10)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(movies, tc.wantMovies) || total != len(tc.wantMovies) {
				t.Errorf("movies = %v (total %d), want %v", movies, total, tc.wantMovies)
			}
			named, err := f.resolver.MatchingLibraryCollectionIDs(t.Context(), c, tc.viewer, append([]string{"unknown"}, f.movies...), true)
			if err != nil {
				t.Fatal(err)
			}
			slices.Sort(named)
			if !slices.Equal(named, tc.wantName) {
				t.Errorf("named members = %v, want %v", named, tc.wantName)
			}
		})
	}
}
