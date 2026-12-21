package catalog

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

func TestLookupAdminCatalogItemsDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("connect test database: %v", err)
	}
	t.Cleanup(pool.Close)

	suffix := time.Now().UnixNano()
	var libA, libB int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('movies', $1, TRUE) RETURNING id`, fmt.Sprintf("lookup-a-%d", suffix)).Scan(&libA); err != nil {
		t.Fatalf("seed libA: %v", err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('movies', $1, TRUE) RETURNING id`, fmt.Sprintf("lookup-b-%d", suffix)).Scan(&libB); err != nil {
		t.Fatalf("seed libB: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id IN ($1, $2)`, libA, libB)
	})

	m1 := fmt.Sprintf("lookup-m1-%d", suffix)
	m2 := fmt.Sprintf("lookup-m2-%d", suffix)
	imdbShared := fmt.Sprintf("tt%07d", (suffix%7000000)+2000001)
	tmdb1 := strconv.FormatInt((suffix%700000)+200001, 10)
	tmdb2 := strconv.FormatInt((suffix%700000)+200002, 10)
	for _, r := range []struct {
		cid, imdb, tmdb string
		lib             int
	}{
		{m1, imdbShared, tmdb1, libA},
		{m2, imdbShared, tmdb2, libB},
	} {
		if _, err := pool.Exec(ctx, `INSERT INTO media_items (content_id, type, title, year, imdb_id, tmdb_id) VALUES ($1, 'movie', $1, 2024, $2, $3)`, r.cid, r.imdb, r.tmdb); err != nil {
			t.Fatalf("seed item %s: %v", r.cid, err)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, r.cid, r.lib); err != nil {
			t.Fatalf("link item %s: %v", r.cid, err)
		}
		cid := r.cid
		t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = $1`, cid) })
	}

	repo := NewItemRepository(pool)
	// Scoped to libA, imdbShared resolves unambiguously to m1; missing ref reported with exact index.
	res, err := repo.LookupAdminCatalogItems(ctx, []AdminCatalogLookupRef{
		{TmdbID: tmdb1, MediaType: "movie"},
		{ImdbID: "tt0000000"},
		{ImdbID: imdbShared},
	}, AdminCatalogItemFilter{LibraryID: libA})
	if err != nil {
		t.Fatalf("lookup libA: %v", err)
	}
	if len(res.Items) != 1 || res.Items[0].ContentID != m1 {
		t.Fatalf("libA items = %+v, want [%s]", res.Items, m1)
	}
	if len(res.Unmatched) != 1 || res.Unmatched[0].Index != 1 || res.Unmatched[0].Reason != "not_found" {
		t.Fatalf("libA unmatched = %+v", res.Unmatched)
	}

	// Globally, imdbShared matches both libA and libB -> ambiguous at index 0.
	globalRes, err := repo.LookupAdminCatalogItems(ctx, []AdminCatalogLookupRef{
		{ImdbID: imdbShared},
		{ContentID: m2},
	}, AdminCatalogItemFilter{})
	if err != nil {
		t.Fatalf("lookup global: %v", err)
	}
	if len(globalRes.Items) != 1 || globalRes.Items[0].ContentID != m2 {
		t.Fatalf("global items = %+v, want [%s]", globalRes.Items, m2)
	}
	if len(globalRes.Unmatched) != 1 || globalRes.Unmatched[0].Index != 0 || globalRes.Unmatched[0].Reason != "ambiguous" {
		t.Fatalf("global unmatched = %+v", globalRes.Unmatched)
	}
}
