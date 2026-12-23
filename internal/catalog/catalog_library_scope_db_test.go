package catalog

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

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

// movieQualityFixture is n movie libraries of its own and a prefix for the
// content IDs and file paths a test adds to them.
func movieQualityFixture(t *testing.T, n int) (pool *pgxpool.Pool, prefix string, libraries []int) {
	t.Helper()
	pool = newBatchEquivTestPool(t)
	prefix = fmt.Sprintf("quality-%d-", time.Now().UnixNano())
	libraries = make([]int, n)
	for i := range libraries {
		if err := pool.QueryRow(t.Context(), `INSERT INTO media_folders (type, name, enabled) VALUES ('movies', $1, true) RETURNING id`, prefix).Scan(&libraries[i]); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_files WHERE file_path LIKE $1`, prefix+"%")
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id LIKE $1`, prefix+"%")
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id = ANY($1)`, libraries)
	})
	return pool, prefix, libraries
}

const (
	addMovieSQL     = `INSERT INTO media_items (content_id, type, title, status) VALUES ($1, 'movie', 'Ceilingtest ' || $1, 'matched')`
	addMovieFileSQL = `INSERT INTO media_files (content_id, media_folder_id, file_path, resolution) VALUES (NULLIF($1, ''), $2, $3, $4)`
	addMembership   = `INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2) ON CONFLICT DO NOTHING`
)

// TestMovieQualityCeilingDB pins which movies a playback-quality ceiling hides
// (#6087): those with no present file within it in a library the viewer can
// use. A read narrowed to the 4K library still counts files in the viewer's
// other libraries. "linked" has files that name an episode, as after a group
// override turns an unmatched series into a movie.
func TestMovieQualityCeilingDB(t *testing.T) {
	pool, prefix, libraries := movieQualityFixture(t, 3)
	ctx := t.Context()
	id := func(name string) string { return prefix + name }
	hd, uhd, closed := libraries[0], libraries[1], libraries[2]
	// Every movie has a 2160p file in the 4K library, and a 1080p one in the
	// library given here.
	for name, library := range map[string]int{"both": hd, "closed": closed, "linked": hd, "missing": hd, "uhd": 0} {
		batchEquivExec(t, pool, addMovieSQL, id(name))
		batchEquivExec(t, pool, addMembership, id(name), uhd)
		batchEquivExec(t, pool, addMovieFileSQL, id(name), uhd, id(name)+"-uhd", "2160p")
		if library != 0 {
			batchEquivExec(t, pool, addMembership, id(name), library)
			batchEquivExec(t, pool, addMovieFileSQL, id(name), library, id(name)+"-hd", "1080p")
		}
	}
	batchEquivExec(t, pool, `UPDATE media_files SET missing_since = now() WHERE file_path = $1`, id("missing-hd"))
	batchEquivExec(t, pool, `INSERT INTO episodes (content_id, series_id, season_number, episode_number) VALUES ($1, $2, 1, 1)`, id("episode"), id("linked"))
	batchEquivExec(t, pool, `UPDATE media_files SET episode_id = $1 WHERE content_id = $2`, id("episode"), id("linked"))

	resolver := NewCatalogResolver(NewBrowseRepository(pool), NewItemRepository(pool))
	for _, tc := range []struct {
		name   string
		filter AccessFilter
		want   []string
	}{
		{"no ceiling", AccessFilter{AllowedLibraryIDs: []int{hd, uhd}}, []string{id("both"), id("closed"), id("linked"), id("missing"), id("uhd")}},
		{"1080p", AccessFilter{AllowedLibraryIDs: []int{hd, uhd}, MaxPlaybackQuality: "1080p"}, []string{id("both"), id("linked")}},
		{"1080p in every library", AccessFilter{MaxPlaybackQuality: "1080p"}, []string{id("both"), id("closed"), id("linked")}},
		{"1080p, own records", AccessFilter{MaxPlaybackQuality: "1080p"}.ForPersonalRecords(), []string{id("both"), id("closed"), id("linked"), id("missing"), id("uhd")}},
	} {
		// Search builds its own access filter, and a sorted one re-checks the
		// ceiling in an outer query.
		in4K := QueryDefinition{MediaScope: "movie", LibraryIDs: []int{uhd}, Sort: QuerySort{Field: "title", Order: "asc"}}
		for name, req := range map[string]CatalogRequest{
			"listing": {Source: CatalogSourceQuery, Query: in4K, Limit: 50},
			"search":  {Source: CatalogSourceQuery, Query: in4K, SearchQuery: "Ceilingtest", Limit: 50, CursorPaging: true},
		} {
			result, err := resolver.Resolve(ctx, req, tc.filter)
			if err != nil {
				t.Fatalf("%s, %s: %v", tc.name, name, err)
			}
			got := make([]string, 0, len(result.Items))
			for _, item := range result.Items {
				got = append(got, item.ContentID)
			}
			if !slices.Equal(got, tc.want) || result.Total != len(tc.want) {
				t.Errorf("%s, %s = %v (total %d), want %v", tc.name, name, got, result.Total, tc.want)
			}
		}
	}

	// A search provider's hits have no library condition to check the ceiling
	// in. Copies in a library the viewer cannot use must not count there.
	hits := []string{id("both"), id("closed"), id("linked"), id("missing"), id("uhd")}
	search := &MeilisearchSearchProvider{itemRepo: NewItemRepository(pool)}
	for name, viewer := range map[string]AccessFilter{
		"with only the HD library": {AllowedLibraryIDs: []int{hd}, MaxPlaybackQuality: "1080p"},
		"without a closed library": {DisabledLibraryIDs: []int{closed}, MaxPlaybackQuality: "1080p"},
	} {
		kept, err := search.filterRankingWindow(ctx, CatalogSearchRequest{Access: viewer}, hits)
		if want := []string{id("both"), id("linked")}; err != nil || !slices.Equal(kept, want) {
			t.Errorf("search hits for a 1080p viewer %s = %v (%v), want %v", name, kept, err, want)
		}
	}
}

// TestStoredMovieQualityFollowsFilesDB pins that the quality stored on a
// movie's library memberships answers as playback would (FileAllowedByAccess)
// after every kind of write that changes the movie's files, for viewers with
// each ceiling and library access. A stale value hides a movie that plays or
// lists one that does not.
func TestStoredMovieQualityFollowsFilesDB(t *testing.T) {
	pool, prefix, libraries := movieQualityFixture(t, 3)
	ctx := t.Context()
	movie, other, episode := prefix+"movie", prefix+"other", prefix+"episode"
	ids := []string{movie, other}
	hd, uhd, third := libraries[0], libraries[1], libraries[2]
	exec := func(sql string, args ...any) {
		t.Helper()
		batchEquivExec(t, pool, sql, args...)
	}
	addFile := func(name, item string, library int, resolution string) {
		t.Helper()
		exec(addMovieFileSQL, item, library, prefix+name, resolution)
	}
	publish := func(item string, library int) {
		t.Helper()
		exec(addMembership, item, library)
	}
	setFile := func(name, set string, args ...any) {
		t.Helper()
		exec(`UPDATE media_files SET `+set+` WHERE file_path = $1`, append([]any{prefix + name}, args...)...)
	}
	check := func(step string) {
		t.Helper()
		var files []*models.MediaFile
		rows, err := pool.Query(ctx, `SELECT content_id, media_folder_id, COALESCE(resolution, '') FROM media_files WHERE content_id = ANY($1) AND missing_since IS NULL`, ids)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var file models.MediaFile
			if err := rows.Scan(&file.ContentID, &file.MediaFolderID, &file.Resolution); err != nil {
				t.Fatal(err)
			}
			files = append(files, &file)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		repo := NewItemRepository(pool)
		for _, quality := range []string{"1080p", "2160p"} {
			for _, viewer := range []AccessFilter{{}, {DisabledLibraryIDs: []int{third}}, {AllowedLibraryIDs: []int{hd, uhd}}, {AllowedLibraryIDs: []int{uhd}}, {AllowedLibraryIDs: []int{third}}, {AllowedLibraryIDs: libraries, DisabledLibraryIDs: []int{hd}}} {
				listed, err := repo.GetListedByIDsWithAccess(ctx, ids, viewer)
				if err != nil {
					t.Fatal(err)
				}
				viewer.MaxPlaybackQuality = quality
				var want, got []string
				for _, item := range listed {
					if item.Type != "movie" || slices.ContainsFunc(files, func(f *models.MediaFile) bool {
						return f.ContentID == item.ContentID && FileAllowedByAccess(f, viewer)
					}) {
						want = append(want, item.ContentID)
					}
				}
				limited, err := repo.GetListedByIDsWithAccess(ctx, ids, viewer)
				if err != nil {
					t.Fatal(err)
				}
				for _, item := range limited {
					got = append(got, item.ContentID)
				}
				slices.Sort(want)
				slices.Sort(got)
				if !slices.Equal(got, want) {
					t.Errorf("%s: a %s viewer of %v without %v lists %v, can play %v", step, quality, viewer.AllowedLibraryIDs, viewer.DisabledLibraryIDs, got, want)
				}
			}
		}
	}

	for _, id := range ids {
		exec(addMovieSQL, id)
	}
	addFile("a", movie, uhd, "2160p")
	publish(movie, uhd)
	check("a 2160p file scanned")
	addFile("b", "", hd, "1080p")
	setFile("b", "content_id = $2", movie)
	check("a 1080p file matched, not yet published in its library")
	publish(movie, hd)
	check("published there")
	setFile("b", "resolution = $2", "\u00a04320P ")
	check("a probe raises its resolution")
	setFile("b", "resolution = NULL")
	check("a file never probed")
	setFile("b", "missing_since = now()")
	check("the file goes missing")
	setFile("b", "missing_since = NULL, resolution = '720p'")
	check("it comes back")
	setFile("b", "media_folder_id = $2", third)
	check("it moves to another library")
	publish(movie, third)
	exec(`DELETE FROM media_item_libraries WHERE content_id = $1 AND media_folder_id = $2`, movie, hd)
	check("the memberships follow")
	addFile("c", other, uhd, "2160p")
	publish(other, uhd)
	exec(`UPDATE media_files SET content_id = $2 WHERE content_id = $1`, movie, other)
	exec(`UPDATE media_item_libraries SET content_id = $2 WHERE content_id = $1 AND media_folder_id = $3`, movie, other, third)
	check("two movies merge")
	setFile("b", "content_id = $2", movie)
	publish(movie, third)
	check("they split again")
	exec(`INSERT INTO episodes (content_id, series_id, season_number, episode_number) VALUES ($1, $2, 1, 1)`, episode, other)
	setFile("c", "episode_id = $2", episode)
	exec(`UPDATE media_items SET type = 'series' WHERE content_id = $1`, other)
	check("a movie becomes a series")
	exec(`UPDATE media_items SET type = 'movie' WHERE content_id = $1`, other)
	check("and a movie again, with linked files")
	exec(`DELETE FROM media_files WHERE file_path = $1`, prefix+"b")
	check("the file is deleted")
}

// qualityRace drives transactions on one movie's files that overlap.
type qualityRace struct {
	*testing.T
	pool  *pgxpool.Pool
	movie string
}

func (r qualityRace) begin(level pgx.TxIsoLevel, sql string, args ...any) pgx.Tx {
	r.Helper()
	tx, err := r.pool.BeginTx(r.Context(), pgx.TxOptions{IsoLevel: level})
	if err != nil {
		r.Fatal(err)
	}
	r.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	// Fails a wait for another open transaction, which could be a deadlock.
	r.exec(tx, `SET LOCAL lock_timeout = '5s'`)
	r.exec(tx, sql, args...)
	return tx
}

func (r qualityRace) exec(tx pgx.Tx, sql string, args ...any) {
	r.Helper()
	if _, err := tx.Exec(r.Context(), sql, args...); err != nil {
		r.Fatal(err)
	}
}

func (r qualityRace) commit(tx pgx.Tx) {
	r.Helper()
	if err := tx.Commit(r.Context()); err != nil {
		r.Fatal(err)
	}
}

// runCommitTriggers does what a commit does and keeps the transaction open.
const runCommitTriggers = `SET CONSTRAINTS ALL IMMEDIATE`

// startCommit runs tx's commit triggers and returns once they wait for a lock.
func (r qualityRace) startCommit(tx pgx.Tx) <-chan error {
	r.Helper()
	done := make(chan error, 1)
	pid := tx.Conn().PgConn().PID()
	go func() {
		_, err := tx.Exec(r.Context(), runCommitTriggers)
		done <- err
	}()
	for waiting := false; !waiting && len(done) == 0; {
		if err := r.pool.QueryRow(r.Context(), `SELECT EXISTS (SELECT 1 FROM pg_locks WHERE pid = $1 AND NOT granted)`, pid).Scan(&waiting); err != nil {
			r.Fatal(err)
		}
	}
	return done
}

func (r qualityRace) finishCommit(tx pgx.Tx, done <-chan error) {
	r.Helper()
	if err := <-done; err != nil {
		r.Fatal(err)
	}
	r.commit(tx)
}

func (r qualityRace) wantListed(step string, want bool) {
	r.Helper()
	items, err := NewItemRepository(r.pool).GetListedByIDsWithAccess(r.Context(), []string{r.movie}, AccessFilter{MaxPlaybackQuality: "1080p"})
	if err != nil || (len(items) == 1) != want {
		r.Errorf("%s: listed for a 1080p viewer is %t (%v), want %t", step, len(items) == 1, err, want)
	}
}

const upgradeFileSQL = `UPDATE media_files SET resolution = '2160p' WHERE file_path = $1`

// TestStoredMovieQualityConcurrentWritesDB covers transactions that commit at
// once and cannot see each other's rows.
func TestStoredMovieQualityConcurrentWritesDB(t *testing.T) {
	pool, movie, libraries := movieQualityFixture(t, 2)
	r := qualityRace{t, pool, movie}
	hd, uhd := movie+"hd", movie+"uhd"

	// One scan stores a file of a title that another is still adding.
	file := r.begin("", addMovieFileSQL, movie, libraries[0], hd, "1080p")
	r.exec(file, runCommitTriggers)
	title := r.begin("", addMovieSQL, movie)
	r.exec(title, addMembership, movie, libraries[1])
	r.exec(title, addMovieFileSQL, movie, libraries[1], uhd, "2160p")
	added := r.startCommit(title)
	r.commit(file)
	r.finishCommit(title, added)
	r.wantListed("a 1080p file and its movie added at once", true)

	// Two libraries replace their 1080p files while the title becomes a movie.
	batchEquivExec(t, pool, addMembership, movie, libraries[0])
	batchEquivExec(t, pool, `UPDATE media_files SET resolution = '1080p' WHERE content_id = $1`, movie)
	batchEquivExec(t, pool, `UPDATE media_items SET type = 'series' WHERE content_id = $1`, movie)
	retype := r.begin("", `UPDATE media_items SET type = 'movie' WHERE content_id = $1`, movie)
	first, second := r.begin("", upgradeFileSQL, hd), r.begin("", upgradeFileSQL, uhd)
	r.exec(retype, runCommitTriggers)
	firstDone, secondDone := r.startCommit(first), r.startCommit(second)
	r.commit(retype)
	// Both share the lock, so neither sees the other's file.
	for _, done := range []<-chan error{firstDone, secondDone} {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	r.commit(first)
	r.commit(second)
	(&SmartCountRefresher{Pool: pool, Executor: &QueryExecutor{Pool: pool}}).RefreshLibraries(t.Context(), libraries)
	r.wantListed("the last two 1080p files replaced as the title becomes a movie", false)
}

// TestStoredMovieQualityRetryDB covers the writes that cannot update the stored
// value as they commit: waiting for another transaction's membership row could
// deadlock, and a REPEATABLE READ writer does not see the latest files.
func TestStoredMovieQualityRetryDB(t *testing.T) {
	pool, movie, libraries := movieQualityFixture(t, 2)
	r := qualityRace{t, pool, movie}
	hd, uhd := movie+"hd", movie+"uhd"
	batchEquivExec(t, pool, addMovieSQL, movie)
	for i, path := range []string{hd, uhd} {
		batchEquivExec(t, pool, addMembership, movie, libraries[i])
		batchEquivExec(t, pool, addMovieFileSQL, movie, libraries[i], path, "1080p")
	}
	refresher := &SmartCountRefresher{Pool: pool, Executor: &QueryExecutor{Pool: pool}}

	first, second := r.begin(pgx.RepeatableRead, upgradeFileSQL, hd), r.begin(pgx.RepeatableRead, upgradeFileSQL, uhd)
	r.commit(first)
	r.commit(second)
	refresher.RefreshLibraries(t.Context(), libraries)
	r.wantListed("REPEATABLE READ writers replaced the last 1080p files", false)

	holder := r.begin("", `UPDATE media_item_libraries SET first_seen_at = first_seen_at WHERE content_id = $1`, movie)
	writer := r.begin("", `UPDATE media_files SET resolution = '1080p' WHERE file_path = $1`, hd)
	r.commit(writer)
	if err := holder.Rollback(t.Context()); err != nil {
		t.Fatal(err)
	}
	refresher.RefreshLibraries(t.Context(), libraries)
	r.wantListed("a 1080p file added while another transaction held the memberships", true)
}
