package overlays_test

import (
	"context"
	"errors"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/overlays"
)

func openOverlayTestPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	pool, err := pgxpool.New(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func seedCollectionOverlayFixture(t *testing.T, pool *pgxpool.Pool, suffix, colSlug, colID, smartColID, mInCol, mOther string) (int, int) {
	t.Helper()
	ctx := context.Background()
	var lib1, lib2 int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders(name, type, enabled) VALUES($1, 'movies', true) RETURNING id`, "ov-c1-"+suffix).Scan(&lib1); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders(name, type, enabled) VALUES($1, 'movies', true) RETURNING id`, "ov-c2-"+suffix).Scan(&lib2); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(ctx, `DELETE FROM custom_overlays WHERE slug = $1`, colSlug)
		_, _ = pool.Exec(ctx, `DELETE FROM library_collections WHERE id = ANY($1)`, []string{colID, smartColID})
		_, _ = pool.Exec(ctx, `DELETE FROM media_items WHERE content_id = ANY($1)`, []string{mInCol, mOther})
		_, _ = pool.Exec(ctx, `DELETE FROM media_folders WHERE id = ANY($1)`, []int{lib1, lib2})
	})
	if _, err := pool.Exec(ctx, `
		INSERT INTO media_items(content_id, type, title, status, genres) VALUES
		($1, 'movie', 'Staff Pick', 'matched', '{}'),
		($2, 'movie', 'Other Movie', 'matched', '{}')
	`, mInCol, mOther); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO media_item_libraries(content_id, media_folder_id) VALUES ($1, $2), ($3, $4)`, mInCol, lib1, mOther, lib2); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO library_collections(id, library_id, slug, title, collection_type) VALUES ($1, $2, $1, 'Staff Picks', 'manual'), ($3, $2, $3, 'Smart', 'smart')`, colID, lib1, smartColID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO library_collection_items(collection_id, media_item_id, position, source_rank) VALUES ($1, $2, 0, 7)`, colID, mInCol); err != nil {
		t.Fatal(err)
	}
	return lib1, lib2
}

func TestCustomOverlayCollectionSourceDB(t *testing.T) {
	pool := openOverlayTestPool(t)
	ctx := context.Background()
	suffix := strconv.FormatInt(time.Now().UnixNano(), 10)
	colSlug := "col-" + suffix[len(suffix)-8:]
	colID, smartColID := "ov-col-"+suffix, "ov-smart-"+suffix
	mInCol, mOther := "ov-cin-"+suffix, "ov-cout-"+suffix
	lib1, lib2 := seedCollectionOverlayFixture(t, pool, suffix, colSlug, colID, smartColID, mInCol, mOther)

	store := overlays.NewCustomStore(pool, catalog.NewOverlayRefResolver(pool))
	if _, err := store.Create(ctx, overlays.CustomOverlayInput{
		Slug: colSlug, Name: "Bad Smart", Label: "Smart", Source: overlays.SourceCollection, CollectionID: &smartColID,
	}); !errors.Is(err, overlays.ErrCollectionSmartUnsupported) {
		t.Fatalf("smart collection overlay: got %v, want ErrCollectionSmartUnsupported", err)
	}
	if _, err := store.Create(ctx, overlays.CustomOverlayInput{
		Slug: colSlug, Name: "Staff Picks", Label: "Pick", Source: overlays.SourceCollection,
		CollectionID: &colID, LabelMode: overlays.LabelModeRank, DefaultEnabled: true, DefaultPosition: "bottom-left",
	}); err != nil {
		t.Fatalf("create collection overlay: %v", err)
	}

	// Badges go to titles, so an episode member is left out of the count.
	series, episode := "ov-show-"+suffix, "ov-show-e1-"+suffix
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = $1`, series)
	})
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO media_items(content_id, type, title) VALUES ($1, 'series', 'Show')`, []any{series}},
		{`INSERT INTO episodes(content_id, series_id, season_number, episode_number, title) VALUES ($1, $2, 1, 1, 'One')`, []any{episode, series}},
		{`INSERT INTO library_collection_items(collection_id, episode_id, position, source_rank) VALUES ($1, $2, 1, 8)`, []any{colID, episode}},
	} {
		if _, err := pool.Exec(ctx, q.sql, q.args...); err != nil {
			t.Fatal(err)
		}
	}
	if counted, err := store.GetBySlug(ctx, colSlug); err != nil || counted.ItemCount != 1 {
		t.Fatalf("overlay item count = %+v err=%v, want the title alone", counted, err)
	}

	// Members read live, ranked by the collection's source rank; a viewer
	// whose libraries exclude the collection's placement gets no badge.
	all, err := store.ListBadgesForItems(ctx, []string{mInCol, mOther}, overlays.AccessScope{})
	if err != nil || len(all[mInCol]) != 1 || all[mInCol][0].Rank == nil || *all[mInCol][0].Rank != 7 || len(all[mOther]) != 0 {
		t.Fatalf("unrestricted badges = %+v err=%v", all, err)
	}
	if lib1Badges, err := store.ListBadgesForItems(ctx, []string{mInCol}, overlays.AccessScope{NarrowsCatalog: true, HasAllowedLibraries: true, AllowedLibraryIDs: []int{lib1}}); err != nil || len(lib1Badges[mInCol]) != 1 {
		t.Fatalf("lib1-only viewer badges = %+v err=%v", lib1Badges, err)
	}
	if lib2Badges, err := store.ListBadgesForItems(ctx, []string{mInCol}, overlays.AccessScope{NarrowsCatalog: true, HasAllowedLibraries: true, AllowedLibraryIDs: []int{lib2}}); err != nil || len(lib2Badges[mInCol]) != 0 {
		t.Fatalf("lib2-only viewer badges = %+v err=%v", lib2Badges, err)
	}

	// Deleting a backing collection preserves the overlay definition with an actionable notice
	// and advances its revision so stale editor ETags receive 412.
	beforeOrphan, err := store.GetBySlug(ctx, colSlug)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `DELETE FROM library_collections WHERE id = $1`, colID); err != nil {
		t.Fatal(err)
	}
	orphaned, err := store.GetBySlug(ctx, colSlug)
	if err != nil || orphaned.CollectionID != nil || orphaned.LastError == "" || orphaned.LastErrorCode != overlays.LastErrorCollectionDeleted || orphaned.Revision <= beforeOrphan.Revision {
		t.Fatalf("expected preserved overlay with deleted-collection error and bumped revision, got %+v (before rev=%d) err=%v", orphaned, beforeOrphan.Revision, err)
	}
}
