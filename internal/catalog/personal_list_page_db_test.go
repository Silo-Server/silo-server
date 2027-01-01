package catalog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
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

// The History page reads from the catalog. A play is still visible after
// cleanup, but it cannot confer access to a viewer limited to a library.
func TestHistoryWithoutLibraryDB(t *testing.T) {
	pool := newTestPool(t)
	ctx := t.Context()
	id := fmt.Sprintf("removed-movie-%d", time.Now().UnixNano())
	var user int
	if err := pool.QueryRow(ctx, `INSERT INTO users(username,role) VALUES($1,'user') RETURNING id`, id).Scan(&user); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		batchEquivExec(t, pool, `DELETE FROM users WHERE id=$1`, user)
		batchEquivExec(t, pool, `DELETE FROM media_items WHERE content_id=$1`, id)
	})
	batchEquivExec(t, pool, `INSERT INTO media_items(content_id,type,title,status,genres) VALUES($1,'movie',$1,'matched','{Drama}')`, id)
	batchEquivExec(t, pool, `INSERT INTO user_watch_history(id,user_id,profile_id,media_item_id,completed) VALUES($1,$2,'p',$1,true)`, id, user)

	series, episode := id+"-show", id+"-episode"
	t.Cleanup(func() { batchEquivExec(t, pool, `DELETE FROM media_items WHERE content_id=$1`, series) })
	batchEquivExec(t, pool, `INSERT INTO media_items(content_id,type,title,status,genres) VALUES($1,'series',$1,'matched','{Comedy}')`, series)
	batchEquivExec(t, pool, `INSERT INTO episodes(content_id,series_id,season_number,episode_number,title) VALUES($1,$2,1,1,'Pilot')`, episode, series)
	batchEquivExec(t, pool, `INSERT INTO user_watch_history(id,user_id,profile_id,media_item_id,completed) VALUES($1,$2,'p',$1,true)`, episode, user)

	items := NewItemRepository(pool)
	detail := NewDetailService(items, NewEpisodeRepository(pool), NewSeasonRepository(pool), nil, nil)
	for _, tc := range []struct {
		viewer  AccessFilter
		allowed bool
	}{
		{AccessFilter{UserID: user, ProfileID: "p"}, true},
		{AccessFilter{UserID: user, ProfileID: "other"}, false},
		{AccessFilter{UserID: user + 1, ProfileID: "p"}, false},
		{AccessFilter{UserID: user, ProfileID: "p", DisabledLibraryIDs: []int{1}}, false},
	} {
		for _, target := range []string{id, series, episode} {
			_, err := detail.resolveDetailTarget(ctx, target, tc.viewer)
			if tc.allowed && err != nil || !tc.allowed && !errors.Is(err, ErrItemNotFound) {
				t.Errorf("detail %s for %d/%s: %v, want access=%t", target, tc.viewer.UserID, tc.viewer.ProfileID, err, tc.allowed)
			}
		}
		visible, err := items.EnsureAccessibleIDs(ctx, []string{id, series}, tc.viewer)
		if err != nil || visible[id] != tc.allowed || visible[series] != tc.allowed {
			t.Errorf("batch access=%v, %v, want access=%t", visible, err, tc.allowed)
		}
	}
	resolver := NewCatalogResolver(NewBrowseRepository(pool), NewItemRepository(pool)).WithUserStoreProvider(postgresCatalogStateProvider{})
	for _, scope := range []struct {
		kind, title, genre string
	}{{"movie", id, "Drama"}, {"episode", "Pilot", "Comedy"}} {
		req := CatalogRequest{Source: CatalogSourceHistory, Query: QueryDefinition{MediaScope: scope.kind}, Limit: 10, UseSourceOrder: true}
		viewer := AccessFilter{UserID: user, ProfileID: "p"}
		for _, cursor := range []bool{true, false} {
			req.CursorPaging = cursor
			result, err := resolver.Resolve(ctx, req, viewer)
			if err != nil {
				t.Fatal(err)
			}
			if len(result.Items) != 1 || result.Items[0].Title != scope.title {
				t.Errorf("%s cursor=%t: want only %s, got %d items", scope.kind, cursor, scope.title, len(result.Items))
			}
			for _, limited := range []AccessFilter{{AllowedLibraryIDs: []int{1}}, {DisabledLibraryIDs: []int{1}}} {
				limited.UserID, limited.ProfileID = user, "p"
				result, err := resolver.Resolve(ctx, req, limited)
				if err != nil {
					t.Fatal(err)
				}
				if len(result.Items) != 0 {
					t.Errorf("%s cursor=%t: restricted history returned %d items", scope.kind, cursor, len(result.Items))
				}
			}
		}
		facets, err := resolver.ListFilters(ctx, req, viewer)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(facets.Genres, []string{scope.genre}) {
			t.Errorf("%s history genres = %v, want %s", scope.kind, facets.Genres, scope.genre)
		}
	}

	batchEquivExec(t, pool, `INSERT INTO user_history_hidden_items(user_id,profile_id,media_item_id,hidden_before,removed_before) VALUES($1,'p',$2,now(),now())`, user, id)
	if err := items.EnsureAccessible(ctx, id, AccessFilter{UserID: user, ProfileID: "p"}); !errors.Is(err, ErrItemNotFound) {
		t.Errorf("detail after removing from History: %v", err)
	}
}

// The first chronological page should read recent plays even for a viewer
// with a long history. A later page can need an older play after episode
// rollup and rewatches, and must still find it.
func TestHistoryCursorRecentPlaysDB(t *testing.T) {
	pool := newTestPool(t)
	ctx := t.Context()
	key := fmt.Sprint(time.Now().UnixNano())
	series, anchored := "series-tvdb-"+key, "episode-tvdb-"+key+"-1-1"
	legacy := "legacy-episode-" + key
	third, fourth := "episode-tvdb-"+key+"-1-3", "episode-tvdb-"+key+"-1-4"
	movies := []string{"movie-0-" + key, "movie-a-" + key, "movie-b-" + key}
	var user int
	if err := pool.QueryRow(ctx, `INSERT INTO users (username, role) VALUES ($1, 'user') RETURNING id`, series).Scan(&user); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		batchEquivExec(t, pool, `DELETE FROM users WHERE id=$1`, user)
		batchEquivExec(t, pool, `DELETE FROM media_items WHERE content_id = ANY($1)`, append(movies, series))
	})
	batchEquivExec(t, pool, `INSERT INTO media_items (content_id, type, title)
		SELECT id, 'movie', id FROM unnest($1::text[]) id UNION ALL SELECT $2, 'series', $2`, movies, series)
	batchEquivExec(t, pool, `INSERT INTO episodes (content_id, series_id, season_number, episode_number, title)
		VALUES ($1, $2, 1, 2, 'Second chapter'), ($3, $2, 1, 3, 'Third chapter'), ($4, $2, 1, 4, 'Fourth chapter')`, legacy, series, third, fourth)
	snapshot := time.Now().UTC().Add(time.Minute).Truncate(time.Second)
	// The first two plays belong to the same series. The tied movies cross
	// the cursor, and a rewatch newer than the snapshot must not move the
	// oldest movie to the front.
	batchEquivExec(t, pool, `INSERT INTO user_watch_history (id, user_id, profile_id, media_item_id, watched_at)
		SELECT n::text, $1, 'p', CASE n WHEN 1 THEN $2 WHEN 2 THEN $3 WHEN 4 THEN $4
			WHEN 0 THEN $5 WHEN 4200 THEN $5 WHEN 5 THEN $8 WHEN 6 THEN $9 ELSE $6 END,
			$7::timestamptz - (CASE n WHEN 0 THEN -1 WHEN 4 THEN 3 ELSE n END) * interval '1 second'
		FROM generate_series(0,4200) n`, user, anchored, legacy, movies[2], movies[0], movies[1], snapshot, third, fourth)
	batchEquivExec(t, pool, "ANALYZE user_watch_history")

	viewer := AccessFilter{UserID: user, ProfileID: "p"}
	req := CatalogRequest{Source: CatalogSourceHistory, Limit: 2, UseSourceOrder: true, CursorPaging: true, SnapshotAt: &snapshot}
	resolver := NewCatalogResolver(NewBrowseRepository(pool), NewItemRepository(pool)).WithUserStoreProvider(postgresCatalogStateProvider{})
	check := func(want []string, more bool) *QueryCursor {
		t.Helper()
		page, err := resolver.Resolve(ctx, req, viewer)
		if err != nil {
			t.Fatal(err)
		}
		if got := contentIDsFromMediaItems(page.Items); !slices.Equal(got, want) || page.HasMore != more || !page.TotalExact || page.Total != 4 {
			t.Fatalf("got %v, more=%t, total=%d exact=%t, want %v, more=%t, total=4 exact", got, page.HasMore, page.Total, page.TotalExact, want, more)
		}
		return page.Next
	}
	req.After = check([]string{series, movies[1]}, true)
	check([]string{movies[2], movies[0]}, false)
	req.After = nil
	assertHistoryPageReads(t, pool, req, viewer, 512)

	episodeReq := req
	episodeReq.Query.MediaScope = "episode"
	// Allow a lookahead for WITH TIES and the play after the snapshot.
	assertHistoryPageReads(t, pool, episodeReq, viewer, 1024+2)
	episodeReq.SearchQuery = "chapter"
	episodePage, err := resolver.Resolve(ctx, episodeReq, viewer)
	if err != nil || !episodePage.HasMore || !episodePage.TotalExact || episodePage.Total != 3 ||
		!slices.Equal(contentIDsFromMediaItems(episodePage.Items), []string{legacy, third}) {
		t.Fatalf("recent episodes: %+v, %v", episodePage, err)
	}

	// The only allowed title is older than the widened read reaches. An
	// empty page must not end a traversal, even without a count.
	limited := viewer
	limited.AllowedContentIDs = movies[:1]
	req.SkipTotal = true
	page, err := resolver.Resolve(ctx, req, limited)
	if err != nil || page.HasMore || page.TotalExact || page.Total != 0 || !slices.Equal(contentIDsFromMediaItems(page.Items), movies[:1]) {
		t.Fatalf("filtered page after rewatches: %+v, %v", page, err)
	}

	// With the last episode beyond the prefix, a continuation still has
	// to find it when the client stops asking for the total.
	batchEquivExec(t, pool, `UPDATE user_watch_history SET watched_at=$3 WHERE user_id=$1 AND media_item_id=$2`,
		user, fourth, snapshot.Add(-time.Hour))
	episodeReq.After, episodeReq.SkipTotal = episodePage.Next, true
	last, err := resolver.Resolve(ctx, episodeReq, viewer)
	if err != nil || last.HasMore || !slices.Equal(contentIDsFromMediaItems(last.Items), []string{fourth}) {
		t.Fatalf("older episode after rewatches: %+v, %v", last, err)
	}

	// A whole import can have one timestamp. The last play in insertion
	// order is the first movie by ID, ahead of every other tied title.
	batchEquivExec(t, pool, `UPDATE user_watch_history SET watched_at=$2 WHERE user_id=$1 AND id <> '0'`, user, snapshot)
	req.SkipTotal = false
	check(movies[:2], true)

	episodeReq.After = nil
	tied, err := resolver.Resolve(ctx, episodeReq, viewer)
	if err != nil || tied.Next == nil || !slices.Equal(contentIDsFromMediaItems(tied.Items), []string{third, fourth}) {
		t.Fatalf("tied episodes: %+v, %v", tied, err)
	}
	episodeReq.After = tied.Next
	last, err = resolver.Resolve(ctx, episodeReq, viewer)
	if err != nil || last.HasMore || !slices.Equal(contentIDsFromMediaItems(last.Items), []string{legacy}) {
		t.Fatalf("tied episode continuation: %+v, %v", last, err)
	}
}

// A viewer who binges a few titles fills no page from the newest plays. Read
// a bounded amount more before falling back to years of history.
func TestHistoryCursorWidensForBingesDB(t *testing.T) {
	pool := newTestPool(t)
	ctx := t.Context()
	key := fmt.Sprintf("binge-%d-", time.Now().UnixNano())
	var user int
	if err := pool.QueryRow(ctx, `INSERT INTO users (username, role) VALUES ($1, 'user') RETURNING id`, key).Scan(&user); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		batchEquivExec(t, pool, `DELETE FROM users WHERE id=$1`, user)
		batchEquivExec(t, pool, `DELETE FROM media_items WHERE content_id LIKE $1`, key+"%")
	})
	batchEquivExec(t, pool, `INSERT INTO media_items (content_id, type, title)
		SELECT $1::text || n, 'movie', $1::text || n FROM generate_series(0, 9) n`, key)
	// The newest 600 plays name three titles. The other seven follow, and
	// then years of rewatches that no first page needs.
	const plays = 20000
	snapshot := time.Now().UTC().Add(time.Minute).Truncate(time.Second)
	batchEquivExec(t, pool, `INSERT INTO user_watch_history (id, user_id, profile_id, media_item_id, watched_at)
		SELECT $2::text || n, $1, 'p', $2::text || CASE WHEN n < 600 THEN n % 3 WHEN n < 607 THEN n - 597 ELSE n % 10 END,
			$3::timestamptz - n * interval '1 second'
		FROM generate_series(0, $4::int - 1) n ORDER BY n DESC`, user, key, snapshot, plays)
	// Another profile's plays are all newer. This viewer has most of the plays,
	// so PostgreSQL expects a walk of everyone's plays in time order to be
	// short, but it would read the other profile's first. Both are stored in
	// time order, like live plays. The third profile has two plays.
	batchEquivExec(t, pool, `INSERT INTO user_watch_history (id, user_id, profile_id, media_item_id, watched_at)
		SELECT $2::text || p || n, $1, p, $2::text || n % 10, $3::timestamptz - n * interval '1 millisecond'
		FROM (VALUES ('recent', $4::int), ('few', 2)) v(p, plays), generate_series(0, plays - 1) n ORDER BY n DESC`, user, key, snapshot, plays*3/10)
	batchEquivExec(t, pool, "ANALYZE user_watch_history")

	tracer := &listingCountTracer{}
	config := pool.Config()
	config.MaxConns, config.ConnConfig.Tracer = 1, tracer
	traced, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(traced.Close)
	if _, err := traced.Exec(ctx, "SET jit=off; SET enable_seqscan=off; SET enable_bitmapscan=off"); err != nil {
		t.Fatal(err)
	}
	resolver := NewCatalogResolver(NewBrowseRepository(traced), NewItemRepository(traced)).WithUserStoreProvider(postgresCatalogStateProvider{})
	isPage := func(sql string) bool {
		return strings.Contains(sql, "FROM user_watch_history h") && strings.Contains(sql, "LIMIT $")
	}

	// The first read already holds every play, so reading more finds nothing.
	tracer.sent = nil
	few, err := resolver.Resolve(ctx, CatalogRequest{Source: CatalogSourceHistory, Limit: 5, UseSourceOrder: true, CursorPaging: true, SkipTotal: true, SnapshotAt: &snapshot},
		AccessFilter{UserID: user, ProfileID: "few"})
	if err != nil || len(few.Items) != 2 || few.HasMore {
		t.Fatalf("short history = %+v, %v", few, err)
	}
	pages := 0
	for _, sent := range tracer.sent {
		if isPage(sent.SQL) {
			pages++
		}
	}
	if pages != 1 {
		t.Errorf("a two-play history took %d page reads, want 1", pages)
	}

	tracer.sent = nil
	page, err := resolver.Resolve(ctx, CatalogRequest{Source: CatalogSourceHistory, Limit: 5, UseSourceOrder: true, CursorPaging: true, SkipTotal: true, SnapshotAt: &snapshot},
		AccessFilter{UserID: user, ProfileID: "p"})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{key + "0", key + "1", key + "2", key + "3", key + "4"}
	if got := contentIDsFromMediaItems(page.Items); !slices.Equal(got, want) || !page.HasMore {
		t.Fatalf("got %v, more=%t, want %v and more", got, page.HasMore, want)
	}
	// The exact total proves the widened read holds every title.
	req := CatalogRequest{Source: CatalogSourceHistory, Limit: 20, UseSourceOrder: true, CursorPaging: true, SnapshotAt: &snapshot}
	all, err := resolver.Resolve(ctx, req, AccessFilter{UserID: user, ProfileID: "p"})
	if err != nil || len(all.Items) != 10 || all.HasMore || all.Total != 10 {
		t.Fatalf("whole history = %d titles, more=%t, total %d, %v", len(all.Items), all.HasMore, all.Total, err)
	}
	var reads float64
	for _, sent := range slices.Clone(tracer.sent) {
		// The exact count reads the whole history by definition.
		if !isPage(sent.SQL) {
			continue
		}
		var plan []byte
		if err := traced.QueryRow(ctx, "EXPLAIN (ANALYZE, TIMING OFF, FORMAT JSON) "+sent.SQL, sent.Args...).Scan(&plan); err != nil {
			t.Fatal(err)
		}
		var rows float64
		if err := traced.QueryRow(ctx, `SELECT COALESCE(SUM((
				(node->>'Actual Rows')::float8 + COALESCE((node->>'Rows Removed by Filter')::float8, 0)
			) * (node->>'Actual Loops')::float8), 0)
			FROM jsonb_path_query($1::jsonb, 'strict $.** ? (@."Relation Name" == "user_watch_history")') node`, plan).Scan(&rows); err != nil {
			t.Fatal(err)
		}
		reads += rows
	}
	if reads == 0 || reads > plays/2 {
		t.Fatalf("two binge pages read %.0f of %d plays", reads, plays)
	}
}

func assertHistoryPageReads(t *testing.T, pool *pgxpool.Pool, req CatalogRequest, viewer AccessFilter, budget int) {
	t.Helper()
	ctx := t.Context()
	executor := newScopeQueryExecutor(pool, req.Query.MediaScope, req.SnapshotAt)
	applyHistoryCursorSource(executor, req, viewer, *req.SnapshotAt)
	plan, _, _, err := executor.forCursorPage().prepareCursorPagePlan(ctx, req.Query, viewer, req.Limit, nil)
	if err != nil {
		t.Fatal(err)
	}
	sql, args, err := plan.cursorSQL(nil)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// The test table is small enough for a sequential scan even with a
	// usable profile index. Exercise the indexed plan.
	if _, err := tx.Exec(ctx, "SET LOCAL jit=off; SET LOCAL enable_seqscan=off; SET LOCAL enable_bitmapscan=off"); err != nil {
		t.Fatal(err)
	}
	var plans []struct{ Plan playableTargetPlan }
	if err := tx.QueryRow(ctx, "EXPLAIN (ANALYZE, TIMING OFF, FORMAT JSON) "+sql, args...).Scan(&plans); err != nil {
		t.Fatal(err)
	}
	var reads float64
	var walk func(playableTargetPlan)
	walk = func(n playableTargetPlan) {
		if n.Relation == "user_watch_history" {
			reads += (n.Rows + n.FilterRows) * n.Loops
		}
		for _, c := range n.Children {
			walk(c)
		}
	}
	walk(plans[0].Plan)
	if reads == 0 || reads > float64(budget) {
		t.Errorf("%q history page read %.0f plays, want at most %d", req.Query.MediaScope, reads, budget)
	}
}

// personalPageSQLCapture keeps the last catalog page statement a connection
// sends, not its count, for EXPLAIN.
type personalPageSQLCapture struct {
	page playableTargetSQLCapture
}

func (c *personalPageSQLCapture) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if strings.Contains(data.SQL, "personal_source") && !strings.Contains(data.SQL, "COUNT(") {
		c.page = playableTargetSQLCapture{query: data.SQL, args: slices.Clone(data.Args)}
	}
	return ctx
}

func (*personalPageSQLCapture) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// A watchlist page stays linear in the profile's list and history under the
// generic plan that pgx's cached statements switch to, which is costed for an
// average profile, when this profile's list and history are far longer. Each
// member's added_at comes from its own joined row rather than a scan of the
// list per member, and each episode's completion is one key lookup rather
// than a pass over the profile's completed progress. The server's hidden plays,
// few enough for the planner to scan whole, are not read again for each episode.
func TestWatchlistCursorPageGenericPlanDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	// One connection, so the session's temporary tables shadow the shared
	// ones for every statement and vanish with the pool.
	cfg.MaxConns = 1
	capture := &personalPageSQLCapture{}
	cfg.ConnConfig.Tracer = capture
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	const movies, episodeCount, others = 600, 600, 2000
	counts := strings.NewReplacer("{movies}", strconv.Itoa(movies), "{episodes}", strconv.Itoa(episodeCount), "{others}", strconv.Itoa(others))
	for _, statement := range []string{
		`CREATE TEMP TABLE media_folders (LIKE public.media_folders INCLUDING ALL);
		CREATE TEMP TABLE media_items (LIKE public.media_items INCLUDING ALL);
		CREATE TEMP TABLE media_item_libraries (LIKE public.media_item_libraries INCLUDING ALL);
		CREATE TEMP TABLE episodes (LIKE public.episodes INCLUDING ALL);
		CREATE TEMP TABLE episode_libraries (LIKE public.episode_libraries INCLUDING ALL);
		CREATE TEMP TABLE user_watchlist (LIKE public.user_watchlist INCLUDING ALL);
		CREATE TEMP TABLE user_watch_progress (LIKE public.user_watch_progress INCLUDING ALL);
		CREATE TEMP TABLE user_history_hidden_items (LIKE public.user_history_hidden_items INCLUDING ALL);
		CREATE TEMP TABLE user_profiles (LIKE public.user_profiles INCLUDING ALL);
		CREATE TEMP TABLE user_collection_sort_preferences (LIKE public.user_collection_sort_preferences INCLUDING ALL);
		CREATE TEMP TABLE manga_chapters (LIKE public.manga_chapters INCLUDING ALL);
		INSERT INTO user_profiles (user_id, id, name, remove_watched_from_watchlist) VALUES (1, 'p1', 'Plan', TRUE);
		INSERT INTO media_folders (id, type, name, enabled) VALUES (1, 'movies', 'plan', TRUE);
		INSERT INTO media_items (content_id, type, title) VALUES ('series-done', 'series', 'Finished'), ('series-open', 'series', 'Unfinished')`,
		`INSERT INTO media_items (content_id, type, title) SELECT 'movie-' || n, 'movie', 'Movie' FROM generate_series(1, {movies}) n`,
		`INSERT INTO episodes (content_id, series_id, season_number, episode_number, title)
			SELECT s || '-e' || n, s, 1, n, 'Episode' FROM generate_series(1, {episodes}) n, unnest(ARRAY['series-done', 'series-open']) s`,
		// The profile finished every episode but the open series' last.
		`INSERT INTO user_watch_progress (user_id, profile_id, media_item_id, completed, updated_at)
			SELECT 1, 'p1', content_id, TRUE, now() FROM episodes WHERE content_id <> 'series-open-e{episodes}'`,
		// Added in descending content order, so the newest member is the open
		// series.
		`INSERT INTO media_item_libraries (content_id, media_folder_id) SELECT content_id, 1 FROM media_items;
		INSERT INTO episode_libraries (episode_id, media_folder_id) SELECT content_id, 1 FROM episodes;
		INSERT INTO user_watchlist (user_id, profile_id, media_item_id, added_at)
			SELECT 1, 'p1', content_id, now() - row_number() OVER (ORDER BY content_id DESC) * interval '1 minute' FROM media_items`,
		// Many other profiles with one list entry and five finished plays each,
		// so statistics put a profile far below this one.
		`INSERT INTO user_watchlist (user_id, profile_id, media_item_id, added_at)
			SELECT 2, 'other-' || p, 'movie-1', now() FROM generate_series(1, {others}) p;
		INSERT INTO user_watch_progress (user_id, profile_id, media_item_id, completed, updated_at)
			SELECT 2, 'other-' || p, 'play-' || n, TRUE, now() FROM generate_series(1, {others}) p, generate_series(1, 5) n;
		INSERT INTO user_history_hidden_items (user_id, profile_id, media_item_id, hidden_before)
			SELECT 1, 'p1', 'hidden-' || n, now() FROM generate_series(1, 200) n;
		INSERT INTO user_history_hidden_items (user_id, profile_id, media_item_id, hidden_before)
			SELECT 2, 'other-' || p, 'series-done-e1', now() FROM generate_series(1, 60) p;
		ANALYZE media_folders; ANALYZE media_items; ANALYZE media_item_libraries; ANALYZE episodes; ANALYZE episode_libraries;
		ANALYZE user_watchlist; ANALYZE user_watch_progress; ANALYZE user_history_hidden_items`,
	} {
		if _, err := pool.Exec(t.Context(), counts.Replace(statement)); err != nil {
			t.Fatal(err)
		}
	}

	resolver := NewCatalogResolver(NewBrowseRepository(pool), NewItemRepository(pool)).WithUserStoreProvider(pgstore.NewPostgresProvider(pool))
	page, err := resolver.Resolve(t.Context(), CatalogRequest{
		Source: CatalogSourceWatchlist, UseSourceOrder: true, CursorPaging: true, Limit: 3,
	}, AccessFilter{UserID: 1, ProfileID: "p1", AllowedLibraryIDs: []int{1}})
	if err != nil {
		t.Fatal(err)
	}
	got := make([]string, 0, len(page.Items))
	for _, item := range page.Items {
		got = append(got, item.ContentID)
	}
	// The finished series is hidden and the open one leads.
	if want := []string{"series-open", "movie-99", "movie-98"}; !slices.Equal(got, want) || page.Total != movies+1 {
		t.Fatalf("watchlist page = %v of %d, want %v of %d", got, page.Total, want, movies+1)
	}
	if capture.page.query == "" {
		t.Fatal("the page statement was not captured")
	}

	plan, raw := explainOnePlayableTargetPlan(t, pool, &capture.page, "watchlist")
	comparisons, _ := plan.work()
	listRows := plan.relationRowsRead("user_watchlist")
	progressRows := plan.progressRowsRead()
	hiddenRows := plan.relationRowsRead("user_history_hidden_items")
	members := float64(movies + 2)
	if comparisons > 2*members || listRows > 2*members || progressRows > 2*episodeCount || hiddenRows > 2*members {
		t.Fatalf("generic page plan made %.0f join comparisons and read %.0f list, %.0f progress and %.0f hidden-play rows; want each at most twice the %.0f members or %d episodes\n%s",
			comparisons, listRows, progressRows, hiddenRows, members, episodeCount, raw)
	}

	assertWatchlistContinuationsSeek(t, pool, resolver, capture, movies)
}

// assertWatchlistContinuationsSeek checks that a continuation deep in the
// plan test's watchlist starts at its cursor in either direction: the seek
// bound on added_at lets the list's index begin there instead of reading
// every member before it.
func assertWatchlistContinuationsSeek(t *testing.T, pool *pgxpool.Pool, resolver *CatalogResolver, capture *personalPageSQLCapture, movies int) {
	t.Helper()
	visible := make([]string, 0, movies+1)
	visible = append(visible, "series-open")
	for n := 1; n <= movies; n++ {
		visible = append(visible, "movie-"+strconv.Itoa(n))
	}
	slices.Sort(visible)
	slices.Reverse(visible)                  // newest first, as added
	const pageSize, deep, next = 200, 400, 3 // the cursor limit caps a page at 200
	for _, order := range []string{"desc", querySortAsc} {
		want := slices.Clone(visible)
		if order == querySortAsc {
			slices.Reverse(want)
		}
		request := CatalogRequest{
			Source: CatalogSourceWatchlist, UseSourceOrder: true, CursorPaging: true,
			Query: QueryDefinition{Sort: QuerySort{Field: defaultSortField, Order: order}},
		}
		var got []string
		for _, limit := range []int{pageSize, pageSize, next} {
			request.Limit = limit
			result, err := resolver.Resolve(t.Context(), request, AccessFilter{UserID: 1, ProfileID: "p1", AllowedLibraryIDs: []int{1}})
			if err != nil {
				t.Fatal(err)
			}
			for _, item := range result.Items {
				got = append(got, item.ContentID)
			}
			request.After = result.Next
		}
		if !slices.Equal(got, want[:deep+next]) {
			t.Fatalf("%s watchlist pages gave %d items ending %v, want %d ending %v",
				order, len(got), got[max(0, len(got)-next):], deep+next, want[deep:deep+next])
		}
		plan, raw := explainOnePlayableTargetPlan(t, pool, &capture.page, "watchlist continuation")
		if listRows := plan.relationRowsRead("user_watchlist"); listRows > float64(movies)/4 {
			t.Fatalf("%s continuation after %d members read %.0f list rows; want it to start at the cursor\n%s", order, deep, listRows, raw)
		}
	}
}
