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
	// The catalog dates reverse the order the titles entered the library.
	for i, id := range f.movies {
		batchEquivExec(t, f.pool, `UPDATE media_items SET created_at = '2024-01-01'::timestamptz + $2 * interval '1 day' WHERE content_id = $1`, id, i)
		batchEquivExec(t, f.pool, `UPDATE media_item_libraries SET first_seen_at = '2024-01-01'::timestamptz - $2 * interval '1 day' WHERE content_id = $1`, id, i)
	}
	episode := f.movies[0] + "-episode"
	batchEquivExec(t, f.pool, `INSERT INTO episodes (content_id, series_id, season_number, episode_number, title) VALUES ($1, $2, 1, 1, 'One')`, episode, f.movies[0])
	t.Cleanup(func() { batchEquivExec(t, f.pool, `DELETE FROM episodes WHERE content_id = $1`, episode) })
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
				QueryDefinition: json.RawMessage(fmt.Sprintf(`{"media_scope":"video","library_ids":[%d],"match":"all","groups":[],%s"sort":{"field":"added_at","order":"desc"}}`, f.library, tc.limit)),
			})
			if err != nil {
				t.Fatal(err)
			}
			movies, total, err := f.resolver.LibraryCollectionPage(t.Context(), c, CollectionPageOptions{Access: tc.viewer, Sort: LibraryCollectionOwnSort(c), OwnOrder: true, MoviesOnly: true}, 0, 10)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(movies, tc.wantMovies) || total != len(tc.wantMovies) {
				t.Errorf("movies = %v (total %d), want %v", movies, total, tc.wantMovies)
			}
			// Naming an episode finds the member series it belongs to.
			named, err := f.resolver.MatchingLibraryCollectionIDs(t.Context(), c, tc.viewer, []string{"unknown", episode, restricted, last}, true)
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
