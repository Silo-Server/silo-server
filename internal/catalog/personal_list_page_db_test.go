package catalog

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/userstore"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

// A visible personal list page holds only entries the viewer may see, by
// the rule the list cards follow: a catalog item the access filter admits,
// or an episode whose series it admits. Entries for items in a library the
// viewer may not see, in no library (held by the file removal grace), or that
// the catalog no longer has, are skipped, and
// the keyset continues past them. The page order comes from each list's
// profile index rather than a full sort, for unrestricted and restricted
// viewers alike.
func TestPersonalListPageFollowsAccessDB(t *testing.T) {
	pool := newBatchEquivTestPool(t)
	ctx := context.Background()
	prefix := fmt.Sprintf("list-page-%d", time.Now().UnixNano())

	var userID, movies, tv int
	if err := pool.QueryRow(ctx, `INSERT INTO users (username, role) VALUES ($1, 'user') RETURNING id`, prefix).Scan(&userID); err != nil {
		t.Fatalf("seed user: %v", err)
	}
	for _, lib := range []struct {
		kind string
		id   *int
	}{{"movies", &movies}, {"series", &tv}} {
		if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ($1, $2, true) RETURNING id`, lib.kind, prefix+"-"+lib.kind).Scan(lib.id); err != nil {
			t.Fatalf("seed %s folder: %v", lib.kind, err)
		}
	}
	movie1, series, episode, movie2, gone, held := prefix+"-m1", prefix+"-s", prefix+"-s1e1", prefix+"-m2", prefix+"-gone", prefix+"-held"
	batchEquivExec(t, pool, `INSERT INTO media_items (content_id, type, title) VALUES ($1, 'movie', $1), ($2, 'series', $2), ($3, 'movie', $3), ($4, 'ebook', $4)`, movie1, series, movie2, held)
	batchEquivExec(t, pool, `INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $4), ($2, $5), ($3, $4)`, movie1, series, movie2, movies, tv)
	batchEquivExec(t, pool, `INSERT INTO episodes (content_id, series_id, season_number, episode_number, title) VALUES ($1, $2, 1, 1, 'Pilot')`, episode, series)
	t.Cleanup(func() {
		batchEquivExec(t, pool, `DELETE FROM users WHERE id = $1`, userID)
		batchEquivExec(t, pool, `DELETE FROM episodes WHERE content_id = $1`, episode)
		batchEquivExec(t, pool, `DELETE FROM media_items WHERE content_id = ANY($1)`, []string{movie1, series, movie2, held})
		batchEquivExec(t, pool, `DELETE FROM media_folders WHERE id = ANY($1)`, []int{movies, tv})
	})
	// Newest first: movie 1, the series, its episode, an item the catalog no
	// longer has, a book in no library, movie 2.
	now := time.Now().UTC().Truncate(time.Second)
	order := []string{movie1, series, episode, gone, held, movie2}
	lists := []PersonalList{PersonalListFavorites, PersonalListWatchlist, PersonalListNotInterested}
	for _, list := range lists {
		for i, id := range order {
			batchEquivExec(t, pool, `INSERT INTO `+string(list)+` (user_id, profile_id, media_item_id, added_at) VALUES ($1, 'p1', $2, $3)`, userID, id, now.Add(-time.Duration(i)*time.Hour))
		}
	}

	repo := NewItemRepository(pool)
	keyOf := func(id string) *userstore.ListKey {
		for i, o := range order {
			if o == id {
				return &userstore.ListKey{AddedAt: now.Add(-time.Duration(i) * time.Hour).Format(time.RFC3339Nano), MediaItemID: id}
			}
		}
		t.Fatalf("no key for %s", id)
		return nil
	}
	for _, list := range lists {
		for _, tc := range []struct {
			name   string
			filter AccessFilter
			after  *userstore.ListKey
			limit  int
			want   []string
		}{
			{"unrestricted", AccessFilter{}, nil, 10, []string{movie1, series, episode, movie2}},
			{"TV only", AccessFilter{AllowedLibraryIDs: []int{tv}}, nil, 10, []string{series, episode}},
			{"movies only, first page", AccessFilter{AllowedLibraryIDs: []int{movies}}, nil, 1, []string{movie1}},
			{"movies only, past the hidden entries", AccessFilter{AllowedLibraryIDs: []int{movies}}, keyOf(movie1), 1, []string{movie2}},
			{"movies only, last page", AccessFilter{AllowedLibraryIDs: []int{movies}}, keyOf(movie2), 1, []string{}},
			{"TV library disabled", AccessFilter{DisabledLibraryIDs: []int{tv}}, nil, 10, []string{movie1, movie2}},
			{"no libraries allowed", AccessFilter{AllowedLibraryIDs: []int{}}, nil, 10, []string{}},
		} {
			rows, err := repo.ListVisiblePersonalPage(ctx, list, userID, "p1", tc.filter, tc.after, tc.limit)
			if err != nil {
				t.Fatalf("%s %s: %v", list, tc.name, err)
			}
			got := []string{}
			for _, r := range rows {
				got = append(got, r.MediaItemID)
			}
			if strings.Join(got, ",") != strings.Join(tc.want, ",") {
				t.Errorf("%s %s: got %v, want %v", list, tc.name, got, tc.want)
			}
		}
	}
	assertPersonalListPagePlans(t, pool, lists, userID, []AccessFilter{{}, {AllowedLibraryIDs: []int{movies}}}, keyOf(movie1))
}

// assertPersonalListPagePlans checks that each list's profile index, not a
// full sort, supplies the page order of the visible page query. Sequential
// scans and sorts are disabled only in this transaction because the isolated
// test rows and shared database statistics may not favor an index naturally;
// a sort still appears when no index can supply the order.
func assertPersonalListPagePlans(t *testing.T, pool *pgxpool.Pool, lists []PersonalList, userID int, filters []AccessFilter, after *userstore.ListKey) {
	t.Helper()
	ctx := context.Background()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, "SET LOCAL enable_seqscan = off; SET LOCAL enable_sort = off"); err != nil {
		t.Fatal(err)
	}
	for _, list := range lists {
		for _, filter := range filters {
			query, args, err := personalListPageSQL(list, userID, "p1", filter, after, 50)
			if err != nil {
				t.Fatal(err)
			}
			var plan []byte
			if err := tx.QueryRow(ctx, "EXPLAIN (FORMAT JSON) "+query, args...).Scan(&plan); err != nil {
				t.Fatal(err)
			}
			if !json.Valid(plan) {
				t.Fatalf("invalid plan: %s", plan)
			}
			index := "idx_" + string(list) + "_profile"
			if !strings.Contains(string(plan), `"Index Name": "`+index+`"`) || strings.Contains(string(plan), `"Node Type": "Sort"`) {
				t.Fatalf("%s (filter %+v): page order not supplied by %s: %s", list, filter, index, plan)
			}
		}
	}
}

// TestWatchlistSkipsHiddenSavedSortDB: a profile's saved Watchlist sort by a
// rating the administrator hides is skipped, so the list keeps its own order
// (newest added first) and reports no sort, on the offset and the cursor
// paths. Ordering by the hidden score would rank the titles by a number the
// cards leave out. The three titles are in reverse of their critic order in
// the list, so a page in critic order fails.
func TestWatchlistSkipsHiddenSavedSortDB(t *testing.T) {
	pool := newBatchEquivTestPool(t)
	ctx := context.Background()
	prefix := fmt.Sprintf("hidden-watchlist-%d", time.Now().UnixNano())

	var userID, library int
	if err := pool.QueryRow(ctx, `INSERT INTO users (username, role) VALUES ($1, 'user') RETURNING id`, prefix).Scan(&userID); err != nil {
		t.Fatalf("seed user: %v", err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('movies', $1, true) RETURNING id`, prefix).Scan(&library); err != nil {
		t.Fatalf("seed folder: %v", err)
	}
	x, y, z := prefix+"-x", prefix+"-y", prefix+"-z"
	t.Cleanup(func() {
		batchEquivExec(t, pool, `DELETE FROM users WHERE id = $1`, userID)
		batchEquivExec(t, pool, `DELETE FROM media_items WHERE content_id = ANY($1)`, []string{x, y, z})
		batchEquivExec(t, pool, `DELETE FROM media_folders WHERE id = $1`, library)
	})
	for _, title := range []struct {
		id     string
		critic int
	}{{x, 90}, {y, 80}, {z, 10}} {
		batchEquivExec(t, pool, `INSERT INTO media_items (content_id, type, title, rating_rt_critic) VALUES ($1, 'movie', $1, $2)`, title.id, title.critic)
		batchEquivExec(t, pool, `INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, title.id, library)
	}

	provider := pgstore.NewPostgresProvider(pool)
	store, err := provider.ForUser(ctx, userID)
	if err != nil {
		t.Fatalf("user store: %v", err)
	}
	const profileID = "p1"
	if err := store.CreateProfile(ctx, userstore.Profile{ID: profileID, Name: profileID}); err != nil {
		t.Fatalf("create profile: %v", err)
	}
	// Z was added last, so the list's own order is Z, Y, X.
	now := time.Now().UTC().Truncate(time.Second)
	for i, id := range []string{x, y, z} {
		if _, err := store.AddToWatchlistAt(ctx, profileID, id, now.Add(time.Duration(i-2)*time.Hour)); err != nil {
			t.Fatalf("add %s to the watchlist: %v", id, err)
		}
	}
	if err := store.SetCollectionSortPreference(ctx, userstore.CollectionSortPreference{
		ProfileID: profileID, CollectionKind: string(CatalogSourceWatchlist),
		CollectionID: userstore.PersonalSortPreferenceCollectionID, SortField: "rating_rt_critic", SortOrder: "desc",
	}); err != nil {
		t.Fatalf("save the watchlist sort: %v", err)
	}

	// No rating policy: the critic source is hidden.
	resolver := NewCatalogResolver(NewBrowseRepository(pool), NewItemRepository(pool)).WithUserStoreProvider(provider)
	viewer := AccessFilter{UserID: userID, ProfileID: profileID, AllowedLibraryIDs: []int{library}}
	for _, tc := range []struct {
		name   string
		cursor bool
	}{{"offset", false}, {"cursor", true}} {
		t.Run(tc.name, func(t *testing.T) {
			page, err := resolver.Resolve(ctx, CatalogRequest{
				Source: CatalogSourceWatchlist, UseSourceOrder: true, CursorPaging: tc.cursor, Limit: 10,
			}, viewer)
			if err != nil {
				t.Fatalf("resolve the watchlist: %v", err)
			}
			got := make([]string, 0, len(page.Items))
			for _, item := range page.Items {
				got = append(got, item.ContentID)
			}
			if want := []string{z, y, x}; !slices.Equal(got, want) {
				t.Errorf("watchlist = %v, want the list's own order %v", got, want)
			}
			if page.EffectiveSort != (QuerySort{}) {
				t.Errorf("effective sort = %+v, want none", page.EffectiveSort)
			}
			if page.Total != 3 {
				t.Errorf("total = %d, want 3", page.Total)
			}
		})
	}
}

// With hide-watched on, the watchlist keeps a series while one of its
// available episodes lacks a completed progress row, probing each episode's
// row. Pin that probe to the primary key. Served from the completed-history
// cursor index, whose leading updated_at cannot seek the episode, each probe
// reads through the profile's completed history. Catalog statements are
// cached, so the generic plan is the one to check. Shared dev's and a large
// synthetic sandbox's generic plans chose the cursor index for this probe;
// this fixture does too while the filter implies the index predicate: with
// production's extended statistics, many ten-row profiles make one profile
// look small, VACUUM makes the index-only scan look as cheap as it is, and
// the series is short.
func TestWatchlistVisibleSeriesProbeUsesPrimaryKeyDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	// One connection keeps the temporary tables below in scope.
	cfg.MaxConns = 1
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if _, err := pool.Exec(t.Context(), `
		CREATE TEMP TABLE media_items (content_id text PRIMARY KEY, type text);
		CREATE TEMP TABLE user_watchlist (user_id integer, profile_id text, media_item_id text, PRIMARY KEY (user_id, profile_id, media_item_id));
		CREATE TEMP TABLE episodes (content_id text PRIMARY KEY, series_id text, season_number integer, episode_number integer);
		CREATE INDEX ON episodes (series_id, season_number, episode_number);
		CREATE TEMP TABLE episode_libraries (episode_id text, media_folder_id integer, PRIMARY KEY (episode_id, media_folder_id));
		CREATE TEMP TABLE user_watch_progress (user_id integer, profile_id text, media_item_id text,
			position_seconds double precision, completed boolean NOT NULL, updated_at timestamptz,
			PRIMARY KEY (user_id, profile_id, media_item_id));
		CREATE INDEX user_watch_progress_completed_cursor ON user_watch_progress (user_id, profile_id, updated_at DESC, media_item_id DESC) WHERE completed;
		CREATE STATISTICS (dependencies, ndistinct) ON user_id, profile_id FROM user_watch_progress;
		CREATE TEMP TABLE user_history_hidden_items (user_id integer, profile_id text, media_item_id text,
			hidden_before timestamptz, PRIMARY KEY (user_id, profile_id, media_item_id));
		INSERT INTO media_items VALUES ('series-1', 'series');
		INSERT INTO user_watchlist VALUES (1, 'heavy', 'series-1');
		INSERT INTO episodes SELECT 'episode-' || n, 'series-1', 1, n FROM generate_series(1, 20) n;
		INSERT INTO episode_libraries SELECT content_id, 1 FROM episodes;
		INSERT INTO user_watch_progress SELECT 1, 'heavy', 'movie-' || n, 0, TRUE, now() - n * interval '1 minute' FROM generate_series(1, 2000) n;
		INSERT INTO user_watch_progress SELECT u, 'light-' || u, 'movie-' || n, 0, TRUE, now() - n * interval '1 minute' FROM generate_series(2, 1001) u, generate_series(1, 10) n;
		ANALYZE media_items; ANALYZE user_watchlist; ANALYZE episodes; ANALYZE episode_libraries; ANALYZE user_history_hidden_items;
	`); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(t.Context(), `VACUUM ANALYZE user_watch_progress`); err != nil {
		t.Fatal(err)
	}
	conn, err := pool.Acquire(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	query := `SELECT mi.content_id FROM media_items mi
		WHERE EXISTS (SELECT 1 FROM user_watchlist personal_source WHERE personal_source.user_id=$1 AND personal_source.profile_id=$2 AND personal_source.media_item_id=mi.content_id)
		AND ` + watchlistVisibleSeriesPredicate
	results, err := conn.Conn().PgConn().Exec(t.Context(), "EXPLAIN (GENERIC_PLAN, FORMAT JSON) "+query).ReadAll()
	if err != nil || len(results) != 1 || len(results[0].Rows) != 1 {
		t.Fatalf("explain generic plan: %d results, err %v", len(results), err)
	}
	raw := results[0].Rows[0][0]
	var documents []struct {
		Plan playableTargetPlan `json:"Plan"`
	}
	if err := json.Unmarshal(raw, &documents); err != nil || len(documents) != 1 {
		t.Fatalf("plan documents = %d, err %v", len(documents), err)
	}
	var indexes []string
	var walk func(playableTargetPlan)
	walk = func(node playableTargetPlan) {
		if node.Relation == "user_watch_progress" {
			indexes = append(indexes, node.Index)
		}
		for _, child := range node.Children {
			walk(child)
		}
	}
	walk(documents[0].Plan)
	if len(indexes) == 0 || slices.ContainsFunc(indexes, func(index string) bool { return index != "user_watch_progress_pkey" }) {
		t.Fatalf("watched-episode probe reads progress through %v; want only user_watch_progress_pkey\n%s", indexes, raw)
	}
}
