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

// A synced list converted to manual keeps its episodes and seasons through the
// manual edits: a replacement that lists them only reorders them, and one that
// was removed can be put back.
func TestAdminCollectionManualEditsKeepEpisodeAndSeasonMembersDB(t *testing.T) {
	f := seedCollectionBatch(t)
	ctx := t.Context()
	series := f.first + "-show"
	season, episode := series+"-s1", series+"-s1e1"
	newSeason, missingEpisode := series+"-s2", series+"-s2e1"
	t.Cleanup(func() {
		_, _ = f.pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = $1`, series)
	})
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO media_items (content_id, type, title) VALUES ($1, 'series', 'Show')`, []any{series}},
		{`INSERT INTO seasons (content_id, series_id, season_number) VALUES ($1, $3, 1), ($2, $3, 2)`, []any{season, newSeason, series}},
		{`INSERT INTO episodes (content_id, series_id, season_id, season_number, episode_number, title) VALUES ($1, $5, $2, 1, 1, 'One'), ($3, $5, $4, 2, 1, 'No file')`, []any{episode, season, missingEpisode, newSeason, series}},
		{`INSERT INTO episode_libraries (episode_id, media_folder_id) VALUES ($1, $2)`, []any{episode, f.libID}},
	} {
		if _, err := f.pool.Exec(ctx, q.sql, q.args...); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	repo := catalog.NewLibraryCollectionRepository(f.pool)
	h := &LibraryCollectionHandler{repo: repo, itemRepo: catalog.NewItemRepository(f.pool)}
	seed := func(t *testing.T) {
		t.Helper()
		if err := repo.ReplaceItems(ctx, f.id, []catalog.LibraryCollectionItemInput{
			{MediaItemID: episode, Kind: catalog.CollectionMemberEpisode},
			{MediaItemID: season, Kind: catalog.CollectionMemberSeason},
			{MediaItemID: f.first},
			{MediaItemID: f.second},
		}); err != nil {
			t.Fatal(err)
		}
	}
	assertMembers := func(t *testing.T, want ...string) {
		t.Helper()
		items, err := repo.ListItems(ctx, f.id)
		if err != nil {
			t.Fatal(err)
		}
		kinds := map[string]string{episode: catalog.CollectionMemberEpisode, season: catalog.CollectionMemberSeason}
		got := make([]string, 0, len(items))
		for _, item := range items {
			got = append(got, item.MediaItemID)
			if item.Kind != kinds[item.MediaItemID] {
				t.Errorf("%s has kind %q, want %q", item.MediaItemID, item.Kind, kinds[item.MediaItemID])
			}
		}
		if !slices.Equal(got, want) {
			t.Errorf("members = %v, want %v", got, want)
		}
	}
	replace := func(ids ...string) (AdminCollectionItemsSyncResult, error) {
		refs := make([]AdminCollectionItemRef, 0, len(ids))
		for _, id := range ids {
			refs = append(refs, AdminCollectionItemRef{ContentID: id})
		}
		return h.ReplaceAdminCollectionItems(WithAdminCollectionExpectedRevision(ctx, -1), f.id, refs)
	}

	t.Run("replacement reorders listed members and removes the rest", func(t *testing.T) {
		seed(t)
		res, err := replace(f.first, season, newSeason, episode)
		if err != nil || res.ItemCount != 3 || res.Matched != 3 || res.Removed != 1 || res.Unmatched != 1 {
			t.Errorf("replace = %+v err=%v, want 3 kept, 1 removed and the new season unmatched", res, err)
		}
		assertMembers(t, f.first, season, episode)
	})
	t.Run("replacement of episode members alone", func(t *testing.T) {
		seed(t)
		res, err := replace(episode)
		if err != nil || res.ItemCount != 1 || res.Matched != 1 || res.Removed != 3 {
			t.Errorf("replace = %+v err=%v, want the episode alone", res, err)
		}
		assertMembers(t, episode)
	})
	t.Run("removed members can be put back", func(t *testing.T) {
		seed(t)
		for position, id := range []string{episode, season} {
			if err := h.RemoveAdminCollectionItem(ctx, f.id, id); err != nil {
				t.Fatal(err)
			}
			if err := h.AddAdminCollectionItem(ctx, f.id, id, position); err != nil {
				t.Errorf("putting back %s: %v", id, err)
			}
		}
		assertMembers(t, episode, season, f.first, f.second)
		// Without a file in the collection's libraries they are refused, as a
		// sync leaves them out.
		for _, id := range []string{newSeason, missingEpisode} {
			if err := h.AddAdminCollectionItem(ctx, f.id, id, 0); !errors.Is(err, catalog.ErrLibraryCollectionItemNotFound) {
				t.Errorf("adding %s without a file: err = %v, want not found", id, err)
			}
		}
	})
}
