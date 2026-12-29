package catalog

import (
	"context"
	"fmt"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func searchOptimizationPool(t *testing.T, tracer pgx.QueryTracer) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	config, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	config.ConnConfig.Tracer = tracer
	pool, err := pgxpool.NewWithConfig(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func TestSearchUsesCustomPlansPostgres(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	config, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	config.MaxConns = 1
	pool, err := pgxpool.NewWithConfig(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	id := fmt.Sprintf("custom-search-plan-%d", time.Now().UnixNano())
	if _, err := pool.Exec(t.Context(), `INSERT INTO media_items(content_id,type,title) VALUES($1,'movie','Planner Fixture')`, id); err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id=$1`, id) }()
	var library int
	if err := pool.QueryRow(t.Context(), `INSERT INTO media_folders(type,name,enabled) VALUES('movies',$1,true) RETURNING id`, id).Scan(&library); err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id=$1`, library) }()
	if _, err := pool.Exec(t.Context(), `INSERT INTO media_item_libraries(content_id,media_folder_id) VALUES($1,$2)`, id, library); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(t.Context(), "SET plan_cache_mode=force_generic_plan"); err != nil {
		t.Fatal(err)
	}
	repo := NewItemRepository(pool)
	for range 7 {
		page, err := repo.SearchCursorPage(t.Context(), "Planner Fixture", []string{"movie"}, 20, nil, AccessFilter{}, true)
		if err != nil || !slices.Equal(contentIDsFromMediaItems(page.Items), []string{id}) || page.Total != 1 {
			t.Fatalf("cursor search under forced generic mode: page=%+v err=%v", page, err)
		}
		items, total, _, _, err := repo.SearchPage(t.Context(), "Planner Fixture", []string{"movie"}, 20, 0, AccessFilter{}, true)
		if err != nil || !slices.Equal(contentIDsFromMediaItems(items), []string{id}) || total != 1 {
			t.Fatalf("legacy search under forced generic mode: IDs=%v total=%d err=%v", contentIDsFromMediaItems(items), total, err)
		}
	}
	var namedSearchPlans int
	if err := pool.QueryRow(t.Context(), `SELECT count(*) FROM pg_prepared_statements
		WHERE (statement LIKE '%title_scored AS MATERIALIZED%' OR statement LIKE '%title_candidates AS MATERIALIZED%')
		AND statement NOT LIKE '%FROM pg_prepared_statements%'`).Scan(&namedSearchPlans); err != nil {
		t.Fatal(err)
	}
	if namedSearchPlans != 0 {
		t.Fatalf("ranked search retained %d named statements eligible for generic plans", namedSearchPlans)
	}
}

// A page full of higher-ranked media titles needs episode matches only for
// the exact total. Without a total, it should not open the episode index.
func TestMixedSearchFirstPageDB(t *testing.T) {
	tracer := &listingCountTracer{}
	pool := searchOptimizationPool(t, tracer)
	library, id := seedSearchRelevanceFixture(t, pool)
	// The same episode is available in a second library. Its indexed
	// title can differ during a refresh. It still counts only once.
	var second int
	if err := pool.QueryRow(t.Context(), "INSERT INTO media_folders(type,name) VALUES('series',$1) RETURNING id", id("second")).Scan(&second); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { batchEquivExec(t, pool, "DELETE FROM media_folders WHERE id=$1", second) })
	batchEquivExec(t, pool, "INSERT INTO episode_libraries(episode_id,media_folder_id) VALUES ($1,$2)", id("bts-pilot"), second)
	batchEquivExec(t, pool, "UPDATE episode_catalog_entries SET title='BTS Alternate' WHERE episode_id=$1 AND media_folder_id=$2", id("bts-pilot"), second)
	repo := NewItemRepository(pool)
	filter := AccessFilter{AllowedLibraryIDs: []int{library, second}}
	// Six media titles leave the seventh (lookahead) row to an episode.
	page, err := repo.SearchCursorPage(t.Context(), "BTS", nil, 6, nil, filter, true)
	if err != nil || !page.HasMore || page.Total != 9 || !page.TotalExact {
		t.Errorf("mixed page total = %d (exact=%v, more=%v), want 9: %v", page.Total, page.TotalExact, page.HasMore, err)
	}
	for _, count := range []bool{true, false} {
		tracer.sent = nil
		page, err := repo.SearchCursorPage(t.Context(), "BTS", nil, 2, nil, filter, count)
		if err != nil {
			t.Fatal(err)
		}
		if !page.HasMore || page.Next == nil || !slices.Equal(contentIDsFromMediaItems(page.Items), []string{id("bts"), id("bts-year")}) {
			t.Fatalf("first page with count=%t: %+v", count, page)
		}
		if page.TotalExact != count || count && page.Total != 9 {
			t.Errorf("count=%t: total=%d, exact=%t", count, page.Total, page.TotalExact)
		}
		if n := len(tracer.sent); n != 1 {
			t.Errorf("count=%t: search sent %d statements, want one", count, n)
			continue
		}
		if count {
			continue
		}
		stmt := tracer.sent[0]
		var plans []struct{ Plan playableTargetPlan }
		if err := pool.QueryRow(t.Context(), "EXPLAIN (ANALYZE, TIMING OFF, FORMAT JSON) "+stmt.SQL, stmt.Args...).Scan(&plans); err != nil {
			t.Fatal(err)
		}
		var check func(playableTargetPlan)
		check = func(node playableTargetPlan) {
			if node.Relation == "episode_catalog_entries" && node.Loops > 0 {
				t.Errorf("a full title page read episodes %.0f times", node.Loops)
			}
			for _, child := range node.Children {
				check(child)
			}
		}
		check(plans[0].Plan)
	}
}
