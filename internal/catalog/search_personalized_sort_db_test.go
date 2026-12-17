package catalog

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/userstore"
)

// postgresCatalogStateStore reports that the user's catalog state lives in
// PostgreSQL, which personalized catalog queries require. Every other method
// is unused here.
type postgresCatalogStateStore struct{ userstore.UserStore }

// CatalogStateInPostgres reports true, so the resolver runs personalized
// queries in SQL.
func (postgresCatalogStateStore) CatalogStateInPostgres() bool { return true }

// postgresCatalogStateProvider hands every user a postgresCatalogStateStore.
type postgresCatalogStateProvider struct{}

// ForUser returns a postgresCatalogStateStore for any user.
func (postgresCatalogStateProvider) ForUser(context.Context, int) (userstore.UserStore, error) {
	return postgresCatalogStateStore{}, nil
}

// Close has nothing to release.
func (postgresCatalogStateProvider) Close() error { return nil }

// TestCatalogSearchSortsByProfilePlaysDB checks that a search sorted by plays
// orders the matches by the viewer profile's completed plays, ignoring
// unfinished plays and other profiles' plays (#3626).
func TestCatalogSearchSortsByProfilePlaysDB(t *testing.T) {
	pool := newBatchEquivTestPool(t)
	ctx := context.Background()
	prefix := fmt.Sprintf("search-plays-%d", time.Now().UnixNano())
	id := func(name string) string { return prefix + "-" + name }

	var library, userID int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('movies', $1, true) RETURNING id`, prefix).Scan(&library); err != nil {
		t.Fatalf("seed folder: %v", err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO users (username, role) VALUES ($1, 'user') RETURNING id`, prefix).Scan(&userID); err != nil {
		t.Fatalf("seed user: %v", err)
	}
	profile, other := id("profile"), id("other")
	t.Cleanup(func() {
		batchEquivExec(t, pool, `DELETE FROM media_items WHERE content_id LIKE $1`, prefix+"%")
		batchEquivExec(t, pool, `DELETE FROM users WHERE id = $1`, userID)
		batchEquivExec(t, pool, `DELETE FROM media_folders WHERE id = $1`, library)
	})
	batchEquivExec(t, pool, `INSERT INTO user_profiles (id, user_id, name) VALUES ($1, $3, 'viewer'), ($2, $3, 'other')`, profile, other, userID)
	for _, movie := range []string{"once", "twice", "never"} {
		batchEquivExec(t, pool, `INSERT INTO media_items (content_id, type, title, genres, year) VALUES ($1, 'movie', $2, '{}', 2000)`, id(movie), "Zephyrine "+movie)
		batchEquivExec(t, pool, `INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, id(movie), library)
	}
	plays := []struct {
		movie, profile string
		completed      bool
	}{
		{"twice", profile, true}, {"twice", profile, true},
		{"once", profile, true},
		{"never", profile, false},
		{"never", other, true}, {"never", other, true}, {"never", other, true},
	}
	for i, play := range plays {
		batchEquivExec(t, pool, `INSERT INTO user_watch_history (id, user_id, profile_id, media_item_id, watched_at, completed) VALUES ($1, $2, $3, $4, NOW() - $5 * INTERVAL '1 hour', $6)`,
			fmt.Sprintf("%s-play-%d", prefix, i), userID, play.profile, id(play.movie), i+1, play.completed)
	}
	// The plays sort also counts a completed progress row; an unfinished one
	// counts nothing, or "never" would tie "once" and sort ahead of it by title.
	batchEquivExec(t, pool, `INSERT INTO user_watch_progress (user_id, profile_id, media_item_id, position_seconds, duration_seconds, completed, updated_at) VALUES ($1, $2, $3, 600, 5400, FALSE, NOW())`,
		userID, profile, id("never"))

	resolver := NewCatalogResolver(NewBrowseRepository(pool), NewItemRepository(pool)).
		WithUserStoreProvider(postgresCatalogStateProvider{})
	viewer := AccessFilter{AllowedLibraryIDs: []int{library}, UserID: userID, ProfileID: profile}
	result, err := resolver.Resolve(ctx, CatalogRequest{
		Source:       CatalogSourceQuery,
		SearchQuery:  "Zephyrine",
		Query:        QueryDefinition{Sort: QuerySort{Field: "plays", Order: "desc"}},
		Limit:        10,
		CursorPaging: true,
	}, viewer)
	if err != nil {
		t.Fatalf("search sorted by plays: %v", err)
	}
	got := make([]string, 0, len(result.Items))
	for _, item := range result.Items {
		got = append(got, item.ContentID)
	}
	if want := []string{id("twice"), id("once"), id("never")}; !slices.Equal(got, want) {
		t.Fatalf("search sorted by plays = %v, want %v", got, want)
	}
}

// TestCatalogQuerySortsDateViewedUnwatchedLastDB checks that a library sorted
// by date viewed lists never-watched titles after the watched ones in both
// directions, and that cursor pages cross from watched to unwatched titles
// without dropping or repeating one.
func TestCatalogQuerySortsDateViewedUnwatchedLastDB(t *testing.T) {
	pool := newBatchEquivTestPool(t)
	ctx := context.Background()
	prefix := fmt.Sprintf("date-viewed-%d", time.Now().UnixNano())
	id := func(name string) string { return prefix + "-" + name }

	var library, userID int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('movies', $1, true) RETURNING id`, prefix).Scan(&library); err != nil {
		t.Fatalf("seed folder: %v", err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO users (username, role) VALUES ($1, 'user') RETURNING id`, prefix).Scan(&userID); err != nil {
		t.Fatalf("seed user: %v", err)
	}
	profile := id("profile")
	t.Cleanup(func() {
		batchEquivExec(t, pool, `DELETE FROM media_items WHERE content_id LIKE $1`, prefix+"%")
		batchEquivExec(t, pool, `DELETE FROM users WHERE id = $1`, userID)
		batchEquivExec(t, pool, `DELETE FROM media_folders WHERE id = $1`, library)
	})
	batchEquivExec(t, pool, `INSERT INTO user_profiles (id, user_id, name) VALUES ($1, $2, 'viewer')`, profile, userID)
	for _, movie := range []string{"a", "b", "c", "d"} {
		batchEquivExec(t, pool, `INSERT INTO media_items (content_id, type, title, genres, year) VALUES ($1, 'movie', $2, '{}', 2000)`, id(movie), "Movie "+movie)
		batchEquivExec(t, pool, `INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, id(movie), library)
	}
	// b was watched before a, against title order. a's view is a completed
	// progress row, and d's unfinished one leaves it unwatched.
	batchEquivExec(t, pool, `INSERT INTO user_watch_history (id, user_id, profile_id, media_item_id, watched_at, completed) VALUES ($1, $2, $3, $4, NOW() - INTERVAL '2 hours', TRUE)`,
		id("play-b"), userID, profile, id("b"))
	batchEquivExec(t, pool, `INSERT INTO user_watch_progress (user_id, profile_id, media_item_id, position_seconds, duration_seconds, completed, updated_at) VALUES ($1, $2, $3, 5400, 5400, TRUE, NOW() - INTERVAL '1 hour'), ($1, $2, $4, 600, 5400, FALSE, NOW())`,
		userID, profile, id("a"), id("d"))

	resolver := NewCatalogResolver(NewBrowseRepository(pool), NewItemRepository(pool)).
		WithUserStoreProvider(postgresCatalogStateProvider{})
	viewer := AccessFilter{AllowedLibraryIDs: []int{library}, UserID: userID, ProfileID: profile}
	for order, want := range map[string][]string{
		"asc":  {id("b"), id("a"), id("c"), id("d")},
		"desc": {id("a"), id("b"), id("c"), id("d")},
	} {
		var got []string
		var after *QueryCursor
		for page := 0; page <= len(want); page++ {
			result, err := resolver.Resolve(ctx, CatalogRequest{
				Source:       CatalogSourceQuery,
				Query:        QueryDefinition{LibraryIDs: []int{library}, Sort: QuerySort{Field: "date_viewed", Order: order}},
				Limit:        1,
				CursorPaging: true,
				After:        after,
			}, viewer)
			if err != nil {
				t.Fatalf("%s page %d: %v", order, page, err)
			}
			for _, item := range result.Items {
				got = append(got, item.ContentID)
			}
			if result.Next == nil {
				break
			}
			after = result.Next
		}
		if !slices.Equal(got, want) {
			t.Fatalf("date viewed %s = %v, want %v", order, got, want)
		}
	}
}

// TestCatalogQuerySortsSeriesByEpisodeDateViewedDB checks that a TV library
// sorted by date viewed dates each series by its most recently finished
// episode, since watch history is recorded against episodes (#4638).
func TestCatalogQuerySortsSeriesByEpisodeDateViewedDB(t *testing.T) {
	pool := newBatchEquivTestPool(t)
	ctx := context.Background()
	prefix := fmt.Sprintf("series-date-viewed-%d", time.Now().UnixNano())
	id := func(name string) string { return prefix + "-" + name }

	var library, userID int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('series', $1, true) RETURNING id`, prefix).Scan(&library); err != nil {
		t.Fatalf("seed folder: %v", err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO users (username, role) VALUES ($1, 'user') RETURNING id`, prefix).Scan(&userID); err != nil {
		t.Fatalf("seed user: %v", err)
	}
	profile := id("profile")
	t.Cleanup(func() {
		batchEquivExec(t, pool, `DELETE FROM media_items WHERE content_id LIKE $1`, prefix+"%")
		batchEquivExec(t, pool, `DELETE FROM users WHERE id = $1`, userID)
		batchEquivExec(t, pool, `DELETE FROM media_folders WHERE id = $1`, library)
	})
	batchEquivExec(t, pool, `INSERT INTO user_profiles (id, user_id, name) VALUES ($1, $2, 'viewer')`, profile, userID)
	for _, show := range []string{"a", "b", "c"} {
		batchEquivExec(t, pool, `INSERT INTO media_items (content_id, type, title, genres, year) VALUES ($1, 'series', $2, '{}', 2000)`, id(show), "Show "+show)
		batchEquivExec(t, pool, `INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, id(show), library)
		batchEquivExec(t, pool, `INSERT INTO episodes (content_id, series_id, season_number, episode_number, title) VALUES ($1, $3, 1, 1, 'One'), ($2, $3, 1, 2, 'Two')`,
			id(show+"-e1"), id(show+"-e2"), id(show))
	}
	// b's episode was finished before a's, against title order: one through
	// history, the other through a completed progress row. c is unwatched.
	batchEquivExec(t, pool, `INSERT INTO user_watch_history (id, user_id, profile_id, media_item_id, watched_at, completed) VALUES ($1, $2, $3, $4, NOW() - INTERVAL '2 hours', TRUE)`,
		id("play-b"), userID, profile, id("b-e1"))
	batchEquivExec(t, pool, `INSERT INTO user_watch_progress (user_id, profile_id, media_item_id, position_seconds, duration_seconds, completed, updated_at) VALUES ($1, $2, $3, 1500, 1500, TRUE, NOW() - INTERVAL '1 hour')`,
		userID, profile, id("a-e2"))

	resolver := NewCatalogResolver(NewBrowseRepository(pool), NewItemRepository(pool)).
		WithUserStoreProvider(postgresCatalogStateProvider{})
	viewer := AccessFilter{AllowedLibraryIDs: []int{library}, UserID: userID, ProfileID: profile}
	for order, want := range map[string][]string{
		"asc":  {id("b"), id("a"), id("c")},
		"desc": {id("a"), id("b"), id("c")},
	} {
		result, err := resolver.Resolve(ctx, CatalogRequest{
			Source: CatalogSourceQuery,
			Query:  QueryDefinition{LibraryIDs: []int{library}, Sort: QuerySort{Field: "date_viewed", Order: order}},
			Limit:  10,
		}, viewer)
		if err != nil {
			t.Fatalf("%s: %v", order, err)
		}
		got := make([]string, 0, len(result.Items))
		for _, item := range result.Items {
			got = append(got, item.ContentID)
		}
		if !slices.Equal(got, want) {
			t.Fatalf("series by date viewed %s = %v, want %v", order, got, want)
		}
	}

	// A stored collection can name the seasons directly. Their dates
	// should agree with the series, including across cursor boundaries.
	repo := NewLibraryCollectionRepository(pool)
	collection, err := repo.Create(ctx, CreateLibraryCollectionInput{
		LibraryID: library, LibraryIDs: []int{library}, Slug: prefix, Title: "Seasons", CollectionType: "mdblist", Visibility: "visible",
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { batchEquivExec(t, pool, `DELETE FROM library_collections WHERE id = $1`, collection.ID) })
	var members []LibraryCollectionItemInput
	for _, show := range []string{"a", "b", "c"} {
		season := id(show + "-s1")
		batchEquivExec(t, pool, `INSERT INTO seasons (content_id, series_id, season_number, title) VALUES ($1, $2, 1, $3)`, season, id(show), "Season "+show)
		batchEquivExec(t, pool, `UPDATE episodes SET season_id = $1 WHERE series_id = $2`, season, id(show))
		batchEquivExec(t, pool, `INSERT INTO episode_libraries (episode_id, media_folder_id) SELECT content_id, $1 FROM episodes WHERE series_id = $2`, library, id(show))
		members = append(members, LibraryCollectionItemInput{MediaItemID: season, Kind: CollectionMemberSeason})
	}
	if err := repo.ReplaceItems(ctx, collection.ID, members); err != nil {
		t.Fatal(err)
	}
	req := CatalogRequest{Source: CatalogSourceLibraryCollection, CollectionID: collection.ID, CursorPaging: true, Limit: 1}
	req.Query.Sort = QuerySort{Field: "date_viewed", Order: "asc"}
	walkCollectionPages(t, resolver, req, viewer, []string{id("b-s1"), id("a-s1"), id("c-s1")})
}

// TestCatalogStreamsWatchedEpisodesByDateViewedDB checks that watched episodes
// sorted by date viewed, which page through the play stream, list each
// watched episode once at its latest visible finished play, in the order the
// general plan gives, across cursor pages. Pages report an estimated total,
// exact only when the first page holds the whole result.
func TestCatalogStreamsWatchedEpisodesByDateViewedDB(t *testing.T) {
	pool := newBatchEquivTestPool(t)
	ctx := context.Background()
	viewer, episodes, id := seedWatchedEpisodePlays(t, pool)
	resolver := NewCatalogResolver(NewBrowseRepository(pool), NewItemRepository(pool)).
		WithUserStoreProvider(postgresCatalogStateProvider{})
	walk := func(def QueryDefinition) []string {
		t.Helper()
		var got []string
		var after *QueryCursor
		for page := 0; page <= episodes; page++ {
			result, err := resolver.Resolve(ctx, CatalogRequest{Source: CatalogSourceQuery, Query: def, Limit: 2, CursorPaging: true, After: after}, viewer)
			if err != nil {
				t.Fatalf("%s page %d: %v", def.Sort.Order, page, err)
			}
			got = append(got, contentIDs(result.Items)...)
			if result.Next == nil {
				if result.TotalExact || result.Total != len(got) {
					t.Fatalf("%s last page total = %d (exact %v), want estimate %d", def.Sort.Order, result.Total, result.TotalExact, len(got))
				}
				return got
			}
			if result.TotalExact || result.Total != len(got)+1 {
				t.Fatalf("%s page %d total = %d (exact %v), want lower bound %d", def.Sort.Order, page, result.Total, result.TotalExact, len(got)+1)
			}
			after = result.Next
		}
		t.Fatalf("%s: cursor did not end", def.Sort.Order)
		return nil
	}
	watched := QueryRule{Field: "watched", Op: "is", Value: true}
	for order, names := range map[string][]string{
		"desc": {"tie", "history", "progress", "both", "dup", "partial", "rewatched"},
		"asc":  {"rewatched", "partial", "dup", "both", "progress", "tie", "history"},
	} {
		want := make([]string, len(names))
		for i, name := range names {
			want[i] = id(name)
		}
		def := QueryDefinition{MediaScope: "episode", Groups: []QueryGroup{{Match: "all", Rules: []QueryRule{watched}}}, Sort: QuerySort{Field: "date_viewed", Order: order}}
		if got := walk(def); !slices.Equal(got, want) {
			t.Fatalf("streamed %s = %v, want %v", order, got, want)
		}
		// A cursor skips a repeated row at a page boundary; one page shows it.
		whole, err := resolver.Resolve(ctx, CatalogRequest{Source: CatalogSourceQuery, Query: def, Limit: 20, CursorPaging: true}, viewer)
		if err != nil {
			t.Fatalf("streamed %s in one page: %v", order, err)
		}
		if got := contentIDs(whole.Items); !slices.Equal(got, want) {
			t.Fatalf("streamed %s in one page = %v, want %v", order, got, want)
		}
		if whole.Total != len(want) || !whole.TotalExact {
			t.Fatalf("streamed %s in one page total = %d (exact %v), want %d exact", order, whole.Total, whole.TotalExact, len(want))
		}
		// The same rule twice under "any" keeps the general plan.
		def.Groups = []QueryGroup{{Match: "any", Rules: []QueryRule{watched, watched}}}
		general, err := resolver.Resolve(ctx, CatalogRequest{Source: CatalogSourceQuery, Query: def, Limit: 20, CursorPaging: true}, viewer)
		if err != nil {
			t.Fatalf("general %s: %v", order, err)
		}
		if got := contentIDs(general.Items); !slices.Equal(got, want) || general.Total != len(want) || !general.TotalExact {
			t.Fatalf("general %s = %v (total %d), want %v", order, got, general.Total, want)
		}
	}
}

// seedWatchedEpisodePlays seeds one show's episodes and a profile's plays of
// them for TestCatalogStreamsWatchedEpisodesByDateViewedDB. It returns the
// profile's viewer access, the number of episodes, and the content ID of a
// named episode.
func seedWatchedEpisodePlays(t *testing.T, pool *pgxpool.Pool) (AccessFilter, int, func(string) string) {
	t.Helper()
	ctx := context.Background()
	prefix := fmt.Sprintf("watched-stream-%d", time.Now().UnixNano())
	id := func(name string) string { return prefix + "-" + name }

	var library, userID int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('series', $1, true) RETURNING id`, prefix).Scan(&library); err != nil {
		t.Fatalf("seed folder: %v", err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO users (username, role) VALUES ($1, 'user') RETURNING id`, prefix).Scan(&userID); err != nil {
		t.Fatalf("seed user: %v", err)
	}
	profile, other := id("profile"), id("other")
	t.Cleanup(func() {
		batchEquivExec(t, pool, `DELETE FROM media_items WHERE content_id LIKE $1`, prefix+"%")
		batchEquivExec(t, pool, `DELETE FROM users WHERE id = $1`, userID)
		batchEquivExec(t, pool, `DELETE FROM media_folders WHERE id = $1`, library)
	})
	batchEquivExec(t, pool, `INSERT INTO user_profiles (id, user_id, name) VALUES ($1, $3, 'viewer'), ($2, $3, 'other')`, profile, other, userID)
	batchEquivExec(t, pool, `INSERT INTO media_items (content_id, type, title, genres, year) VALUES ($1, 'series', 'Show', '{}', 2000)`, id("show"))
	batchEquivExec(t, pool, `INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, id("show"), library)
	// Titles run against play order, so only the tie at the newest play is
	// ordered by title.
	titles := map[string]string{"tie": "Yankee", "history": "Zulu", "progress": "Alpha", "both": "Bravo", "dup": "Charlie",
		"partial": "Delta", "hidden": "Echo", "rewatched": "Foxtrot", "hidden-progress": "Golf", "unfinished": "Hotel"}
	number := 0
	for name, title := range titles {
		number++
		batchEquivExec(t, pool, `INSERT INTO episodes (content_id, series_id, season_number, episode_number, title) VALUES ($1, $2, 1, $3, $4)`, id(name), id("show"), number, title)
		batchEquivExec(t, pool, `INSERT INTO episode_libraries (episode_id, media_folder_id) VALUES ($1, $2)`, id(name), library)
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	hoursAgo := func(h float64) time.Time { return now.Add(-time.Duration(h * float64(time.Hour))) }
	history := func(key, name, who string, at float64, completed bool) {
		batchEquivExec(t, pool, `INSERT INTO user_watch_history (id, user_id, profile_id, media_item_id, watched_at, completed) VALUES ($1, $2, $3, $4, $5, $6)`,
			id(key), userID, who, id(name), hoursAgo(at), completed)
	}
	progress := func(name string, at float64, completed bool) {
		batchEquivExec(t, pool, `INSERT INTO user_watch_progress (user_id, profile_id, media_item_id, position_seconds, duration_seconds, completed, updated_at) VALUES ($1, $2, $3, 1500, 1500, $4, $5)`,
			userID, profile, id(name), completed, hoursAgo(at))
	}
	hide := func(name string, before float64) {
		batchEquivExec(t, pool, `INSERT INTO user_history_hidden_items (user_id, profile_id, media_item_id, hidden_before) VALUES ($1, $2, $3, $4)`,
			userID, profile, id(name), hoursAgo(before))
	}
	history("h-tie", "tie", profile, 1, true)
	history("h-history", "history", profile, 1, true)
	progress("progress", 2, true)
	// A history row and a progress row at the same instant list the episode once.
	history("h-both", "both", profile, 3, true)
	progress("both", 3, true)
	// Duplicate history rows list the episode once, at their shared time.
	history("h-dup-1", "dup", profile, 4, true)
	history("h-dup-2", "dup", profile, 4, true)
	history("h-dup-old", "dup", profile, 10, true)
	// A newer unfinished play neither dates nor hides the finished one.
	history("h-partial", "partial", profile, 5, true)
	history("h-partial-new", "partial", profile, 0.5, false)
	// Plays before a history removal do not count; a later one does.
	history("h-hidden", "hidden", profile, 6, true)
	hide("hidden", 5.5)
	history("h-rewatched-old", "rewatched", profile, 9, true)
	history("h-rewatched", "rewatched", profile, 7, true)
	hide("rewatched", 8)
	progress("hidden-progress", 11, true)
	hide("hidden-progress", 10)
	// Unfinished plays and another profile's plays leave an episode unwatched.
	progress("unfinished", 0.25, false)
	history("h-other", "unfinished", other, 0.25, true)
	return AccessFilter{AllowedLibraryIDs: []int{library}, UserID: userID, ProfileID: profile}, len(titles), id
}

// explainNode is the part of an EXPLAIN (FORMAT JSON) plan node the plan
// pins read.
type explainNode struct {
	NodeType  string        `json:"Node Type"`
	Relation  string        `json:"Relation Name"`
	Alias     string        `json:"Alias"`
	Index     string        `json:"Index Name"`
	IndexCond string        `json:"Index Cond"`
	Parent    string        `json:"Parent Relationship"`
	Plans     []explainNode `json:"Plans"`
}

// TestCatalogDateViewedStreamPlanDB pins the plan of a streamed date-viewed
// page, first page and continuation: index scans of the history and of the
// finished progress feed a Merge Append in play order, nothing sorts the
// plays, the finish, hidden and latest-play checks stay per-play probes, and
// each play looks up its catalog row on its own.
// On production a sort over the plays or anti-joins over the history read a
// profile's whole history, up to 25 s, where the stream reads a page's worth
// (see dateViewedStreamSource).
func TestCatalogDateViewedStreamPlanDB(t *testing.T) {
	pool := newBatchEquivTestPool(t)
	ctx := t.Context()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// For an empty episodes table PostgreSQL 18 can scan a season index
	// and filter by content_id. Give the planner enough rows to distinguish
	// a keyed lookup from a full scan, using the migrated table's indexes.
	if _, err := tx.Exec(ctx, `
		CREATE TEMP TABLE episodes (LIKE public.episodes INCLUDING ALL);
		INSERT INTO episodes (content_id, series_id, season_number, episode_number, title)
		SELECT 'episode-' || n, 'series', 1, n, 'Episode ' || n FROM generate_series(1, 1000) n;
		ANALYZE episodes`); err != nil {
		t.Fatal(err)
	}
	// The play tables are nearly empty, so scanning and sorting them is
	// cheap. Even with sorts disabled PostgreSQL must sort if the SQL
	// prevents the indexes from supplying the play order.
	for _, setting := range []string{"SET LOCAL enable_seqscan = off", "SET LOCAL enable_sort = off"} {
		if _, err := tx.Exec(ctx, setting); err != nil {
			t.Fatal(err)
		}
	}
	def := QueryDefinition{
		MediaScope: "episode",
		Groups:     []QueryGroup{{Match: "all", Rules: []QueryRule{{Field: "watched", Op: "is", Value: true}}}},
		Sort:       QuerySort{Field: "date_viewed", Order: "desc"},
	}
	access := AccessFilter{UserID: 1, ProfileID: "plan-pin", DisabledLibraryIDs: []int{1}}
	plan, err := (&QueryExecutor{Scope: "episode"}).forCursorPage().buildPreviewPagePlan(def, access, 100, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !plan.streamsDateViewed {
		t.Fatal("watched episodes by date viewed do not stream")
	}
	at, title, contentID := "2026-01-02T03:04:05Z", "pilot", "episode-1"
	continuation := &QueryCursor{Keys: []QueryCursorValue{{Kind: cursorKindTimestamp, Value: &at}, {Kind: cursorKindText, Value: &title}, {Kind: cursorKindText, Value: &contentID}}}
	// A connection's cached statement can switch to a generic plan after five
	// calls, so both plans must keep the shape. Bound arguments plan as
	// constants whatever plan_cache_mode says, so the generic pass asks for
	// the generic plan by name.
	for _, pass := range []struct {
		mode  string
		after *QueryCursor
	}{{"custom", nil}, {"custom", continuation}, {"generic", nil}, {"generic", continuation}} {
		after := pass.after
		query, args, err := plan.cursorSQL(after)
		if err != nil {
			t.Fatal(err)
		}
		raw := explainStreamPlan(t, tx, pass.mode == "generic", query, args)
		var explained []struct {
			Plan explainNode `json:"Plan"`
		}
		if err := json.Unmarshal(raw, &explained); err != nil || len(explained) != 1 {
			t.Fatalf("decode plan: %v: %s", err, raw)
		}
		var merged []string
		fenced, probed := false, false
		var walk func(node explainNode, inSubPlan bool)
		walk = func(node explainNode, inSubPlan bool) {
			inSubPlan = inSubPlan || node.Parent == "SubPlan"
			switch {
			case node.NodeType == "Sort" && !inSubPlan:
				t.Errorf("continuation %v: plan sorts: %s", after != nil, raw)
			case node.Relation == "episodes" && !inSubPlan:
				// PostgreSQL can omit the Subquery Scan when the page
				// needs no outer filter. Check the actual lookup key.
				fenced = strings.Contains(node.IndexCond, "plays.content_id")
			case node.NodeType == "Merge Append":
				for _, member := range node.Plans {
					merged = append(merged, member.NodeType+" on "+member.Relation)
				}
				return
			case !inSubPlan && slices.Contains([]string{"user_watch_history", "user_watch_progress", "user_history_hidden_items"}, node.Relation):
				t.Errorf("continuation %v: %s read outside the merge and its probes: %s", after != nil, node.Relation, raw)
			case node.Alias == "newer_uwp" && node.Index == "idx_uwp_profile_completed_cursor":
				// Keyed by profile alone, that index reads the profile's
				// whole finished progress for every play. The probe's
				// completed IS TRUE rules it out under any statistics.
				t.Errorf("%s plan, continuation %v: the newer-progress probe reads the completed-progress cursor index: %s", pass.mode, after != nil, raw)
			}
			if node.Alias == "newer_uwp" {
				probed = true
			}
			for _, child := range node.Plans {
				walk(child, inSubPlan)
			}
		}
		walk(explained[0].Plan, false)
		if !probed {
			t.Errorf("%s plan, continuation %v: no newer-progress probe: %s", pass.mode, after != nil, raw)
		}
		if !fenced {
			t.Errorf("continuation %v: the catalog relation is planned with the plays, not per play: %s", after != nil, raw)
		}
		slices.Sort(merged)
		if want := []string{"Index Scan on user_watch_history", "Index Scan on user_watch_progress"}; !slices.Equal(merged, want) {
			t.Fatalf("continuation %v: merged = %v, want %v: %s", after != nil, merged, want, raw)
		}
	}
}

// explainStreamPlan returns the JSON plan of query: the custom plan for its
// arguments, or the generic plan a connection's cached statement can use.
func explainStreamPlan(t *testing.T, tx pgx.Tx, generic bool, query string, args []any) []byte {
	t.Helper()
	ctx := t.Context()
	if !generic {
		var raw []byte
		if err := tx.QueryRow(ctx, "EXPLAIN (FORMAT JSON) "+query, args...).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		return raw
	}
	results, err := tx.Conn().PgConn().Exec(ctx, "EXPLAIN (GENERIC_PLAN, FORMAT JSON) "+query).ReadAll()
	if err != nil {
		t.Fatalf("explain generic plan: %v", err)
	}
	if len(results) != 1 || len(results[0].Rows) != 1 {
		rows := 0
		for _, result := range results {
			rows += len(result.Rows)
		}
		t.Fatalf("explain generic plan: %d results with %d rows, want one row", len(results), rows)
	}
	raw := results[0].Rows[0][0]
	if !bytes.Contains(raw, []byte("$1")) {
		t.Fatalf("the generic plan binds no parameters: %s", raw)
	}
	return raw
}
