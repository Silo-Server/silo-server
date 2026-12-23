package catalog

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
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

// TestCountsAndListingsLeaveOutItemsHeldByRemovalGraceDB covers a title whose
// file was moved or renamed away: it has no library membership and is kept
// only by the scanner's file removal grace. Counts and listings that name no
// library leave it out for an unrestricted viewer, as its library page does:
// collection item counts and member pages, a person's credit counts and
// search, and upcoming episodes of a held series. A read by ID still opens a person credited only
// on the held title, as it opens the title.
func TestCountsAndListingsLeaveOutItemsHeldByRemovalGraceDB(t *testing.T) {
	pool := newBatchEquivTestPool(t)
	ctx := t.Context()
	prefix := fmt.Sprintf("held-%d", time.Now().UnixNano())
	var library, userID int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('movies', $1, true) RETURNING id`, prefix).Scan(&library); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO users (username, role) VALUES ($1, 'user') RETURNING id`, prefix).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	profile := prefix + "-profile"
	member, held, heldSeries := prefix+"-member", prefix+"-held", prefix+"-held-series"
	stored, personal := prefix+"-stored", prefix+"-personal"
	var both, heldOnly int64
	t.Cleanup(func() {
		ctx := context.Background()
		_, _ = pool.Exec(ctx, `DELETE FROM users WHERE id = $1`, userID)
		_, _ = pool.Exec(ctx, `DELETE FROM library_collections WHERE id = $1`, stored)
		_, _ = pool.Exec(ctx, `DELETE FROM episodes WHERE series_id = $1`, heldSeries)
		_, _ = pool.Exec(ctx, `DELETE FROM media_items WHERE content_id = ANY($1)`, []string{member, held, heldSeries})
		_, _ = pool.Exec(ctx, `DELETE FROM people WHERE id = ANY($1)`, []int64{both, heldOnly})
		_, _ = pool.Exec(ctx, `DELETE FROM media_folders WHERE id = $1`, library)
	})
	batchEquivExec(t, pool, `INSERT INTO user_profiles (id, user_id, name) VALUES ($1, $2, 'viewer')`, profile, userID)
	batchEquivExec(t, pool, `INSERT INTO media_items (content_id, type, title, sort_title, status) VALUES
		($1, 'movie', $1, $1, 'unmatched'), ($2, 'movie', $2, $2, 'unmatched'), ($3, 'series', $3, $3, 'unmatched')`, member, held, heldSeries)
	batchEquivExec(t, pool, `INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, member, library)
	batchEquivExec(t, pool, `INSERT INTO episodes (content_id, series_id, season_number, episode_number, title, air_date)
		VALUES ($1 || '-s01e01', $1, 1, 1, 'Pilot', NOW() + INTERVAL '2 days')`, heldSeries)
	batchEquivExec(t, pool, `INSERT INTO library_collections (id, library_id, slug, title, collection_type) VALUES ($1, $2, $1, $1, 'manual')`, stored, library)
	batchEquivExec(t, pool, `INSERT INTO library_collection_items (collection_id, media_item_id) VALUES ($1, $2), ($1, $3)`, stored, member, held)
	batchEquivExec(t, pool, `INSERT INTO user_personal_collections (id, user_id, profile_id, name) VALUES ($1, $2, $3, $1)`, personal, userID, profile)
	batchEquivExec(t, pool, `INSERT INTO user_personal_collection_items (user_id, collection_id, media_item_id) VALUES ($1, $2, $3), ($1, $2, $4)`, userID, personal, member, held)
	both, heldOnly = time.Now().UnixNano(), time.Now().UnixNano()+1
	batchEquivExec(t, pool, `INSERT INTO people (id, name) VALUES ($1, $3 || ' Both'), ($2, $3 || ' HeldOnly')`, both, heldOnly, prefix)
	batchEquivExec(t, pool, `INSERT INTO item_people (id, content_id, person_id, kind) VALUES ($3, $1, $3, 0), ($4, $2, $3, 0), ($5, $2, $4, 0)`, member, held, both, heldOnly, both+2)

	viewer := AccessFilter{UserID: userID, ProfileID: profile}

	t.Run("stored collection item count", func(t *testing.T) {
		c, err := NewLibraryCollectionRepository(pool).GetByID(ctx, stored)
		if err != nil {
			t.Fatal(err)
		}
		if c.ItemCount != 1 {
			t.Fatalf("item count %d, want 1", c.ItemCount)
		}
	})
	t.Run("personal collection item count", func(t *testing.T) {
		counts, err := NewItemRepository(pool).CountVisiblePersonalCollectionMembers(ctx, userID, []string{personal}, viewer)
		if err != nil {
			t.Fatal(err)
		}
		if counts[personal] != 1 {
			t.Fatalf("item count %d, want 1", counts[personal])
		}
	})
	t.Run("collection member page", func(t *testing.T) {
		items, err := NewItemRepository(pool).GetListedByIDsWithAccess(ctx, []string{member, held}, AccessFilter{})
		if err != nil {
			t.Fatal(err)
		}
		if len(items) != 1 || items[0].ContentID != member {
			t.Fatalf("listed %d members, want only %s", len(items), member)
		}
	})
	t.Run("person credit counts", func(t *testing.T) {
		counts, err := NewPersonRepository(pool).CountItemsByType(ctx, both)
		if err != nil {
			t.Fatal(err)
		}
		if counts["movie"] != 1 {
			t.Fatalf("movie count %d, want 1", counts["movie"])
		}
	})
	t.Run("people search", func(t *testing.T) {
		people, total, err := NewPersonRepository(pool).SearchVisible(ctx, prefix, false, 10, 0, AccessFilter{}, true)
		if err != nil {
			t.Fatal(err)
		}
		if total != 1 || len(people) != 1 || people[0].ID != both {
			t.Fatalf("found %d people (total %d), want only %d", len(people), total, both)
		}
		if _, err := NewPersonRepository(pool).GetVisible(ctx, heldOnly, AccessFilter{}); err != nil {
			t.Fatalf("read by ID of a person credited only on the held title: %v", err)
		}
	})
	t.Run("upcoming episodes", func(t *testing.T) {
		episodes, total, err := NewEpisodeRepository(pool).ListUpcoming(ctx, time.Now().UTC(), heldSeries, "", 0, 10, 0, AccessFilter{}, true)
		if err != nil {
			t.Fatal(err)
		}
		if total != 0 || len(episodes) != 0 {
			t.Fatalf("listed %d upcoming episodes (total %d) of a held series, want none", len(episodes), total)
		}
	})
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

// TestListResolutionsOrdersHighestFirstDB checks that the movie Resolution
// facet lists resolutions from highest to lowest, which is not their text
// order, and that a label with no rank comes last. Labels of equal rank keep
// text order, and a file marked missing adds no value.
func TestListResolutionsOrdersHighestFirstDB(t *testing.T) {
	pool := newBatchEquivTestPool(t)
	ctx := context.Background()
	prefix := fmt.Sprintf("resolution-facet-%d", time.Now().UnixNano())

	var library int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('movies', $1, true) RETURNING id`, prefix).Scan(&library); err != nil {
		t.Fatalf("seed folder: %v", err)
	}
	t.Cleanup(func() {
		batchEquivExec(t, pool, `DELETE FROM media_items WHERE content_id LIKE $1`, prefix+"%")
		batchEquivExec(t, pool, `DELETE FROM media_folders WHERE id = $1`, library)
	})

	// One movie per label. 8640p is present but missing from disk. 4k ranks
	// like 2160p, and "mystery" has no rank.
	for _, file := range []struct {
		resolution string
		missing    bool
	}{
		{resolution: "480p"}, {resolution: "720p"}, {resolution: "1080p"}, {resolution: "2160p"},
		{resolution: "4320p"}, {resolution: "4k"}, {resolution: "mystery"}, {resolution: "8640p", missing: true},
	} {
		contentID := prefix + "-" + file.resolution
		batchEquivExec(t, pool, `INSERT INTO media_items (content_id, type, title, genres, year) VALUES ($1, 'movie', $2, '{}', 2000)`, contentID, "Movie "+file.resolution)
		batchEquivExec(t, pool, `INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, contentID, library)
		batchEquivExec(t, pool, `INSERT INTO media_files (content_id, media_folder_id, file_path, resolution, missing_since) VALUES ($1, $2, $3, $4, CASE WHEN $5 THEN now() END)`,
			contentID, library, "/"+contentID+".mkv", file.resolution, file.missing)
	}

	// Read the facet through the resolver, the path GET /api/v2 filters uses.
	filters, err := NewCatalogResolver(NewBrowseRepository(pool), NewItemRepository(pool)).ListFiltersWithOptions(ctx,
		CatalogRequest{Source: CatalogSourceQuery, Query: QueryDefinition{MediaScope: "movie", LibraryIDs: []int{library}}},
		AccessFilter{}, CatalogFilterOptions{IncludeTechnical: true})
	if err != nil {
		t.Fatalf("list filters: %v", err)
	}
	want := []string{"4320p", "2160p", "4k", "1080p", "720p", "480p", "mystery"}
	if !slices.Equal(filters.Resolutions, want) {
		t.Fatalf("resolutions = %v, want %v", filters.Resolutions, want)
	}
}

// TestCatalogHidesMoviesAboveQualityCeilingDB covers issue #6087: a viewer
// with a playback-quality ceiling is not offered a movie with no present file
// within that ceiling, in library listings (offset and cursor pagers),
// search, filter values, or the browses Jellyfin clients use. A movie with a
// permitted version still lists, and so does every movie for a viewer without
// a ceiling. A permitted version in a library the viewer cannot use does not
// count, the rule FileAllowedByAccess sets, and one in another library they
// can use does, even when the read lists only the 4K library.
func TestCatalogHidesMoviesAboveQualityCeilingDB(t *testing.T) {
	pool := newBatchEquivTestPool(t)
	ctx := t.Context()
	nanos := time.Now().UnixNano()
	prefix := fmt.Sprintf("ceiling-movies-%d", nanos)
	// A letters-only word, so the search tokenizer keeps it whole.
	word := "qceil" + strings.Map(func(r rune) rune { return 'a' + (r - '0') }, strconv.FormatInt(nanos, 10))
	id := func(name string) string { return prefix + "-" + name }

	hdLibrary, uhdLibrary := seedQualityCeilingMovies(t, pool, prefix, word)

	all := []string{id("both"), id("hd-elsewhere"), id("hd-linked"), id("hd-missing"), id("uhd-only")}
	// A hand-picked collection in the 4K library holding every movie.
	stored := prefix + "-stored"
	batchEquivExec(t, pool, `INSERT INTO library_collections (id, library_id, slug, title, collection_type) VALUES ($1, $2, $1, $1, 'manual')`, stored, uhdLibrary)
	for _, member := range all {
		batchEquivExec(t, pool, `INSERT INTO library_collection_items (collection_id, media_item_id) VALUES ($1, $2)`, stored, member)
		batchEquivExec(t, pool, `UPDATE media_items SET poster_path = '/' || content_id || '.jpg' WHERE content_id = $1`, member)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM library_collections WHERE id = $1`, stored)
	})
	// hd-elsewhere lists through the 4K library while its 1080p copy sits in
	// a library outside the viewer's allowlist.
	viewerLibraries := []int{hdLibrary, uhdLibrary}
	resolver := NewCatalogResolver(NewBrowseRepository(pool), NewItemRepository(pool))
	for _, tc := range []struct {
		name   string
		filter AccessFilter
		want   []string
	}{
		{"no ceiling", AccessFilter{AllowedLibraryIDs: viewerLibraries}, all},
		{"4k ceiling", AccessFilter{MaxPlaybackQuality: "4k", AllowedLibraryIDs: viewerLibraries}, all},
		{"1080p ceiling", AccessFilter{MaxPlaybackQuality: "1080p", AllowedLibraryIDs: viewerLibraries}, []string{id("both"), id("hd-linked")}},
		{"1080p ceiling with every library", AccessFilter{MaxPlaybackQuality: "1080p"}, []string{id("both"), id("hd-elsewhere"), id("hd-linked")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Scoping a read to the 4K library narrows which titles list, not
			// which of the viewer's files count: "both" still plays its 1080p
			// copy from the other library.
			uhdScope := QueryDefinition{MediaScope: "movie", LibraryIDs: []int{uhdLibrary}}
			requests := map[string]CatalogRequest{
				"library":             {Source: CatalogSourceQuery, Query: QueryDefinition{MediaScope: "movie", LibraryIDs: []int{hdLibrary, uhdLibrary}}, NamePrefix: word},
				"4K library":          {Source: CatalogSourceQuery, Query: uhdScope, NamePrefix: word},
				"search":              {Source: CatalogSourceQuery, SearchQuery: word},
				"search (movie)":      {Source: CatalogSourceQuery, SearchQuery: word, SearchMediaScope: "movie"},
				"search (4K library)": {Source: CatalogSourceQuery, SearchQuery: word, Query: uhdScope},
			}
			for name, req := range requests {
				for _, cursor := range []bool{false, true} {
					req.Limit, req.CursorPaging = 50, cursor
					result, err := resolver.Resolve(ctx, req, tc.filter)
					if err != nil {
						t.Fatalf("%s cursor=%v: resolve: %v", name, cursor, err)
					}
					assertContentIDs(t, fmt.Sprintf("%s cursor=%v", name, cursor), result.Items, result.Total, tc.want)
				}
			}

			// Filter values offer only what the listing can return: each movie
			// carries its own content ID as its genre.
			filters, err := resolver.ListFilters(ctx, CatalogRequest{Source: CatalogSourceQuery, Query: uhdScope}, tc.filter)
			if err != nil {
				t.Fatalf("list filters: %v", err)
			}
			var genres []string
			for _, genre := range filters.Genres {
				if strings.HasPrefix(genre, prefix) {
					genres = append(genres, genre)
				}
			}
			slices.Sort(genres)
			if !slices.Equal(genres, tc.want) {
				t.Errorf("genre filter values = %v, want %v", genres, tc.want)
			}

			// The browses Jellyfin clients page through carry the same access
			// on BrowseFilters, including Latest's per-library fan-out.
			browseRepo := NewBrowseRepository(pool)
			base := BrowseFilters{
				Type: "movie", NamePrefix: word, Limit: 50,
				LibraryIDs: tc.filter.AllowedLibraryIDs, MaxPlaybackQuality: tc.filter.MaxPlaybackQuality,
			}
			browsed, err := browseRepo.Browse(ctx, base)
			if err != nil {
				t.Fatalf("browse: %v", err)
			}
			assertContentIDs(t, "browse", browsed.Items, browsed.Total, tc.want)
			base.Sort = "recently_added"
			latest, err := browseRepo.BrowseRecentlyAddedAcrossLibraries(ctx, base, viewerLibraries)
			if err != nil {
				t.Fatalf("recently added across libraries: %v", err)
			}
			assertContentIDs(t, "recently added across libraries", latest.Items, len(latest.Items), tc.want)

			assertStoredCollectionUnderCeiling(t, pool, stored, all, tc.filter, tc.want)
		})
	}
}

// assertStoredCollectionUnderCeiling checks that stored collection stored,
// holding members, lists, counts and draws its poster from exactly want for a
// viewer with filter.
func assertStoredCollectionUnderCeiling(t *testing.T, pool *pgxpool.Pool, stored string, members []string, filter AccessFilter, want []string) {
	t.Helper()
	// A stored collection's member page and its count list the same.
	listed, err := NewItemRepository(pool).GetListedByIDsWithAccess(t.Context(), members, filter)
	if err != nil {
		t.Fatalf("stored collection members: %v", err)
	}
	assertContentIDs(t, "stored collection members", listed, len(listed), want)
	collections := NewLibraryCollectionRepository(pool)
	collection, err := collections.GetByID(t.Context(), stored)
	if err != nil {
		t.Fatalf("stored collection: %v", err)
	}
	counts, err := collections.ViewerCollectionCounts(t.Context(), []*models.LibraryCollection{collection}, filter)
	if err != nil {
		t.Fatalf("stored collection count: %v", err)
	}
	// nil counts mean the viewer sees the collection's stored count.
	count := collection.ItemCount
	if counts != nil {
		count = counts[stored].Count
	}
	if count != len(want) {
		t.Errorf("stored collection count = %d, want %d", count, len(want))
	}
	// Its generated poster uses only the posters of the first members it lists.
	sources, err := collections.ListCollectionCollageSources(t.Context(), []string{stored}, filter)
	if err != nil {
		t.Fatalf("stored collection collage sources: %v", err)
	}
	var posters []string
	for _, member := range want[:min(len(want), CollectionCollageSourceLimit)] {
		posters = append(posters, "/"+member+".jpg")
	}
	got := slices.Sorted(slices.Values(sources[stored]))
	if !slices.Equal(got, posters) {
		t.Errorf("stored collection collage sources = %v, want %v", got, posters)
	}
}

// assertContentIDs checks a page's items, in any order, and its total.
func assertContentIDs(t *testing.T, name string, items []*models.MediaItem, total int, want []string) {
	t.Helper()
	got := make([]string, 0, len(items))
	for _, item := range items {
		got = append(got, item.ContentID)
	}
	slices.Sort(got)
	if !slices.Equal(got, want) || total != len(want) {
		t.Errorf("%s = %v (total %d), want %v", name, got, total, want)
	}
}

// seedQualityCeilingMovies seeds five movies titled "<word> <name>" with
// content IDs "<prefix>-<name>" across a 1080p library, a 4K library and a
// third library: "both" has a 1080p and a 4K copy, "uhd-only" only a 4K one,
// "hd-missing" a missing 1080p copy, and "hd-elsewhere" its 1080p copy in the
// third library. "hd-linked" is like "both", but its files still name an
// episode, as after a group override turns an unmatched series into a movie.
func seedQualityCeilingMovies(t *testing.T, pool *pgxpool.Pool, prefix, word string) (hdLibrary, uhdLibrary int) {
	t.Helper()
	ctx := t.Context()
	id := func(name string) string { return prefix + "-" + name }
	var otherLibrary int
	for _, lib := range []*int{&hdLibrary, &uhdLibrary, &otherLibrary} {
		if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('movies', $1, true) RETURNING id`, prefix).Scan(lib); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_files WHERE content_id LIKE $1`, prefix+"%")
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id LIKE $1`, prefix+"%")
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id = ANY($1)`, []int{hdLibrary, uhdLibrary, otherLibrary})
	})
	type file struct {
		library    int
		resolution string
		missing    bool
	}
	movies := []struct {
		name  string
		files []file
	}{
		{"both", []file{{hdLibrary, "1080p", false}, {uhdLibrary, "2160p", false}}},
		{"uhd-only", []file{{uhdLibrary, "2160p", false}}},
		{"hd-missing", []file{{hdLibrary, "1080p", true}, {uhdLibrary, "2160p", false}}},
		{"hd-elsewhere", []file{{otherLibrary, "1080p", false}, {uhdLibrary, "2160p", false}}},
		{"hd-linked", []file{{hdLibrary, "1080p", false}, {uhdLibrary, "2160p", false}}},
	}
	for _, movie := range movies {
		batchEquivExec(t, pool, `INSERT INTO media_items (content_id, type, title, status, genres) VALUES ($1, 'movie', $2, 'released', ARRAY[$1])`, id(movie.name), word+" "+movie.name)
		for i, f := range movie.files {
			batchEquivExec(t, pool, `INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2) ON CONFLICT DO NOTHING`, id(movie.name), f.library)
			batchEquivExec(t, pool, `INSERT INTO media_files (content_id, media_folder_id, file_path, resolution, missing_since) VALUES ($1, $2, $3, $4, CASE WHEN $5 THEN now() END)`,
				id(movie.name), f.library, fmt.Sprintf("/%s/%s-%d.mkv", prefix, movie.name, i), f.resolution, f.missing)
		}
	}
	linked := id("hd-linked")
	batchEquivExec(t, pool, `INSERT INTO episodes (content_id, series_id, season_number, episode_number) VALUES ($1, $2, 1, 1)`, linked+"-episode", linked)
	batchEquivExec(t, pool, `UPDATE media_files SET episode_id = $1 WHERE content_id = $2`, linked+"-episode", linked)

	return hdLibrary, uhdLibrary
}

// TestPersonalSourcesKeepMoviesAboveQualityCeilingDB pins the boundary of
// #6087: favorites, the watchlist, watch history and personal collections are
// the profile's own records, so a movie the playback-quality ceiling rules out
// stays in them.
func TestPersonalSourcesKeepMoviesAboveQualityCeilingDB(t *testing.T) {
	pool := newBatchEquivTestPool(t)
	ctx := t.Context()
	prefix := fmt.Sprintf("ceiling-personal-%d", time.Now().UnixNano())
	movie := prefix + "-uhd-only"
	seedQualityCeilingMovies(t, pool, prefix, "qceilpersonal")

	var userID int
	if err := pool.QueryRow(ctx, `INSERT INTO users (username, role) VALUES ($1, 'user') RETURNING id`, prefix).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	profile := prefix + "-profile"
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, userID) })
	batchEquivExec(t, pool, `INSERT INTO user_profiles (id, user_id, name) VALUES ($1, $2, 'viewer')`, profile, userID)
	batchEquivExec(t, pool, `INSERT INTO user_favorites (user_id, profile_id, media_item_id, added_at) VALUES ($1, $2, $3, NOW())`, userID, profile, movie)
	batchEquivExec(t, pool, `INSERT INTO user_watch_history (id, user_id, profile_id, media_item_id, watched_at, completed) VALUES ($1, $2, $3, $4, NOW() - INTERVAL '1 hour', TRUE)`,
		prefix+"-play", userID, profile, movie)

	resolver := NewCatalogResolver(NewBrowseRepository(pool), NewItemRepository(pool)).
		WithUserStoreProvider(postgresCatalogStateProvider{})
	viewer := AccessFilter{MaxPlaybackQuality: "1080p", UserID: userID, ProfileID: profile}
	// The watchlist shares the favorites path; this test's store stub cannot
	// answer its watched-title setting.
	for _, source := range []CatalogSource{CatalogSourceFavorites, CatalogSourceHistory} {
		// The offset pager reads favorites and the watchlist through the user
		// store, which this test stubs only for history's SQL path.
		pagers := []bool{true}
		if source == CatalogSourceHistory {
			pagers = append(pagers, false)
		}
		for _, cursor := range pagers {
			result, err := resolver.Resolve(ctx, CatalogRequest{Source: source, Limit: 20, CursorPaging: cursor, SkipWatchlistPromotion: true}, viewer)
			if err != nil {
				t.Fatalf("%s cursor=%v: %v", source, cursor, err)
			}
			assertContentIDs(t, fmt.Sprintf("%s cursor=%v", source, cursor), result.Items, result.Total, []string{movie})
		}
	}
	// A favorites browse (Jellyfin IsFavorite) keeps the movie too, but its
	// language filters still count only files within the ceiling: the movie's
	// one English track is in its 2160p file.
	batchEquivExec(t, pool, `UPDATE media_files SET audio_tracks = '[{"language":"eng"}]' WHERE content_id = $1`, movie)
	browse := NewBrowseRepository(pool)
	favorites := BrowseFilters{IsFavorite: true, KeepRuledOutMovies: true, UserID: userID, ProfileID: profile, MaxPlaybackQuality: "1080p", Limit: 20}
	page, err := browse.Browse(ctx, favorites)
	if err != nil {
		t.Fatalf("favorites browse: %v", err)
	}
	assertContentIDs(t, "favorites browse", page.Items, page.Total, []string{movie})
	favorites.AudioLanguages = []string{"eng"}
	if page, err = browse.Browse(ctx, favorites); err != nil {
		t.Fatalf("favorites browse by audio language: %v", err)
	}
	assertContentIDs(t, "favorites browse by audio language", page.Items, page.Total, nil)
	// A browse of the profile's records that resolves them elsewhere (played
	// history, favorites in a non-SQL user store) or of named items keeps the
	// movie the same way.
	records := BrowseFilters{KeepRuledOutMovies: true, ContentIDs: []string{movie}, MaxPlaybackQuality: "1080p", Limit: 20}
	if page, err = browse.Browse(ctx, records); err != nil {
		t.Fatalf("records browse: %v", err)
	}
	assertContentIDs(t, "records browse", page.Items, page.Total, []string{movie})
	// So does a hand-picked personal collection's member count.
	personal := prefix + "-personal"
	batchEquivExec(t, pool, `INSERT INTO user_personal_collections (id, user_id, profile_id, creator_profile_id, name, native) VALUES ($1, $2, $3, $3, $1, TRUE)`, personal, userID, profile)
	batchEquivExec(t, pool, `INSERT INTO user_personal_collection_items (user_id, collection_id, media_item_id) VALUES ($1, $2, $3)`, userID, personal, movie)
	counts, err := NewItemRepository(pool).CountVisiblePersonalCollectionMembers(ctx, userID, []string{personal}, viewer)
	if err != nil {
		t.Fatalf("personal collection count: %v", err)
	}
	if counts[personal] != 1 {
		t.Fatalf("personal collection count = %d, want 1", counts[personal])
	}
	// The same count with a display filter goes through the collection query.
	filtered := PersonalCollectionDefinition{ID: personal, CollectionType: "manual",
		DisplayQueryDefinition: `{"match":"all","groups":[{"match":"all","rules":[{"field":"type","op":"is","value":"movie"}]}]}`}
	if counts, err = CountPersonalCollections(ctx, pool, userID, []PersonalCollectionDefinition{filtered}, viewer); err != nil || counts[personal] != 1 {
		t.Fatalf("display-filtered personal collection count = %d (%v), want 1", counts[personal], err)
	}
	// Every catalog read of that collection keeps it too.
	assertCollectionReadsKeepRuledOutMovie(t, pool, prefix, movie, personal, viewer)

	// The page's filter values and typeahead offer what the page lists: the
	// movie carries its own content ID as its genre.
	history := CatalogRequest{Source: CatalogSourceHistory}
	filters, err := resolver.ListFilters(ctx, history, viewer)
	if err != nil {
		t.Fatalf("history filters: %v", err)
	}
	if !slices.Contains(filters.Genres, movie) {
		t.Fatalf("history filter genres = %v, want %s", filters.Genres, movie)
	}
	facet, err := resolver.SearchFacet(ctx, history, viewer, "genre", prefix, 10)
	if err != nil {
		t.Fatalf("history genre typeahead: %v", err)
	}
	if !slices.Contains(facet.Matches, movie) {
		t.Fatalf("history genre typeahead = %v, want %s", facet.Matches, movie)
	}
}

// assertCollectionReadsKeepRuledOutMovie checks that catalog reads of the
// hand-picked personal collection personal, holding movie, keep it for viewer
// (pages, filter values and typeahead), while a library collection holding the
// same movie leaves it out.
func assertCollectionReadsKeepRuledOutMovie(t *testing.T, pool *pgxpool.Pool, prefix, movie, personal string, viewer AccessFilter) {
	t.Helper()
	ctx := t.Context()
	library := prefix + "-library"
	batchEquivExec(t, pool, `INSERT INTO library_collections (id, library_id, slug, title, collection_type) VALUES ($1, (SELECT media_folder_id FROM media_item_libraries WHERE content_id = $2), $1, $1, 'manual')`, library, movie)
	batchEquivExec(t, pool, `INSERT INTO library_collection_items (collection_id, media_item_id) VALUES ($1, $2)`, library, movie)
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM library_collections WHERE id = $1`, library)
	})
	collectionResolver := NewCatalogResolver(NewBrowseRepository(pool), NewItemRepository(pool)).
		WithUserStoreProvider(pgstore.NewPostgresProvider(pool))
	for _, tc := range []struct {
		req  CatalogRequest
		want []string
	}{
		{CatalogRequest{Source: CatalogSourceUserCollection, CollectionID: personal}, []string{movie}},
		{CatalogRequest{Source: CatalogSourceLibraryCollection, CollectionID: library}, nil},
	} {
		for _, cursor := range []bool{false, true} {
			req := tc.req
			req.Limit, req.CursorPaging, req.UseSourceOrder = 20, cursor, true
			result, err := collectionResolver.Resolve(ctx, req, viewer)
			if err != nil {
				t.Fatalf("%s cursor=%v: %v", req.Source, cursor, err)
			}
			assertContentIDs(t, fmt.Sprintf("%s cursor=%v", req.Source, cursor), result.Items, result.Total, tc.want)
		}
		filters, err := collectionResolver.ListFilters(ctx, tc.req, viewer)
		if err != nil {
			t.Fatalf("%s filters: %v", tc.req.Source, err)
		}
		if got := slices.Contains(filters.Genres, movie); got != (tc.want != nil) {
			t.Errorf("%s filter genres = %v, want movie listed %v", tc.req.Source, filters.Genres, tc.want != nil)
		}
		facet, err := collectionResolver.SearchFacet(ctx, tc.req, viewer, "genre", prefix, 10)
		if err != nil {
			t.Fatalf("%s genre typeahead: %v", tc.req.Source, err)
		}
		if got := slices.Contains(facet.Matches, movie); got != (tc.want != nil) {
			t.Errorf("%s genre typeahead = %v, want movie listed %v", tc.req.Source, facet.Matches, tc.want != nil)
		}
	}
}

// TestBookListingsLeaveOutHeldEbookDB covers an ebook whose file is gone and
// that the scanner's file removal grace keeps in no library. A sibling book's
// series and author rows, which read ebook_series and item_people, and a
// favorites page leave it out for an unrestricted viewer.
func TestBookListingsLeaveOutHeldEbookDB(t *testing.T) {
	pool := newBatchEquivTestPool(t)
	ctx := t.Context()
	prefix := fmt.Sprintf("held-ebook-%d", time.Now().UnixNano())
	var library, userID int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('ebooks', $1, true) RETURNING id`, prefix).Scan(&library); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO users (username, role) VALUES ($1, 'user') RETURNING id`, prefix).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	profile := prefix + "-profile"
	anchor, sibling, held := prefix+"-anchor", prefix+"-sibling", prefix+"-held"
	author := time.Now().UnixNano()
	t.Cleanup(func() {
		ctx := context.Background()
		_, _ = pool.Exec(ctx, `DELETE FROM users WHERE id = $1`, userID)
		_, _ = pool.Exec(ctx, `DELETE FROM media_items WHERE content_id = ANY($1)`, []string{anchor, sibling, held})
		_, _ = pool.Exec(ctx, `DELETE FROM people WHERE id = $1`, author)
		_, _ = pool.Exec(ctx, `DELETE FROM media_folders WHERE id = $1`, library)
	})
	batchEquivExec(t, pool, `INSERT INTO user_profiles (id, user_id, name) VALUES ($1, $2, 'viewer')`, profile, userID)
	batchEquivExec(t, pool, `INSERT INTO people (id, name) VALUES ($1, $2)`, author, prefix+" Author")
	for i, id := range []string{anchor, sibling, held} {
		batchEquivExec(t, pool, `INSERT INTO media_items (content_id, type, title, sort_title, status) VALUES ($1, 'ebook', $1, $1, 'pending')`, id)
		batchEquivExec(t, pool, `INSERT INTO ebook_series (content_id, series_name, series_index) VALUES ($1, $2, $3)`, id, prefix+" Series", i+1)
		batchEquivExec(t, pool, `INSERT INTO item_people (id, content_id, person_id, kind) VALUES ($1, $2, $3, $4)`, author+int64(i)+1, id, author, int(models.PersonKindAuthor))
		batchEquivExec(t, pool, `INSERT INTO user_favorites (user_id, profile_id, media_item_id) VALUES ($1, $2, $3)`, userID, profile, id)
	}
	batchEquivExec(t, pool, `INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $3), ($2, $3)`, anchor, sibling, library)

	viewer := AccessFilter{UserID: userID, ProfileID: profile}
	svc := &DetailService{itemRepo: NewItemRepository(pool)}
	ext := svc.buildEbookExtension(ctx, &models.MediaItem{ContentID: anchor, Type: "ebook"}, nil, viewer)
	if ext.Series == nil {
		t.Fatal("series row missing")
	}
	var seriesIDs, authorIDs []string
	for _, e := range ext.Series.Entries {
		seriesIDs = append(seriesIDs, e.ContentID)
	}
	for _, e := range ext.Related.AlsoByAuthor {
		authorIDs = append(authorIDs, e.ContentID)
	}
	if want := []string{anchor, sibling}; !slices.Equal(seriesIDs, want) {
		t.Errorf("series row = %v, want %v", seriesIDs, want)
	}
	if want := []string{sibling}; !slices.Equal(authorIDs, want) {
		t.Errorf("also by author = %v, want %v", authorIDs, want)
	}

	favorites, err := NewBrowseRepository(pool).BrowseFavorites(ctx, BrowseFavoritesFilters{UserID: userID, ProfileID: profile, ItemType: "ebook", SortField: "title", Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	var favoriteIDs []string
	for _, item := range favorites.Items {
		favoriteIDs = append(favoriteIDs, item.ContentID)
	}
	slices.Sort(favoriteIDs)
	if want := []string{anchor, sibling}; !slices.Equal(favoriteIDs, want) || favorites.Total != 2 {
		t.Errorf("favorites = %v (total %d), want %v", favoriteIDs, favorites.Total, want)
	}
}
