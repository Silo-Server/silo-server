package handlers

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
)

type collectionBatchFixture struct {
	pool                  *pgxpool.Pool
	libID                 int
	id                    string
	first, second, third  string
	imdb, duplicate, tmdb string
}

func seedCollectionBatch(t *testing.T) collectionBatchFixture {
	t.Helper()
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

	return collectionBatchFixture{pool: pool, libID: libID, id: col.ID, first: cid1, second: cid2, third: cid3, imdb: imdb1, duplicate: imdbDup, tmdb: tmdb1}
}

func TestAdminCollectionBatchServiceValidationAndSyncDB(t *testing.T) {
	f := seedCollectionBatch(t)
	ctx := t.Context()
	repo := catalog.NewLibraryCollectionRepository(f.pool)
	h := &LibraryCollectionHandler{repo: repo, itemRepo: catalog.NewItemRepository(f.pool)}
	var batchErr *AdminCollectionBatchError
	for _, tc := range []struct {
		code string
		refs []AdminCollectionItemRef
	}{
		{"invalid", []AdminCollectionItemRef{{ImdbID: "tt0000000"}}},
		{"duplicate", []AdminCollectionItemRef{{ImdbID: f.imdb}, {TmdbID: f.tmdb, MediaType: "movie"}}},
		{"ambiguous", []AdminCollectionItemRef{{ImdbID: f.duplicate}}},
	} {
		_, err := h.ReplaceAdminCollectionItems(WithAdminCollectionExpectedRevision(ctx, -1), f.id, tc.refs)
		if !errors.As(err, &batchErr) || batchErr.Code != tc.code {
			t.Fatalf("expected %s, got %v", tc.code, err)
		}
	}

	// Order-preserving replace with tolerated missing ref.
	res, err := h.ReplaceAdminCollectionItems(WithAdminCollectionExpectedRevision(ctx, -1), f.id, []AdminCollectionItemRef{
		{ContentID: f.second},
		{ImdbID: "tt0000000"},
		{TmdbID: f.tmdb, MediaType: "movie"},
	})
	if err != nil {
		t.Fatalf("replace failed: %v", err)
	}
	if res.ItemCount != 2 || res.Matched != 2 || res.Unmatched != 1 || len(res.UnmatchedSample) != 1 {
		t.Fatalf("replace result = %+v", res)
	}
	items, err := repo.ListItems(ctx, f.id)
	if err != nil {
		t.Fatalf("list items: %v", err)
	}
	if len(items) != 2 || items[0].MediaItemID != f.second || items[1].MediaItemID != f.first {
		t.Fatalf("order = %+v, want [%s, %s]", items, f.second, f.first)
	}

	// Overlap between add (by imdb) and remove (by content_id) must fail before writes.
	_, err = h.PatchAdminCollectionItems(ctx, f.id, []AdminCollectionItemRef{{ImdbID: f.imdb}}, []AdminCollectionItemRef{{ImdbID: "tt0000000"}, {ContentID: f.first}})
	if !errors.As(err, &batchErr) || batchErr.Code != "conflict" || batchErr.Location != "body.remove[1]" {
		t.Errorf("overlap err = %v, want conflict on second removal", err)
	}

	// Remove a stale membership by ID after the title leaves the library.
	if _, err := f.pool.Exec(ctx, `DELETE FROM media_item_libraries WHERE content_id=$1`, f.second); err != nil {
		t.Fatal(err)
	}
	patchRes, err := h.PatchAdminCollectionItems(ctx, f.id, []AdminCollectionItemRef{{ContentID: f.third}}, []AdminCollectionItemRef{{ContentID: f.second}})
	if err != nil {
		t.Fatalf("patch failed: %v", err)
	}
	if patchRes.ItemCount != 2 || patchRes.Removed != 1 {
		t.Fatalf("patch result = %+v", patchRes)
	}

	t.Run("wildcard still rejects an ID made ambiguous by a library edit", func(t *testing.T) {
		var other int
		if err := f.pool.QueryRow(ctx, "INSERT INTO media_folders (type,name) VALUES ('movies',$1) RETURNING id", f.second).Scan(&other); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = f.pool.Exec(context.Background(), "DELETE FROM media_folders WHERE id=$1", other) })
		// The removed title now belongs to another library. Adding that
		// library gives the third title a second match for its IMDb ID.
		if _, err := f.pool.Exec(ctx, "INSERT INTO media_item_libraries (content_id,media_folder_id) VALUES ($1,$2)", f.second, other); err != nil {
			t.Fatal(err)
		}
		traced := interleavedBatchPool(t, f.pool, func() {
			if err := repo.Update(ctx, catalog.UpdateLibraryCollectionInput{ID: f.id, LibraryIDs: &[]int{f.libID, other}}); err != nil {
				t.Fatal(err)
			}
		})
		writer := &LibraryCollectionHandler{repo: catalog.NewLibraryCollectionRepository(traced), itemRepo: catalog.NewItemRepository(traced)}
		_, err := writer.ReplaceAdminCollectionItems(WithAdminCollectionExpectedRevision(ctx, -1), f.id, []AdminCollectionItemRef{{ImdbID: f.duplicate}})
		if !errors.As(err, &batchErr) || batchErr.Code != "ambiguous" || batchErr.Location != "body.items[0]" {
			t.Errorf("expected indexed ambiguity, got %v", err)
		}
		items, err := repo.ListItems(ctx, f.id)
		if err != nil || len(items) != 2 || items[0].MediaItemID != f.first || items[1].MediaItemID != f.third {
			t.Fatalf("expected original members in order after refusal, got %d items, err=%v", len(items), err)
		}
	})
}
