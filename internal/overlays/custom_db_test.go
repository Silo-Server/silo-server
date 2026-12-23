package overlays_test

import (
	"context"
	"errors"
	"os"
	"strconv"
	"strings"
	"sync"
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

func seedOverlayTitles(t *testing.T, pool *pgxpool.Pool, libID int, rows []struct{ id, kind, title, imdb, tmdb string }) {
	t.Helper()
	ctx := context.Background()
	for _, row := range rows {
		if _, err := pool.Exec(ctx, `INSERT INTO media_items(content_id, type, title, status, genres, imdb_id, tmdb_id) VALUES($1, $2, $3, 'matched', '{}', $4, $5)`,
			row.id, row.kind, row.title, row.imdb, row.tmdb); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO media_item_libraries(content_id, media_folder_id) VALUES($1, $2)`, row.id, libID); err != nil {
			t.Fatal(err)
		}
	}
}

func TestCustomOverlayCRUDAndItemsSyncDB(t *testing.T) {
	pool := openOverlayTestPool(t)
	ctx := context.Background()
	suffix := strconv.FormatInt(time.Now().UnixNano(), 10)
	slug := "sync-" + suffix[len(suffix)-8:]
	m1, m2, mDupA, mDupB := "ov-m1-"+suffix, "ov-m2-"+suffix, "ov-dupa-"+suffix, "ov-dupb-"+suffix
	imdb1, tmdb2, tmdbDup := "tt9"+suffix[len(suffix)-7:], "7"+suffix[len(suffix)-7:], "8"+suffix[len(suffix)-7:]
	var libID int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders(name, type, enabled) VALUES($1, 'movies', true) RETURNING id`, "ov-lib-"+suffix).Scan(&libID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(ctx, `DELETE FROM custom_overlays WHERE slug = $1`, slug)
		_, _ = pool.Exec(ctx, `DELETE FROM media_items WHERE content_id = ANY($1)`, []string{m1, m2, mDupA, mDupB})
		_, _ = pool.Exec(ctx, `DELETE FROM media_folders WHERE id = $1`, libID)
	})
	seedOverlayTitles(t, pool, libID, []struct{ id, kind, title, imdb, tmdb string }{
		{m1, "movie", "Movie One", imdb1, ""},
		{m2, "movie", "Movie Two", "", tmdb2 + "-legacy-slug"},
		{mDupA, "movie", "Dup Movie A", "", tmdbDup},
		{mDupB, "movie", "Dup Movie B", "", tmdbDup},
	})

	store := overlays.NewCustomStore(pool, catalog.NewOverlayRefResolver(pool))
	created, err := store.Create(ctx, overlays.CustomOverlayInput{
		Slug: slug, Name: "Kometa Top", Label: "Top", Source: overlays.SourceItems,
		LabelMode: overlays.LabelModeRank, DefaultEnabled: true, DefaultPosition: "top-left", ManagedBy: "kometa",
	})
	if err != nil || created.Revision != 1 {
		t.Fatalf("Create: got %+v err=%v", created, err)
	}
	rename := func(name string) func(overlays.CustomOverlay) (overlays.CustomOverlayInput, error) {
		return func(cur overlays.CustomOverlay) (overlays.CustomOverlayInput, error) {
			in := cur.CustomOverlayInput
			in.Name = name
			return in, nil
		}
	}
	if _, err := store.UpdateBySlug(ctx, slug, overlays.WritePrecondition{Mode: overlays.PreconditionMatch, ExpectedID: created.ID, ExpectedRevision: 999}, rename("Bad")); !errors.Is(err, overlays.ErrCustomOverlayRevisionMismatch) {
		t.Fatalf("stale update: got %v, want ErrCustomOverlayRevisionMismatch", err)
	}
	if _, _, err := store.UpsertBySlug(ctx, slug, overlays.CustomOverlayInput{
		Slug: slug, Name: "Dup", Label: "Top", Source: overlays.SourceItems,
	}, overlays.WritePrecondition{Mode: overlays.PreconditionMustNotExist}); !errors.Is(err, overlays.ErrCustomOverlayRevisionMismatch) {
		t.Fatalf("create-only PUT on existing slug: got %v, want ErrCustomOverlayRevisionMismatch", err)
	}
	updated, err := store.UpdateBySlug(ctx, slug, overlays.WritePrecondition{Mode: overlays.PreconditionMatch, ExpectedID: created.ID, ExpectedRevision: created.Revision}, rename("Kometa Top 250"))
	if err != nil || updated.Revision != 2 || updated.Name != "Kometa Top 250" {
		t.Fatalf("UpdateBySlug: got %+v err=%v", updated, err)
	}
	// Semantic no-op PUT does not advance revision.
	noop, isCreated, err := store.UpsertBySlug(ctx, slug, overlays.CustomOverlayInput{
		Slug: slug, Name: "Kometa Top 250", Label: "Top", Source: overlays.SourceItems,
		LabelMode: overlays.LabelModeRank, DefaultEnabled: true, DefaultPosition: "top-left", ManagedBy: "kometa",
	}, overlays.WritePrecondition{Mode: overlays.PreconditionNone})
	if err != nil || isCreated || noop.Revision != updated.Revision {
		t.Fatalf("no-op PUT: got rev=%d created=%v err=%v, want rev=%d", noop.Revision, isCreated, err, updated.Revision)
	}

	assertItemsReplaceAndPatch(t, pool, store, created.ID, slug, suffix, m1, m2, imdb1, tmdbDup, tmdb2)
	assertConcurrentMediaDeleteDuringItemSync(t, pool, store, libID, slug, suffix)
}

func assertConcurrentMediaDeleteDuringItemSync(t *testing.T, pool *pgxpool.Pool, store *overlays.CustomStore, libID int, slug, suffix string) {
	t.Helper()
	ctx := context.Background()
	const total = 40
	raceIDs := make([]string, total)
	for i := range total {
		raceIDs[i] = "ov-race-" + suffix + "-" + strconv.Itoa(i)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(ctx, `DELETE FROM media_items WHERE content_id = ANY($1)`, raceIDs)
	})
	if _, err := pool.Exec(ctx, `
		INSERT INTO media_items(content_id, type, title, status, genres)
		SELECT id, 'movie', id, 'matched', '{}' FROM unnest($1::text[]) AS id
	`, raceIDs); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO media_item_libraries(content_id, media_folder_id)
		SELECT id, $2 FROM unnest($1::text[]) AS id
	`, raceIDs, libID); err != nil {
		t.Fatal(err)
	}

	assignments := make([]overlays.ItemAssignment, total)
	for i, id := range raceIDs {
		r := i + 1
		assignments[i] = overlays.ItemAssignment{Ref: overlays.ItemRef{ContentID: id}, Rank: &r}
	}

	errCh := make(chan error, 3)
	var wg sync.WaitGroup
	wg.Add(3)
	go func() {
		defer wg.Done()
		for range 8 {
			if _, err := store.ReplaceItems(ctx, slug, assignments); err != nil {
				errCh <- err
				return
			}
		}
	}()
	go func() {
		defer wg.Done()
		for i := range 8 {
			start := (i * 4) % (total - 4)
			if _, err := store.PatchItems(ctx, slug, assignments[start:start+4], nil); err != nil {
				errCh <- err
				return
			}
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < total; i += 4 {
			if _, err := pool.Exec(ctx, `DELETE FROM media_items WHERE content_id = ANY($1)`, raceIDs[i:i+2]); err != nil {
				errCh <- err
				return
			}
		}
	}()
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent item sync vs media_items delete failed: %v", err)
	}
}

func assertItemsReplaceAndPatch(t *testing.T, pool *pgxpool.Pool, store *overlays.CustomStore, overlayID int64, slug, suffix, m1, m2, imdb1, tmdbDup, tmdb2 string) {
	t.Helper()
	ctx := context.Background()
	r1, r2 := 1, 2
	val := "Winner"
	res, err := store.ReplaceItems(ctx, slug, []overlays.ItemAssignment{
		{Ref: overlays.ItemRef{ImdbID: strings.ToUpper(imdb1)}, Rank: &r1, Value: &val},
		{Ref: overlays.ItemRef{TmdbID: tmdb2, MediaType: "movie"}, Rank: &r2},
		{Ref: overlays.ItemRef{TmdbID: tmdbDup + "-dup-slug", MediaType: "movie"}},
		{Ref: overlays.ItemRef{ContentID: "does-not-exist-" + suffix}},
	})
	if err != nil || res.Matched != 2 || res.ItemCount != 2 || res.Unmatched != 2 {
		t.Fatalf("ReplaceItems = %+v err=%v", res, err)
	}
	if len(res.UnmatchedSample) != 2 || res.UnmatchedSample[0].Reason != "ambiguous" || res.UnmatchedSample[1].Reason != "not_found" {
		t.Fatalf("UnmatchedSample = %+v, want [ambiguous, not_found]", res.UnmatchedSample)
	}

	// Diff-only repeat write leaves tuples untouched (xmin unchanged).
	var xminBefore, xminAfter uint32
	if err := pool.QueryRow(ctx, `SELECT xmin::text::bigint FROM custom_overlay_items WHERE overlay_id = $1 AND content_id = $2`, overlayID, m1).Scan(&xminBefore); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ReplaceItems(ctx, slug, []overlays.ItemAssignment{
		{Ref: overlays.ItemRef{ImdbID: imdb1}, Rank: &r1, Value: &val},
		{Ref: overlays.ItemRef{ContentID: m2}, Rank: &r2},
	}); err != nil {
		t.Fatalf("repeat ReplaceItems: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT xmin::text::bigint FROM custom_overlay_items WHERE overlay_id = $1 AND content_id = $2`, overlayID, m1).Scan(&xminAfter); err != nil {
		t.Fatal(err)
	}
	if xminBefore != xminAfter {
		t.Fatalf("unchanged ReplaceItems rewrote row: xmin %d -> %d", xminBefore, xminAfter)
	}

	patchRes, err := store.PatchItems(ctx, slug,
		[]overlays.ItemAssignment{{Ref: overlays.ItemRef{ContentID: m1}, Rank: &r2}},
		[]overlays.ItemRef{{ContentID: m2}},
	)
	if err != nil || patchRes.ItemCount != 1 || patchRes.Removed != 1 {
		t.Fatalf("PatchItems = %+v err=%v", patchRes, err)
	}
	badges, err := store.ListBadgesForItems(ctx, []string{m1, m2}, overlays.AccessScope{})
	if err != nil || len(badges[m1]) != 1 || badges[m1][0].Rank == nil || *badges[m1][0].Rank != 2 || len(badges[m2]) != 0 {
		t.Fatalf("unexpected badges: %+v err=%v", badges, err)
	}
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

func TestCustomOverlayBadgeLookupUsesCompositeIndexDB(t *testing.T) {
	pool := openOverlayTestPool(t)
	ctx := context.Background()
	suffix := strconv.FormatInt(time.Now().UnixNano(), 10)
	slug := "idx-" + suffix[len(suffix)-8:]

	var overlayID int64
	if err := pool.QueryRow(ctx, `
		INSERT INTO custom_overlays (slug, name, label, source, label_mode)
		VALUES ($1, 'Index Pin', 'Pin', 'items', 'static')
		RETURNING id
	`, slug).Scan(&overlayID); err != nil {
		t.Fatal(err)
	}
	const seeded = 300
	contentIDs := make([]string, seeded)
	for i := range seeded {
		contentIDs[i] = "ov-idx-" + suffix + "-" + strconv.Itoa(i)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(ctx, `DELETE FROM custom_overlays WHERE id = $1`, overlayID)
		_, _ = pool.Exec(ctx, `DELETE FROM media_items WHERE content_id = ANY($1)`, contentIDs)
	})
	if _, err := pool.Exec(ctx, `
		INSERT INTO media_items(content_id, type, title, status, genres)
		SELECT id, 'movie', id, 'matched', '{}' FROM unnest($1::text[]) AS id
	`, contentIDs); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO custom_overlay_items(content_id, overlay_id)
		SELECT id, $1 FROM unnest($2::text[]) AS id
	`, overlayID, contentIDs); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `ANALYZE custom_overlay_items`); err != nil {
		t.Fatal(err)
	}

	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SET LOCAL enable_seqscan = off`); err != nil {
		t.Fatal(err)
	}

	query, args := overlays.BuildCardBadgesSQLForTest(contentIDs[:5], []int64{overlayID}, nil, overlays.AccessScope{NarrowsCatalog: true})
	var planLines []string
	rows, err := tx.Query(ctx, "EXPLAIN (COSTS OFF)\n"+query, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatal(err)
		}
		planLines = append(planLines, line)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	plan := strings.Join(planLines, "\n")
	usesComposite := strings.Contains(plan, "idx_custom_overlay_items_overlay_content") || strings.Contains(plan, "custom_overlay_items_pkey")
	if !usesComposite || strings.Contains(plan, "Seq Scan on custom_overlay_items") {
		t.Fatalf("expected composite index scan on custom_overlay_items in production badge SQL, got plan:\n%s", plan)
	}
}
