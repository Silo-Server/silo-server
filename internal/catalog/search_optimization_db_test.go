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
