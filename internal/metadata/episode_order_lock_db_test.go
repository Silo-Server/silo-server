package metadata

import (
	"context"
	"fmt"
	"testing"
	"time"
)

// Regression for #7274: markDefaultListedEpisodes must not broadly pre-lock
// unrelated episode_catalog_entries before reconcileDefaultOrderListing calls
// RefreshSeriesAirDates. When unlisting a fileless episode (S01E02) while a
// concurrent series update (UPDATE media_items SET year = ...) fires
// trg_episode_catalog_entries_series to update S01E03's catalog entry, broad
// entry pre-locking caused a 40P01 deadlock between S01E03's entry and the
// parent media_items row.
func TestDefaultOrderListingNoDeadlockWithSeriesUpdateDB(t *testing.T) {
	pool := chainBuiltinTestPool(t)
	ctx := t.Context()

	series, _, nonce := insertRenumberTestSeries(t, pool, 679_000_000, "Default Listing Year Lock Show")
	var folder int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('series', $1, true) RETURNING id`,
		fmt.Sprintf("default-listing-year-lock-%d", nonce)).Scan(&folder); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id = $1`, folder); err != nil {
			t.Errorf("cleanup folder %d: %v", folder, err)
		}
	})
	if _, err := pool.Exec(ctx, `INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, series, folder); err != nil {
		t.Fatal(err)
	}

	ep1 := series + "-s1e1"
	ep2 := series + "-s1e2-fileless"
	ep3 := series + "-s1e3-has-file"
	for _, stmt := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO episodes (content_id, series_id, season_number, episode_number, title, air_date, metadata_source)
		  VALUES ($1, $4, 1, 1, 'Ep 1', '2024-01-01', 'provider'),
		         ($2, $4, 1, 2, 'Ep 2 Fileless', '2024-01-08', 'provider'),
		         ($3, $4, 1, 3, 'Ep 3 Has File', '2024-01-15', 'provider')`, []any{ep1, ep2, ep3, series}},
		{`INSERT INTO episode_libraries (episode_id, media_folder_id, first_seen_at)
		  VALUES ($1, $3, NOW()), ($2, $3, NOW())`, []any{ep1, ep3, folder}},
		{`INSERT INTO media_files (content_id, episode_id, media_folder_id, file_path, resolution, bitrate)
		  VALUES ($1, $2, $4, $5, '1080p', 4000),
		         ($1, $3, $4, $6, '1080p', 4000)`,
			[]any{series, ep1, ep3, folder, "/" + series + "/S01E01.mkv", "/" + series + "/S01E03.mkv"}},
	} {
		if _, err := pool.Exec(ctx, stmt.sql, stmt.args...); err != nil {
			t.Fatal(err)
		}
	}

	// Gate reconcileDefaultOrderListing right after markDefaultListedEpisodes
	// unlists fileless ep2 and before RefreshSeriesAirDates locks media_items.
	lockKey := int64(727499000) + int64(folder)
	suffix := fmt.Sprintf("%d_%d", folder, time.Now().UnixNano()%1000000000)
	gateFn := "test_7274_default_list_gate_" + suffix
	gateTrig := "trg_test_7274_default_list_gate_" + suffix
	t.Cleanup(func() {
		bg := context.Background()
		_, _ = pool.Exec(bg, fmt.Sprintf(`DROP TRIGGER IF EXISTS %s ON public.episodes`, gateTrig))
		_, _ = pool.Exec(bg, fmt.Sprintf(`DROP FUNCTION IF EXISTS public.%s()`, gateFn))
	})
	if _, err := pool.Exec(ctx, fmt.Sprintf(`
		CREATE FUNCTION public.%s() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			PERFORM pg_advisory_xact_lock(%d);
			RETURN NEW;
		END;
		$$`, gateFn, lockKey)); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, fmt.Sprintf(`
		CREATE TRIGGER %s
		AFTER UPDATE ON public.episodes
		FOR EACH ROW
		WHEN (NEW.content_id = '%s' AND NEW.unlisted)
		EXECUTE FUNCTION public.%s()`, gateTrig, ep2, gateFn)); err != nil {
		t.Fatal(err)
	}

	gateTx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = gateTx.Rollback(context.Background()) }()
	var gatePID int
	if err := gateTx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&gatePID); err != nil {
		t.Fatal(err)
	}
	if _, err := gateTx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, lockKey); err != nil {
		t.Fatal(err)
	}

	svc := &MetadataService{dbPool: pool}
	listDone := make(chan error, 1)
	go func() {
		listing := defaultOrderListing{
			listed: []EpisodeResult{
				{SeasonNumber: 1, EpisodeNumber: 1},
				{SeasonNumber: 1, EpisodeNumber: 3},
			},
			loadedSeasons: []int32{1},
			shownSeasons:  []int32{1},
		}
		listDone <- svc.reconcileDefaultOrderListing(ctx, series, listing, false)
	}()
	_ = waitAnyPIDBlockedBy(t, ctx, pool, gatePID, "reconcileDefaultOrderListing gate", listDone)

	// Update series year in an open transaction: triggers
	// trg_episode_catalog_entries_series on ep1 and ep3. Without broad entry
	// pre-locks this completes immediately; with broad entry pre-locks it
	// blocks on ep3's entry and deadlocks 40P01 once gateTx releases.
	yearTx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = yearTx.Rollback(context.Background()) }()
	var yearPID int
	if err := yearTx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&yearPID); err != nil {
		t.Fatal(err)
	}
	if _, err := yearTx.Exec(ctx, `UPDATE media_items SET year = 2026 WHERE content_id = $1`, series); err != nil {
		t.Fatalf("series year update blocked or failed (possible 40P01): %v", err)
	}

	// Release the listing gate so RefreshSeriesAirDates waits cleanly on
	// yearTx's media_items lock, then commit yearTx.
	if err := gateTx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	_ = waitAnyPIDBlockedBy(t, ctx, pool, yearPID, "RefreshSeriesAirDates on series row", listDone)

	if err := yearTx.Commit(ctx); err != nil {
		t.Fatalf("commit yearTx: %v", err)
	}
	if err := <-listDone; err != nil {
		t.Fatalf("reconcileDefaultOrderListing failed (possible 40P01): %v", err)
	}

	var unlisted bool
	var year int
	if err := pool.QueryRow(ctx, `SELECT unlisted FROM episodes WHERE content_id = $1`, ep2).Scan(&unlisted); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT year FROM media_items WHERE content_id = $1`, series).Scan(&year); err != nil {
		t.Fatal(err)
	}
	if !unlisted || year != 2026 {
		t.Fatalf("post-commit state: ep2 unlisted=%v, series year=%d; want true, 2026", unlisted, year)
	}
}

// Regression for #7274: show correction locks the parent series media_items row
// FOR UPDATE and then deletes fileless episodes in clearPreviousShowChildren.
// renumberSeriesEpisodes, storeEpisodeFileNumbers(..., true), and
// applyEpisodeRenumber must lock media_items before episodes (never episodes
// before media_items) so concurrent show corrections never deadlock 40P01.
func TestEpisodeOrderNoDeadlockWithShowCorrectionDB(t *testing.T) {
	pool := chainBuiltinTestPool(t)
	ctx := t.Context()

	runSubcase := func(name string, seedOffset int64, writer func(svc *MetadataService, orderCtx context.Context, series, ep1, ep2 string) error) {
		t.Helper()
		series, _, nonce := insertRenumberTestSeries(t, pool, seedOffset, "Show Correction Lock "+name)
		folder := insertTestFolder(t, pool, "series")
		if _, err := pool.Exec(ctx, `INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, series, folder); err != nil {
			t.Fatal(err)
		}
		ep1 := series + "-s1e1-linked"
		ep2 := series + "-s1e2-fileless"
		for _, stmt := range []struct {
			sql  string
			args []any
		}{
			{`INSERT INTO episodes (content_id, series_id, season_number, episode_number, title, metadata_source)
			  VALUES ($1, $3, 1, 1, 'Linked Ep', 'provider'),
			         ($2, $3, 1, 2, 'Fileless Ep', 'provider')`, []any{ep1, ep2, series}},
			{`INSERT INTO episode_libraries (episode_id, media_folder_id, first_seen_at)
			  VALUES ($1, $2, NOW())`, []any{ep1, folder}},
			{`INSERT INTO media_files (content_id, episode_id, media_folder_id, file_path, resolution, bitrate)
			  VALUES ($1, $2, $3, $4, '1080p', 4000)`, []any{series, ep1, folder, fmt.Sprintf("/tv/corr-%d/S01E01.mkv", nonce)}},
		} {
			if _, err := pool.Exec(ctx, stmt.sql, stmt.args...); err != nil {
				t.Fatal(err)
			}
		}

		// Start a show-correction transaction holding media_items FOR UPDATE
		// before clearPreviousShowChildren deletes fileless episodes.
		corrTx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatalf("%s: begin corrTx: %v", name, err)
		}
		defer func() { _ = corrTx.Rollback(context.Background()) }()
		var corrPID int
		if err := corrTx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&corrPID); err != nil {
			t.Fatalf("%s: corrTx pid: %v", name, err)
		}
		if _, err := corrTx.Exec(ctx, `SELECT 1 FROM media_items WHERE content_id = $1 FOR UPDATE`, series); err != nil {
			t.Fatalf("%s: lock series in corrTx: %v", name, err)
		}

		svc := &MetadataService{dbPool: pool}
		orderCtx := withEpisodeStructure(ctx, episodeStructure{provider: "tvdb", fileNumbers: true})
		writerDone := make(chan error, 1)
		go func() {
			writerDone <- writer(svc, orderCtx, series, ep1, ep2)
		}()
		_ = waitAnyPIDBlockedBy(t, ctx, pool, corrPID, name+" blocked on parent media_items", writerDone)

		// Now delete fileless episodes while writer is waiting on media_items.
		// If writer locked episodes before media_items, this deadlocks 40P01.
		if err := clearPreviousShowChildren(ctx, corrTx, series); err != nil {
			t.Fatalf("%s: clearPreviousShowChildren failed (possible 40P01): %v", name, err)
		}
		if err := corrTx.Commit(ctx); err != nil {
			t.Fatalf("%s: commit corrTx: %v", name, err)
		}
		if err := <-writerDone; err != nil {
			t.Fatalf("%s: writer failed (possible 40P01): %v", name, err)
		}

		var ep2Exists bool
		if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM episodes WHERE content_id = $1)`, ep2).Scan(&ep2Exists); err != nil {
			t.Fatal(err)
		}
		if ep2Exists {
			t.Fatalf("%s: fileless ep2 still exists after clearPreviousShowChildren", name)
		}
	}

	targets := []EpisodeResult{
		{SeasonNumber: 1, EpisodeNumber: 1, FileNumbered: true, FileSeasonNumber: 1, FileEpisodeNumber: 1},
		{SeasonNumber: 1, EpisodeNumber: 2, FileNumbered: true, FileSeasonNumber: 1, FileEpisodeNumber: 2},
	}

	runSubcase("renumberSeriesEpisodes", 680_000_000, func(svc *MetadataService, orderCtx context.Context, series, _, _ string) error {
		return svc.renumberSeriesEpisodes(orderCtx, series, []SeasonResult{{SeasonNumber: 1}}, targets, "tvdb")
	})

	runSubcase("storeEpisodeFileNumbers(relink=true)", 681_000_000, func(svc *MetadataService, orderCtx context.Context, series, _, _ string) error {
		return svc.storeEpisodeFileNumbers(orderCtx, series, targets, true)
	})

	runSubcase("applyEpisodeRenumber", 682_000_000, func(_ *MetadataService, _ context.Context, series, ep1, ep2 string) error {
		tx, err := pool.Begin(ctx)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback(context.Background()) }()
		moves := []episodeMove{
			{ContentID: ep1, FromSeason: 1, FromEpisode: 1, ToSeason: 1, ToEpisode: 3},
			{ContentID: ep2, FromSeason: 1, FromEpisode: 2, ToSeason: 1, ToEpisode: 4},
		}
		if err := applyEpisodeRenumber(ctx, tx, series, moves); err != nil {
			return err
		}
		return tx.Commit(ctx)
	})
}
