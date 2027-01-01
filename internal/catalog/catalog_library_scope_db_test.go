package catalog

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/models"
)

// TestCatalogQueryRequestedLibraryOutsideAccessDB pins the catalog query
// source (GET /api/v1|v2/catalog?library_id=) to the viewer's library access:
// asking for a library outside the allowed set, or one that does not exist,
// must return nothing rather than fall back to an unscoped catalog. Both the
// offset and the cursor pager are checked, with their totals, for item and
// episode scopes.
func TestCatalogQueryRequestedLibraryOutsideAccessDB(t *testing.T) {
	episodeRepo, seriesID, _ := seedCompletionEpisodes(t, 4)
	pool := episodeRepo.pool
	ctx := t.Context()

	var seriesLibrary int
	var episodeID string
	if err := pool.QueryRow(ctx, `SELECT el.media_folder_id, e.content_id FROM episode_libraries el JOIN episodes e ON e.content_id = el.episode_id
		WHERE e.series_id = $1 ORDER BY el.media_folder_id, e.episode_number LIMIT 1`, seriesID).Scan(&seriesLibrary, &episodeID); err != nil {
		t.Fatal(err)
	}
	batchEquivExec(t, pool, `INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2) ON CONFLICT DO NOTHING`, seriesID, seriesLibrary)

	prefix := fmt.Sprintf("libscope-%d", time.Now().UnixNano())
	var allowedLibrary, hiddenLibrary int
	for _, id := range []*int{&allowedLibrary, &hiddenLibrary} {
		if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('movies', $1, true) RETURNING id`, prefix).Scan(id); err != nil {
			t.Fatal(err)
		}
	}
	allowedMovie, hiddenMovie := prefix+"-allowed", prefix+"-hidden"
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = ANY($1)`, []string{allowedMovie, hiddenMovie})
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id = ANY($1)`, []int{allowedLibrary, hiddenLibrary})
	})
	for _, movie := range []struct {
		id      string
		library int
	}{{allowedMovie, allowedLibrary}, {hiddenMovie, hiddenLibrary}} {
		batchEquivExec(t, pool, `INSERT INTO media_items (content_id, type, title, status, genres) VALUES ($1, 'movie', $1, 'released', '{}')`, movie.id)
		batchEquivExec(t, pool, `INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, movie.id, movie.library)
	}
	nonexistentLibrary := hiddenLibrary + 1_000_000

	resolver := NewCatalogResolver(NewBrowseRepository(pool), NewItemRepository(pool))
	cases := []struct {
		name      string
		scope     string
		requested int
		allowed   []int
		want      string // a seeded item that must be listed; "" means the result is empty
	}{
		{name: "movie in an inaccessible library", scope: "movie", requested: hiddenLibrary, allowed: []int{allowedLibrary}},
		{name: "unscoped in an inaccessible library", requested: hiddenLibrary, allowed: []int{allowedLibrary}},
		{name: "movie in a nonexistent library", scope: "movie", requested: nonexistentLibrary, allowed: []int{allowedLibrary}},
		{name: "episode in an inaccessible library", scope: "episode", requested: seriesLibrary, allowed: []int{allowedLibrary}},
		{name: "episode in a nonexistent library", scope: "episode", requested: nonexistentLibrary, allowed: []int{allowedLibrary}},
		{name: "movie in an accessible library", scope: "movie", requested: allowedLibrary, allowed: []int{allowedLibrary}, want: allowedMovie},
		{name: "episode in an accessible library", scope: "episode", requested: seriesLibrary, allowed: []int{seriesLibrary}, want: episodeID},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			filter := AccessFilter{AllowedLibraryIDs: tc.allowed}
			for _, cursor := range []bool{false, true} {
				req := CatalogRequest{
					Source:       CatalogSourceQuery,
					Query:        QueryDefinition{MediaScope: tc.scope, LibraryIDs: []int{tc.requested}},
					Limit:        50,
					CursorPaging: cursor,
				}
				result, err := resolver.Resolve(ctx, req, filter)
				if err != nil {
					t.Fatalf("cursor=%v: resolve: %v", cursor, err)
				}
				if tc.want == "" {
					if len(result.Items) != 0 || result.Total != 0 || result.HasMore {
						t.Fatalf("cursor=%v: got %d items, total %d, hasMore %v; want an empty result", cursor, len(result.Items), result.Total, result.HasMore)
					}
					continue
				}
				found := false
				for _, item := range result.Items {
					if item.ContentID == hiddenMovie {
						t.Fatalf("cursor=%v: listed an item from an inaccessible library", cursor)
					}
					found = found || item.ContentID == tc.want
				}
				if !found || result.Total == 0 {
					t.Fatalf("cursor=%v: %s missing from %d items (total %d)", cursor, tc.want, len(result.Items), result.Total)
				}
			}
		})
	}
}

// TestCatalogQueryWithoutLibraryLeavesOutItemsInNoLibraryDB covers issue
// #2818: a browse that names no library (GET /api/v2/catalog?type=movie) by
// an unrestricted viewer leaves out an item in no library, such as one whose
// file was renamed away and that only the scanner's file removal grace keeps,
// as that item's library page already does. The offset browse that v1 and
// source-order lists use leaves it out too. The genre filter values leave out
// a genre only that item carries, so no offered filter returns nothing.
func TestCatalogQueryWithoutLibraryLeavesOutItemsInNoLibraryDB(t *testing.T) {
	pool := newBatchEquivTestPool(t)
	ctx := t.Context()
	prefix := fmt.Sprintf("noLibrary-%d", time.Now().UnixNano())
	var library int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('movies', $1, true) RETURNING id`, prefix).Scan(&library); err != nil {
		t.Fatal(err)
	}
	member, orphan := prefix+"-member", prefix+"-orphan"
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = ANY($1)`, []string{member, orphan})
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id = $1`, library)
	})
	for _, id := range []string{member, orphan} {
		batchEquivExec(t, pool, `INSERT INTO media_items (content_id, type, title, status, genres) VALUES ($1, 'movie', $1, 'unmatched', ARRAY[$1])`, id)
	}
	batchEquivExec(t, pool, `INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, member, library)

	resolver := NewCatalogResolver(NewBrowseRepository(pool), NewItemRepository(pool))
	for _, cursor := range []bool{false, true} {
		result, err := resolver.Resolve(ctx, CatalogRequest{
			Source:       CatalogSourceQuery,
			Query:        QueryDefinition{MediaScope: "movie"},
			NamePrefix:   prefix,
			Limit:        50,
			CursorPaging: cursor,
		}, AccessFilter{})
		if err != nil {
			t.Fatalf("cursor=%v: resolve: %v", cursor, err)
		}
		if len(result.Items) != 1 || result.Items[0].ContentID != member || result.Total != 1 {
			ids := make([]string, 0, len(result.Items))
			for _, item := range result.Items {
				ids = append(ids, item.ContentID)
			}
			t.Fatalf("cursor=%v: listed %v (total %d), want only %s", cursor, ids, result.Total, member)
		}
	}
	browse := NewBrowseRepository(pool)
	browsed, err := browse.Browse(ctx, BrowseFilters{Type: "movie", NamePrefix: prefix, Limit: 50})
	if err != nil {
		t.Fatalf("offset browse: %v", err)
	}
	if len(browsed.Items) != 1 || browsed.Items[0].ContentID != member || browsed.Total != 1 {
		t.Fatalf("offset browse listed %d items (total %d), want only %s", len(browsed.Items), browsed.Total, member)
	}
	genres, err := browse.ListGenres(ctx, BrowseFilters{Type: "movie"})
	if err != nil {
		t.Fatalf("list genres: %v", err)
	}
	if !slices.Contains(genres, member) || slices.Contains(genres, orphan) {
		t.Fatalf("genres include member %v and orphan %v, want only the member's", slices.Contains(genres, member), slices.Contains(genres, orphan))
	}
}

// TestBrowseLibraryAllowanceListsEachTitleOnceDB pins how browse enforces a
// library allowance. A title is listed and counted once however many allowed
// libraries or person credits hold it, a title in a disabled library stays
// hidden even when an allowed library holds it too, and its added date is the
// earliest first sighting among the allowed libraries only. Each case checks a
// full page, a one-title page past the first, and BrowseCount.
func TestBrowseLibraryAllowanceListsEachTitleOnceDB(t *testing.T) {
	fixture := seedLibraryAllowanceCatalog(t)
	ctx, prefix, base, person := t.Context(), fixture.prefix, fixture.base, fixture.person
	libA, libB, libD := fixture.libraries[0], fixture.libraries[1], fixture.libraries[3]

	type listed struct {
		name  string
		added float64
	}
	allowedAB, allowedABD, disabledD := []int{libA, libB}, []int{libA, libB, libD}, []int{libD}
	cases := []struct {
		name    string
		filters BrowseFilters
		want    []listed
	}{
		{"allowance, newest first", BrowseFilters{LibraryIDs: allowedAB},
			[]listed{{"m1", 1}, {"m3", 3}, {"m5", 4}, {"m2", 2}}},
		{"allowance, by title", BrowseFilters{LibraryIDs: allowedAB, Sort: BrowseSortTitle, Order: "asc"},
			[]listed{{"m2", 2}, {"m5", 4}, {"m1", 1}, {"m3", 3}}},
		{"allowance, by rating", BrowseFilters{LibraryIDs: allowedAB, Sort: BrowseSortRatingIMDB},
			[]listed{{"m3", 3}, {"m1", 1}, {"m2", 2}, {"m5", 4}}},
		{"allowance, recently added", BrowseFilters{LibraryIDs: allowedAB, Sort: browseSortRecentlyAdded},
			[]listed{{"m5", 4}, {"m3", 3}, {"m2", 2}, {"m1", 1}}},
		{"allowance with a disabled library", BrowseFilters{LibraryIDs: allowedABD, DisabledLibraryIDs: disabledD},
			[]listed{{"m1", 1}, {"m3", 3}, {"m2", 2}}},
		{"allowance with a disabled library, recently added", BrowseFilters{LibraryIDs: allowedABD, DisabledLibraryIDs: disabledD, Sort: browseSortRecentlyAdded},
			[]listed{{"m3", 3}, {"m2", 2}, {"m1", 1}}},
		{"one of the allowed libraries", BrowseFilters{Type: "movie", LibraryID: libB, LibraryIDs: allowedAB},
			[]listed{{"m5", 4}, {"m2", 2}}},
		{"allowed library with the earliest sighting", BrowseFilters{LibraryIDs: allowedABD},
			[]listed{{"m6", 6}, {"m1", 1}, {"m3", 3}, {"m5", 0.5}, {"m2", 2}}},
		{"allowed library with the earliest sighting, recently added", BrowseFilters{LibraryIDs: allowedABD, Sort: browseSortRecentlyAdded},
			[]listed{{"m6", 6}, {"m3", 3}, {"m2", 2}, {"m1", 1}, {"m5", 0.5}}},
		{"allowance with a disabled library outside it", BrowseFilters{LibraryIDs: allowedAB, DisabledLibraryIDs: disabledD},
			[]listed{{"m1", 1}, {"m3", 3}, {"m2", 2}}},
		{"person credited twice on one title", BrowseFilters{LibraryIDs: allowedAB, PersonID: person},
			[]listed{{"m5", 4}, {"m2", 2}}},
		{"person credited twice on one title, recently added", BrowseFilters{LibraryIDs: allowedAB, PersonID: person, Sort: browseSortRecentlyAdded},
			[]listed{{"m5", 4}, {"m2", 2}}},
		{"person with a disabled library", BrowseFilters{LibraryIDs: allowedAB, PersonID: person, DisabledLibraryIDs: disabledD},
			[]listed{{"m2", 2}}},
	}
	repo := fixture.repo
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			check := func(label string, filters BrowseFilters, want []listed) {
				t.Helper()
				result, err := repo.BrowsePage(ctx, filters, true)
				if err != nil {
					t.Fatalf("%s: %v", label, err)
				}
				var got []listed
				for _, item := range result.Items {
					if item.AddedAt == nil {
						t.Fatalf("%s: %s has no added date", label, item.ContentID)
					}
					got = append(got, listed{strings.TrimPrefix(item.ContentID, prefix+"-"), item.AddedAt.Sub(base).Hours()})
				}
				if !slices.Equal(got, want) || result.Total != len(tc.want) {
					t.Fatalf("%s: listed %v (total %d), want %v (total %d)", label, got, result.Total, want, len(tc.want))
				}
			}
			filters := tc.filters
			filters.Limit = 20
			check("full page", filters, tc.want)
			filters.Limit, filters.Offset = 1, 1
			check("second page", filters, tc.want[min(1, len(tc.want)):min(2, len(tc.want))])

			count, err := repo.BrowseCount(ctx, tc.filters)
			if err != nil {
				t.Fatal(err)
			}
			if count != len(tc.want) {
				t.Fatalf("BrowseCount = %d, want %d", count, len(tc.want))
			}
		})
	}
}

// A date-added page of one library takes its library check from the sort
// join, and an unfiltered total counts the library's memberships. Anything
// else that narrows the list must still reach both, so read each list through
// the cursor page and expect only its titles and their number.
func TestSingleLibraryCursorPagesStayInLibraryDB(t *testing.T) {
	f := seedLibraryAllowanceCatalog(t)
	type list struct {
		name     string
		def      QueryDefinition
		access   AccessFilter
		executor QueryExecutor
		want     []string
	}
	newest := QuerySort{Field: "added_at", Order: "desc"}
	lists := []list{
		{name: "title in a disabled library", access: AccessFilter{DisabledLibraryIDs: f.libraries[3:]}, want: []string{"m2"}},
		{name: "letter", access: AccessFilter{NamePrefix: "b"}, want: []string{"m5"}},
		{name: "type", def: QueryDefinition{MediaScope: "series"}},
		{name: "filter", def: QueryDefinition{Groups: []QueryGroup{{Match: "all", Rules: []QueryRule{{Field: "title", Op: "is", Value: "Alpha"}}}}}, want: []string{"m2"}},
		{name: "limit", def: QueryDefinition{Limit: new(1)}, want: []string{"m5"}},
		{name: "source", executor: QueryExecutor{SourceWhere: "mi.content_id = $1", SourceArgs: []any{f.prefix + "-m2"}}, want: []string{"m2"}},
	}
	for i := range lists {
		lists[i].def.Sort = newest
	}
	for _, field := range []string{"added_at", "title", "year", "rating_imdb", "resolution", "release_date"} {
		for _, order := range []string{"asc", "desc"} {
			lists = append(lists, list{name: field + " " + order, def: QueryDefinition{Sort: QuerySort{Field: field, Order: order}}, want: []string{"m2", "m5"}})
		}
	}
	for _, l := range lists {
		l.def.Match, l.def.LibraryIDs = "all", f.libraries[1:2]
		l.executor.Pool, l.executor.SnapshotAt = f.repo.Pool(), new(time.Now())
		var got []string
		var after *QueryCursor
		for {
			page, err := l.executor.PreviewCursorPage(t.Context(), l.def, l.access, 1, after, after == nil)
			if err != nil {
				t.Fatalf("%s: %v", l.name, err)
			}
			if after == nil && page.Total != len(l.want) {
				t.Errorf("%s: total %d, want %d", l.name, page.Total, len(l.want))
			}
			for _, item := range page.Items {
				got = append(got, strings.TrimPrefix(item.ContentID, f.prefix+"-"))
			}
			if after = page.Next; after == nil || len(got) > 10 {
				break
			}
		}
		// A first page that lists every title reports its own length, so
		// check the count itself too.
		count, err := l.executor.Count(t.Context(), l.def, l.access)
		if err != nil {
			t.Fatalf("%s: %v", l.name, err)
		}
		if count != len(l.want) {
			t.Errorf("%s: count %d, want %d", l.name, count, len(l.want))
		}
		slices.Sort(got)
		if !slices.Equal(got, l.want) {
			t.Errorf("%s: titles %v, want %v", l.name, got, l.want)
		}
	}
}

// The person whose titles are being filtered and the author credited on a
// title are independent. A title can name the first person more than once.
// Give more authors than the picker holds IDs in reverse name order, so
// truncating credits before sorting names drops the first authors.
func TestCatalogPeopleFacetsDB(t *testing.T) {
	f := seedLibraryAllowanceCatalog(t)
	pool := f.repo.Pool()
	base, last := f.person+10, catalogFacetMaxValues+3
	batchEquivExec(t, pool, `INSERT INTO people(id, name)
		SELECT $1::bigint + $2::int - n, 'Author ' || lpad(n::text, 4, '0') FROM generate_series(0, $2::int) n`, base, last)
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM people WHERE id BETWEEN $1 AND $2`, base, base+int64(last))
	})
	// m1 is outside the person's titles. m2 has two credits for them,
	// and m5 belongs to both an allowed library and the disabled one.
	batchEquivExec(t, pool, `INSERT INTO item_people(id, content_id, person_id, kind)
		SELECT $1::bigint + $4::int - n, $2 || CASE n WHEN 0 THEN '-m1' WHEN 1 THEN '-m2' ELSE '-m5' END,
			$1::bigint + $4::int - n, $3 FROM generate_series($4::int, 0, -1) n`, base, f.prefix, models.PersonKindAuthor, last)

	resolver := NewCatalogResolver(f.repo, NewItemRepository(pool))
	req := CatalogRequest{Source: CatalogSourcePerson, PersonID: f.person}
	viewer := AccessFilter{AllowedLibraryIDs: f.libraries[:2], DisabledLibraryIDs: f.libraries[3:]}
	facets, err := resolver.ListFiltersWithOptions(t.Context(), req, viewer, CatalogFilterOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(facets.Authors, []string{"Author 0001"}) {
		t.Errorf("restricted authors: %v", facets.Authors)
	}
	search, err := resolver.SearchFacet(t.Context(), req, viewer, "author", "Author", 10)
	if err != nil || !slices.Equal(search.Values, []FacetValue{{Value: "Author 0001", Count: 1}}) {
		t.Fatalf("restricted author search: %+v, %v", search, err)
	}

	viewer.DisabledLibraryIDs = nil
	facets, err = resolver.ListFiltersWithOptions(t.Context(), req, viewer, CatalogFilterOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(facets.Authors) != catalogFacetMaxValues {
		t.Fatalf("got %d authors, want %d", len(facets.Authors), catalogFacetMaxValues)
	}
	for i, author := range facets.Authors {
		if want := fmt.Sprintf("Author %04d", i+1); author != want {
			t.Fatalf("author %d = %q, want %q", i, author, want)
		}
	}
}

// libraryAllowanceCatalog is the fixture of
// TestBrowseLibraryAllowanceListsEachTitleOnceDB: libraries A and B are
// allowed, C never is, and D is allowed or disabled per case.
type libraryAllowanceCatalog struct {
	repo      *BrowseRepository
	prefix    string
	libraries []int // A, B, C, D
	person    int64
	base      time.Time // first sightings and creation times are hours after it
}

func seedLibraryAllowanceCatalog(t *testing.T) libraryAllowanceCatalog {
	t.Helper()
	pool := newBatchEquivTestPool(t)
	ctx := t.Context()
	prefix := fmt.Sprintf("allowance-%d", time.Now().UnixNano())
	libraries := make([]int, 4)
	for i := range libraries {
		if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('movies', $1, true) RETURNING id`, fmt.Sprintf("%s-%d", prefix, i)).Scan(&libraries[i]); err != nil {
			t.Fatal(err)
		}
	}
	libA, libB, libC, libD := libraries[0], libraries[1], libraries[2], libraries[3]
	id := func(name string) string { return prefix + "-" + name }
	ids := []string{id("m1"), id("m2"), id("m3"), id("m4"), id("m5"), id("m6"), id("m7")}
	person := time.Now().UnixNano()
	t.Cleanup(func() {
		ctx := context.Background()
		_, _ = pool.Exec(ctx, `DELETE FROM media_items WHERE content_id = ANY($1)`, ids)
		_, _ = pool.Exec(ctx, `DELETE FROM people WHERE id = $1`, person)
		_, _ = pool.Exec(ctx, `DELETE FROM media_folders WHERE id = ANY($1)`, libraries)
	})

	base := time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)
	at := func(hours float64) time.Time { return base.Add(time.Duration(hours * float64(time.Hour))) }
	rating := func(r float64) *float64 { return &r }
	for _, item := range []struct {
		name, title string
		created     float64
		rating      *float64
	}{
		{"m1", "Charlie", 40, rating(7)},
		{"m2", "Alpha", 10, rating(6)},
		{"m3", "Delta", 30, rating(8)},
		{"m4", "Echo", 50, rating(9)},
		{"m5", "Bravo", 20, nil},
		{"m6", "Foxtrot", 60, rating(5)},
		{"m7", "Golf", 70, rating(10)}, // in no library
	} {
		batchEquivExec(t, pool, `INSERT INTO media_items (content_id, type, title, status, genres, created_at, rating_imdb) VALUES ($1, 'movie', $2, 'released', '{}', $3, $4)`,
			id(item.name), item.title, at(item.created), item.rating)
	}
	for _, m := range []struct {
		item      string
		library   int
		firstSeen float64
	}{
		{"m1", libA, 1},
		{"m2", libA, 5}, {"m2", libB, 2}, // two allowed libraries
		{"m3", libA, 3}, {"m3", libC, 0}, // allowed and disallowed
		{"m4", libC, 7},
		{"m5", libB, 4}, {"m5", libD, 0.5}, // allowed, and D (allowed or disabled per case)
		{"m6", libD, 6},
	} {
		batchEquivExec(t, pool, `INSERT INTO media_item_libraries (content_id, media_folder_id, first_seen_at) VALUES ($1, $2, $3)`, id(m.item), m.library, at(m.firstSeen))
	}
	batchEquivExec(t, pool, `INSERT INTO people (id, name) VALUES ($1, $2)`, person, prefix)
	batchEquivExec(t, pool, `INSERT INTO item_people (id, content_id, person_id, kind, character) VALUES
		($1, $2, $1, 0, 'First'), ($1 + 1, $2, $1, 0, 'Second'), ($1 + 2, $3, $1, 0, ''), ($1 + 3, $4, $1, 0, '')`,
		person, id("m2"), id("m4"), id("m5"))
	return libraryAllowanceCatalog{repo: NewBrowseRepository(pool), prefix: prefix, libraries: libraries, person: person, base: base}
}
