package catalog

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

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
// them. It returns the profile's viewer access, the number of episodes, and
// the content ID of a named episode.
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

// Hidden Gems needs the plays of the rated candidates, even when the viewer
// has a long history of other shows. A series counts every visible episode
// play, including rewatches and unfinished plays.
func TestHiddenGemsReadsOnlyCandidatePlaysDB(t *testing.T) {
	ctx := t.Context()
	pool := newBatchEquivTestPool(t)
	viewer, _, id := seedWatchedEpisodePlays(t, pool)
	batchEquivExec(t, pool, `UPDATE media_items SET tmdb_vote_count = 500, tmdb_vote_average = 9 WHERE content_id = $1`, id("show"))
	// A long history of another show, which is not rated, too small a share of
	// the table to have its statistics refreshed.
	const unrelatedPlays = 2048
	batchEquivExec(t, pool, `INSERT INTO user_watch_history (id, user_id, profile_id, media_item_id)
		SELECT $1::text || n, $2, $3, $1::text || n FROM generate_series(1, $4::int) n`,
		id("other-play-"), viewer.UserID, id("other"), 10*unrelatedPlays)
	batchEquivExec(t, pool, "ANALYZE user_watch_history")
	batchEquivExec(t, pool, `INSERT INTO media_items (content_id, type, title) VALUES ($1, 'series', 'Other')`, id("unrelated"))
	batchEquivExec(t, pool, `INSERT INTO episodes (content_id, series_id, season_number, episode_number, title)
		SELECT $1::text || '-' || n, $1, 1, n, 'Other' FROM generate_series(1, $2::int) n`, id("unrelated"), unrelatedPlays)
	batchEquivExec(t, pool, `INSERT INTO user_watch_history (id, user_id, profile_id, media_item_id)
		SELECT 'play-' || content_id, $1, $2, content_id FROM episodes WHERE series_id = $3`,
		viewer.UserID, viewer.ProfileID, id("unrelated"))
	batchEquivExec(t, pool, "ANALYZE episodes")

	// The fixture has nine visible plays of the rated show's episodes.
	f := UnplayedFilter{UserID: viewer.UserID, ProfileID: viewer.ProfileID, Filter: viewer, MinRating: 7.5, MinVotes: 100, Limit: 1}
	for _, maxPlays := range []int{0, 8, 9} {
		f.MaxPlays = maxPlays
		items, err := NewDiscoveryRepository(pool).ListUnplayedHighRated(ctx, f)
		if err != nil {
			t.Fatal(err)
		}
		var want []string
		if maxPlays == 9 {
			want = []string{id("show")}
		}
		if got := contentIDs(items); !slices.Equal(got, want) {
			t.Fatalf("max plays %d: got %v, want %v", maxPlays, got, want)
		}
	}

	// A scan can discard every unrelated play and still emit only the nine
	// matches. Count those rejected rows as well, once per scan loop.
	query, args := buildUnplayedHighRatedQuery(f)
	var plan []byte
	if err := pool.QueryRow(ctx, "EXPLAIN (ANALYZE, TIMING OFF, FORMAT JSON) "+query, args...).Scan(&plan); err != nil {
		t.Fatal(err)
	}
	var plays float64
	if err := pool.QueryRow(ctx, `SELECT COALESCE(SUM((
			(node->>'Actual Rows')::float8
			+ COALESCE((node->>'Rows Removed by Filter')::float8, 0)
			+ COALESCE((node->>'Rows Removed by Index Recheck')::float8, 0)
		) * (node->>'Actual Loops')::float8), 0)
		FROM jsonb_path_query($1::jsonb, 'strict $.** ? (@."Relation Name" == "user_watch_history")') node`, plan).Scan(&plays); err != nil {
		t.Fatal(err)
	}
	if plays == 0 || plays >= unrelatedPlays {
		t.Fatalf("history scans examined %.0f plays, want the rated show's plays without the %d unrelated ones", plays, unrelatedPlays)
	}
}

// Hidden Gems probes each rated show it reaches. A daily show has thousands of
// episodes, so the probe must read the viewer's plays of it, not its episodes.
func TestHiddenGemsSkipsLongShowEpisodesDB(t *testing.T) {
	ctx := t.Context()
	pool := newBatchEquivTestPool(t)
	viewer, _, id := seedWatchedEpisodePlays(t, pool)
	key := strings.TrimSuffix(id(""), "-")
	show, episode := "series-tvdb-"+key, "episode-tvdb-"+key+"-1-"
	t.Cleanup(func() { batchEquivExec(t, pool, `DELETE FROM media_items WHERE content_id = $1`, show) })
	batchEquivExec(t, pool, `INSERT INTO media_items (content_id, type, title, status, tmdb_vote_count, tmdb_vote_average)
		VALUES ($1, 'series', $1, 'matched', 500, 9)`, show)
	batchEquivExec(t, pool, `INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, show, viewer.AllowedLibraryIDs[0])
	const episodes = 2000
	batchEquivExec(t, pool, `INSERT INTO episodes (content_id, series_id, season_number, episode_number, title)
		SELECT $1::text || n, $2, 1, n, 'Daily' FROM generate_series(1, $3::int) n`, episode, show, episodes)
	// Two plays of the show. One names an episode from before its match.
	batchEquivExec(t, pool, `INSERT INTO episodes (content_id, series_id, season_number, episode_number, title) VALUES ($1, $2, 2, 1, 'Legacy')`, id("legacy"), show)
	batchEquivExec(t, pool, `INSERT INTO user_watch_history (id, user_id, profile_id, media_item_id) VALUES ($1, $3, $4, $5), ($2, $3, $4, $6)`,
		id("daily-1"), id("daily-2"), viewer.UserID, viewer.ProfileID, episode+"7", id("legacy"))
	// Other tests leave this index with hundreds of empty pages, which price
	// it out of the plan. The migration builds it compact.
	batchEquivExec(t, pool, "REINDEX INDEX CONCURRENTLY idx_episodes_series_unanchored_id")
	batchEquivExec(t, pool, "ANALYZE episodes")

	f := UnplayedFilter{UserID: viewer.UserID, ProfileID: viewer.ProfileID, Filter: viewer, MinRating: 7.5, MinVotes: 100, Limit: 1}
	for maxPlays, want := range [][]string{nil, nil, {show}} {
		f.MaxPlays = maxPlays
		items, err := NewDiscoveryRepository(pool).ListUnplayedHighRated(ctx, f)
		if err != nil {
			t.Fatal(err)
		}
		if got := contentIDs(items); !slices.Equal(got, want) {
			t.Fatalf("max plays %d: got %v, want %v", maxPlays, got, want)
		}
	}

	query, args := buildUnplayedHighRatedQuery(f)
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, "SET LOCAL jit=off; SET LOCAL enable_seqscan=off"); err != nil {
		t.Fatal(err)
	}
	var plan []byte
	if err := tx.QueryRow(ctx, "EXPLAIN (ANALYZE, TIMING OFF, FORMAT JSON) "+query, args...).Scan(&plan); err != nil {
		t.Fatal(err)
	}
	var read float64
	if err := tx.QueryRow(ctx, `SELECT COALESCE(SUM((
			(node->>'Actual Rows')::float8 + COALESCE((node->>'Rows Removed by Filter')::float8, 0)
		) * (node->>'Actual Loops')::float8), 0)
		FROM jsonb_path_query($1::jsonb, 'strict $.** ? (@."Relation Name" == "episodes")') node`, plan).Scan(&read); err != nil {
		t.Fatal(err)
	}
	if read >= episodes/10 {
		t.Fatalf("read %.0f episodes to check two plays of a show with %d", read, episodes)
	}
}
