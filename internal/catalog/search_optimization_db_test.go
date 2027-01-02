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
	batchEquivExec(t, pool, "UPDATE episode_catalog_entries SET title='BTS Zulu' WHERE episode_id=$1 AND media_folder_id=$2", id("bts-pilot"), second)
	// This title matches "BTS" by name and by alias. It must appear once.
	batchEquivExec(t, pool, "INSERT INTO media_item_aliases(content_id,title,kind,provider) VALUES($1,'BTS World','alternate','fixture')", id("bts"))
	repo := NewItemRepository(pool)
	filter := AccessFilter{AllowedLibraryIDs: []int{library, second}}
	// A short final page and a walk by cursor must list the same best
	// copy. The stale title would rank the pilot after the special.
	check := func(term string, want []string) {
		t.Helper()
		full, err := repo.SearchCursorPage(t.Context(), term, nil, 60, nil, filter, true)
		if err != nil {
			t.Fatal(err)
		}
		if got := contentIDsFromMediaItems(full.Items); !slices.Equal(got, want) || full.Total != len(want) || !full.TotalExact || full.HasMore {
			t.Errorf("%q: first page lists %v, total %d, want %v", term, got, full.Total, want)
		}
		if got := searchPages(t, repo, term, nil, filter); !slices.Equal(got, want) {
			t.Errorf("%q: cursor pages list %v, want %v", term, got, want)
		}
		// Both title fixtures fill the first two slots and the lookahead.
		// The one-row overview fixture always needs episode ranking.
		if len(want) <= 2 {
			return
		}
		for _, count := range []bool{true, false} {
			tracer.sent = nil
			page, err := repo.SearchCursorPage(t.Context(), term, nil, 2, nil, filter, count)
			if err != nil {
				t.Fatal(err)
			}
			if !page.HasMore || page.Next == nil || !slices.Equal(contentIDsFromMediaItems(page.Items), want[:2]) {
				t.Fatalf("%q first page with count=%t: %+v", term, count, page)
			}
			if page.TotalExact != count || count && page.Total != len(want) {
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
			var checkPlan func(playableTargetPlan)
			checkPlan = func(node playableTargetPlan) {
				if node.Relation == "episode_catalog_entries" && node.Loops > 0 {
					t.Errorf("a full title page read episodes %.0f times", node.Loops)
				}
				for _, child := range node.Children {
					checkPlan(child)
				}
			}
			checkPlan(plans[0].Plan)
		}
	}
	check("BTS", []string{id("bts"), id("bts-year"), id("bts-live"), id("break-the-silence"),
		id("road-to-bts"), id("btsx-alias"), id("bts-finale"), id("bts-pilot"), id("bts-special")})
	// Six media titles leave the seventh (lookahead) row to an episode.
	page, err := repo.SearchCursorPage(t.Context(), "BTS", nil, 6, nil, filter, true)
	if err != nil || !page.HasMore || page.Total != 9 || !page.TotalExact {
		t.Errorf("mixed page total = %d (exact=%v, more=%v), want 9: %v", page.Total, page.TotalExact, page.HasMore, err)
	}

	// A longer query takes the ordinary title and overview paths. This
	// time the winning copy sits in the second library.
	titles, err := repo.SearchCursorPage(t.Context(), "the godfather", nil, 60, nil, filter, true)
	if err != nil {
		t.Fatal(err)
	}
	batchEquivExec(t, pool, `UPDATE episode_catalog_entries SET title = CASE
		WHEN episode_id=$1 THEN 'The Godfather Special'
		WHEN media_folder_id=$2 THEN 'The Godfather' ELSE 'The Godfather Zulu' END
		WHERE episode_id IN ($1,$3)`, id("bts-special"), second, id("bts-pilot"))
	check("the godfather", append(contentIDsFromMediaItems(titles.Items), id("bts-pilot"), id("bts-special")))

	// The copy matching the year ranks higher but misses the overview
	// threshold. The other copy must still be eligible.
	batchEquivExec(t, pool, `UPDATE episode_catalog_entries SET
		year = CASE WHEN media_folder_id=$1 THEN 2022 ELSE 2021 END,
		search_overview_vector = to_tsvector('english', CASE WHEN media_folder_id=$1 THEN 'Zyxqfall' ELSE 'Zyxqfall Zyxqfall' END)
		WHERE episode_id=$2`, second, id("bts-pilot"))
	check("Zyxqfall 2022", []string{id("bts-pilot")})
}
