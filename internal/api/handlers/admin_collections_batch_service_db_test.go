package handlers

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
)

func TestAdminCollectionBatchServiceValidationAndSyncDB(t *testing.T) {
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

	repo := catalog.NewLibraryCollectionRepository(pool)
	itemRepo := catalog.NewItemRepository(pool)
	h := &LibraryCollectionHandler{repo: repo, itemRepo: itemRepo}

	suffix := time.Now().UnixNano()
	var libID int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('movies', $1, TRUE) RETURNING id`, fmt.Sprintf("svc-col-%d", suffix)).Scan(&libID); err != nil {
		t.Fatalf("seed library: %v", err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id = $1`, libID) })

	cid1 := fmt.Sprintf("svc-col-m1-%d", suffix)
	cid2 := fmt.Sprintf("svc-col-m2-%d", suffix)
	cid3 := fmt.Sprintf("svc-col-m3-%d", suffix)
	imdb1 := fmt.Sprintf("tt%07d", (suffix%8000000)+1000001)
	imdbDup := fmt.Sprintf("tt%07d", (suffix%8000000)+1000002)
	tmdb1 := strconv.FormatInt((suffix%800000)+100001, 10)

	for _, row := range []struct{ id, imdb, tmdb string }{
		{cid1, imdb1, tmdb1},
		{cid2, imdbDup, strconv.FormatInt((suffix%800000)+100002, 10)},
		{cid3, imdbDup, strconv.FormatInt((suffix%800000)+100003, 10)},
	} {
		if _, err := pool.Exec(ctx, `INSERT INTO media_items (content_id, type, title, year, imdb_id, tmdb_id) VALUES ($1, 'movie', $1, 2024, $2, $3)`, row.id, row.imdb, row.tmdb); err != nil {
			t.Fatalf("seed item %s: %v", row.id, err)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, row.id, libID); err != nil {
			t.Fatalf("link item %s: %v", row.id, err)
		}
		rowID := row.id
		t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = $1`, rowID) })
	}

	col, err := repo.Create(ctx, catalog.CreateLibraryCollectionInput{LibraryID: libID, Slug: fmt.Sprintf("svc-col-%d", suffix), Title: "Svc", CollectionType: "manual"})
	if err != nil {
		t.Fatalf("create collection: %v", err)
	}
	t.Cleanup(func() { _ = repo.Delete(context.Background(), col.ID) })

	// Non-empty replace matching nothing must fail (wipe guard).
	if _, err := h.ReplaceAdminCollectionItems(WithAdminCollectionExpectedRevision(ctx, -1), col.ID, []AdminCollectionItemRef{{ImdbID: "tt0000000"}}); err == nil {
		t.Fatal("expected 422 wipe guard when non-empty payload matches nothing")
	}

	// Duplicate resolved alias (imdb + tmdb pointing to cid1) must fail.
	var batchErr *AdminCollectionBatchError
	_, err = h.ReplaceAdminCollectionItems(WithAdminCollectionExpectedRevision(ctx, -1), col.ID, []AdminCollectionItemRef{
		{ImdbID: imdb1},
		{TmdbID: tmdb1, MediaType: "movie"},
	})
	if !errors.As(err, &batchErr) || batchErr.Code != "duplicate" {
		t.Fatalf("alias duplicate err = %v, want duplicate batch error", err)
	}

	// Ambiguous external ID within same library must fail.
	_, err = h.ReplaceAdminCollectionItems(WithAdminCollectionExpectedRevision(ctx, -1), col.ID, []AdminCollectionItemRef{{ImdbID: imdbDup}})
	if !errors.As(err, &batchErr) || batchErr.Code != "ambiguous" {
		t.Fatalf("ambiguous err = %v, want ambiguous batch error", err)
	}

	// Order-preserving replace with tolerated missing ref.
	res, err := h.ReplaceAdminCollectionItems(WithAdminCollectionExpectedRevision(ctx, -1), col.ID, []AdminCollectionItemRef{
		{ContentID: cid2},
		{ImdbID: "tt0000000"},
		{TmdbID: tmdb1, MediaType: "movie"},
	})
	if err != nil {
		t.Fatalf("replace failed: %v", err)
	}
	if res.ItemCount != 2 || res.Matched != 2 || res.Unmatched != 1 || len(res.UnmatchedSample) != 1 {
		t.Fatalf("replace result = %+v", res)
	}
	items, err := repo.ListItems(ctx, col.ID)
	if err != nil {
		t.Fatalf("list items: %v", err)
	}
	if !slices.Equal([]string{items[0].MediaItemID, items[1].MediaItemID}, []string{cid2, cid1}) {
		t.Fatalf("order = [%s, %s], want [%s, %s]", items[0].MediaItemID, items[1].MediaItemID, cid2, cid1)
	}

	// Overlap between add (by imdb) and remove (by content_id) must fail before writes.
	_, err = h.PatchAdminCollectionItems(ctx, col.ID, []AdminCollectionItemRef{{ImdbID: imdb1}}, []AdminCollectionItemRef{{ContentID: cid1}})
	if !errors.As(err, &batchErr) || batchErr.Code != "conflict" {
		t.Fatalf("overlap err = %v, want conflict batch error", err)
	}

	// Clean patch adds cid3 and removes cid2.
	patchRes, err := h.PatchAdminCollectionItems(ctx, col.ID, []AdminCollectionItemRef{{ContentID: cid3}}, []AdminCollectionItemRef{{ContentID: cid2}})
	if err != nil {
		t.Fatalf("patch failed: %v", err)
	}
	if patchRes.ItemCount != 2 || patchRes.Removed != 1 {
		t.Fatalf("patch result = %+v", patchRes)
	}
}
