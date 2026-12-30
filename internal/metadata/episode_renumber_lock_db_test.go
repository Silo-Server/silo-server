package metadata

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
)

func waitPIDBlockedBy(t *testing.T, ctx context.Context, pool *pgxpool.Pool, waiterPID, blockerPID int, label string, done <-chan error) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		var blocked bool
		if err := pool.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM pg_stat_activity
				WHERE pid = $1 AND state = 'active' AND $2 = ANY(pg_blocking_pids(pid))
			)`, waiterPID, blockerPID).Scan(&blocked); err != nil {
			t.Fatal(err)
		}
		if blocked {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s to block", label)
		}
		select {
		case err := <-done:
			t.Fatalf("%s exited before blocking: %v", label, err)
		case <-ctx.Done():
			t.Fatalf("context cancelled waiting for %s: %v", label, ctx.Err())
		case <-ticker.C:
		}
	}
}

// Regression for #7274: when file-order anchor a is displayed second (S01E02)
// and covered episode z is displayed first (S01E01), applyEpisodeRenumber sorts
// moves by ascending content_id (a then z) so parking locks
// episode_catalog_entries in ascending (episode_id, media_folder_id) order,
// matching episode_catalog_entries_media_files_trigger and avoiding SQLSTATE
// 40P01 without broad series-wide catalog-entry pre-locks.
func TestApplyEpisodeRenumberNoDeadlockWithSharedFileUpdateDB(t *testing.T) {
	pool := chainBuiltinTestPool(t)
	ctx := t.Context()

	series, _, nonce := insertRenumberTestSeries(t, pool, 675_000_000, "Shared Lock Order Show")
	var folder int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('series', $1, true) RETURNING id`,
		fmt.Sprintf("renumber-shared-lock-%d", nonce)).Scan(&folder); err != nil {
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
	epA := series + "-a-anchor"
	epZ := series + "-z-covered"
	for _, stmt := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO episodes (content_id, series_id, season_number, episode_number, file_season_number, file_episode_number, title, metadata_source)
		  VALUES ($1, $3, 1, 2, 1, 1, 'Anchor Displayed Second', 'provider'),
		         ($2, $3, 1, 1, 1, 2, 'Covered Displayed First', 'provider')`, []any{epA, epZ, series}},
		{`INSERT INTO episode_libraries (episode_id, media_folder_id, first_seen_at)
		  VALUES ($1, $3, NOW()), ($2, $3, NOW())`, []any{epA, epZ, folder}},
		{`INSERT INTO media_files (content_id, episode_id, media_folder_id, file_path, resolution, bitrate, multi_episode_start, multi_episode_end)
		  VALUES ($1, $2, $3, $4, '1080p', 4000, 1, 2)`, []any{series, epA, folder, "/" + series + "/S01E01-E02.mkv"}},
	} {
		if _, err := pool.Exec(ctx, stmt.sql, stmt.args...); err != nil {
			t.Fatal(err)
		}
	}

	// Gate applyEpisodeRenumber right as it attempts to park epZ (its second
	// content_id-ordered move, after epA is already parked) so a concurrent
	// shared-file bitrate update is guaranteed to arrive and block on epA's
	// catalog entry before epZ is parked.
	lockKey := int64(727490000) + int64(folder)
	suffix := fmt.Sprintf("%d_%d", folder, time.Now().UnixNano()%1000000000)
	gateFn := "test_7274_ren_gate_" + suffix
	gateTrig := "trg_test_7274_ren_gate_" + suffix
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
		BEFORE UPDATE ON public.episodes
		FOR EACH ROW
		WHEN (NEW.content_id = '%s' AND NEW.episode_number < 0)
		EXECUTE FUNCTION public.%s()`, gateTrig, epZ, gateFn)); err != nil {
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

	renPIDCh := make(chan int, 1)
	renDone := make(chan error, 1)
	go func() {
		tx, err := pool.Begin(ctx)
		if err != nil {
			renDone <- err
			return
		}
		defer func() { _ = tx.Rollback(context.Background()) }()
		var pid int
		if err := tx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
			renDone <- err
			return
		}
		renPIDCh <- pid
		moves := []episodeMove{
			{ContentID: epZ, FromSeason: 1, FromEpisode: 1, ToSeason: 1, ToEpisode: 3},
			{ContentID: epA, FromSeason: 1, FromEpisode: 2, ToSeason: 1, ToEpisode: 4},
		}
		if err := applyEpisodeRenumber(ctx, tx, series, moves); err != nil {
			renDone <- err
			return
		}
		renDone <- tx.Commit(ctx)
	}()

	var renPID int
	select {
	case renPID = <-renPIDCh:
	case err := <-renDone:
		t.Fatalf("renumber exited before reporting PID: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for renumber PID")
	}
	waitPIDBlockedBy(t, ctx, pool, renPID, gatePID, "renumber gate", renDone)

	filePIDCh := make(chan int, 1)
	fileDone := make(chan error, 1)
	go func() {
		tx, err := pool.Begin(ctx)
		if err != nil {
			fileDone <- err
			return
		}
		defer func() { _ = tx.Rollback(context.Background()) }()
		var pid int
		if err := tx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
			fileDone <- err
			return
		}
		filePIDCh <- pid
		if _, err := tx.Exec(ctx, `UPDATE media_files SET bitrate = 6000 WHERE episode_id = $1`, epA); err != nil {
			fileDone <- err
			return
		}
		fileDone <- tx.Commit(ctx)
	}()

	var filePID int
	select {
	case filePID = <-filePIDCh:
	case err := <-fileDone:
		t.Fatalf("file update exited before reporting PID: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for file update PID")
	}
	waitPIDBlockedBy(t, ctx, pool, filePID, renPID, "shared-file bitrate update", fileDone)

	if err := gateTx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-renDone; err != nil {
		t.Fatalf("applyEpisodeRenumber failed (possible 40P01): %v", err)
	}
	if err := <-fileDone; err != nil {
		t.Fatalf("concurrent shared-file bitrate update failed (possible 40P01): %v", err)
	}

	for _, ep := range []string{epA, epZ} {
		var bitrate int
		if err := pool.QueryRow(ctx, `SELECT max_bitrate FROM episode_catalog_entries WHERE media_folder_id = $1 AND episode_id = $2`, folder, ep).Scan(&bitrate); err != nil {
			t.Fatalf("read max_bitrate for %s: %v", ep, err)
		}
		if bitrate != 6000 {
			t.Fatalf("episode %s max_bitrate = %d, want 6000", ep, bitrate)
		}
	}
}

// Regression for #7274: storeEpisodeFileNumbers(..., true) writes episode file
// numbers and then relinks mislinked S01E02-E03 from epA to epZ inside one
// transaction. Locking series media_files before episode_catalog_entries keeps
// file-before-entry lock ordering consistent with concurrent media_files
// bitrate updates and avoids SQLSTATE 40P01 in both interleavings.
func TestStoreEpisodeFileNumbersRelinkNoDeadlockWithSharedFileUpdateDB(t *testing.T) {
	pool := chainBuiltinTestPool(t)
	ctx := t.Context()

	series, _, nonce := insertRenumberTestSeries(t, pool, 676_000_000, "Relink Lock Order Show")
	var folder int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('series', $1, true) RETURNING id`,
		fmt.Sprintf("relink-shared-lock-%d", nonce)).Scan(&folder); err != nil {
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

	epA := series + "-a-mislinked"
	epZ := series + "-z-target"
	ep3 := series + "-z3-covered"
	for _, stmt := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO episodes (content_id, series_id, season_number, episode_number, file_season_number, file_episode_number, title, metadata_source)
		  VALUES ($1, $4, 1, 1, 1, 1, 'Episode A', 'provider'),
		         ($2, $4, 1, 2, NULL, NULL, 'Episode Z', 'provider'),
		         ($3, $4, 1, 3, 1, 3, 'Episode 3', 'provider')`, []any{epA, epZ, ep3, series}},
		{`INSERT INTO episode_libraries (episode_id, media_folder_id, first_seen_at)
		  VALUES ($1, $4, NOW()), ($2, $4, NOW()), ($3, $4, NOW())`, []any{epA, epZ, ep3, folder}},
	} {
		if _, err := pool.Exec(ctx, stmt.sql, stmt.args...); err != nil {
			t.Fatal(err)
		}
	}
	var fileID int
	if err := pool.QueryRow(ctx, `
		INSERT INTO media_files (content_id, episode_id, media_folder_id, file_path, resolution, bitrate, multi_episode_start, multi_episode_end)
		VALUES ($1, $2, $3, $4, '1080p', 4000, 2, 3)
		RETURNING id`,
		series, epA, folder, "/tv/Relink Lock Order Show/Season 01/Relink Lock Order Show - S01E02-E03.mkv",
	).Scan(&fileID); err != nil {
		t.Fatal(err)
	}

	// Interleaving 1: gate storeEpisodeFileNumbers(..., true) inside
	// writeEpisodeFileNumbers's UPDATE on epZ (after entry locking, before
	// relinkSeriesFiles runs) while a concurrent bitrate update targets the
	// mislinked shared file. Without file-before-entry locking, the bitrate
	// update locks media_files and blocks on epA's catalog entry, then
	// relinkSeriesFiles tries to lock media_files -> 40P01.
	lockKey := int64(727495000) + int64(folder)
	suffix := fmt.Sprintf("%d_%d", folder, time.Now().UnixNano()%1000000000)
	gateFn := "test_7274_relink_gate_" + suffix
	gateTrig := "trg_test_7274_relink_gate_" + suffix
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
		BEFORE UPDATE ON public.episodes
		FOR EACH ROW
		WHEN (NEW.content_id = '%s')
		EXECUTE FUNCTION public.%s()`, gateTrig, epZ, gateFn)); err != nil {
		t.Fatal(err)
	}

	svc := &MetadataService{dbPool: pool}
	orderCtx := withEpisodeStructure(ctx, episodeStructure{provider: "tvdb", fileNumbers: true})
	targets := []EpisodeResult{
		{SeasonNumber: 1, EpisodeNumber: 1, FileNumbered: true, FileSeasonNumber: 1, FileEpisodeNumber: 1},
		{SeasonNumber: 1, EpisodeNumber: 2, FileNumbered: true, FileSeasonNumber: 1, FileEpisodeNumber: 2},
		{SeasonNumber: 1, EpisodeNumber: 3, FileNumbered: true, FileSeasonNumber: 1, FileEpisodeNumber: 3},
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

	storeDone := make(chan error, 1)
	go func() {
		storeDone <- svc.storeEpisodeFileNumbers(orderCtx, series, targets, true)
	}()

	// Find the storeEpisodeFileNumbers backend blocked on gateTx.
	var storePID int
	deadline := time.Now().Add(5 * time.Second)
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		err := pool.QueryRow(ctx, `
			SELECT pid FROM pg_stat_activity
			WHERE state = 'active' AND $1 = ANY(pg_blocking_pids(pid))
			LIMIT 1`, gatePID).Scan(&storePID)
		if err == nil && storePID > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for storeEpisodeFileNumbers to block on gateTx")
		}
		select {
		case err := <-storeDone:
			t.Fatalf("storeEpisodeFileNumbers exited before blocking on gateTx: %v", err)
		case <-ctx.Done():
			t.Fatalf("context cancelled waiting for storeEpisodeFileNumbers: %v", ctx.Err())
		case <-ticker.C:
		}
	}

	filePIDCh := make(chan int, 1)
	fileDone := make(chan error, 1)
	go func() {
		tx, err := pool.Begin(ctx)
		if err != nil {
			fileDone <- err
			return
		}
		defer func() { _ = tx.Rollback(context.Background()) }()
		var pid int
		if err := tx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
			fileDone <- err
			return
		}
		filePIDCh <- pid
		if _, err := tx.Exec(ctx, `UPDATE media_files SET bitrate = 6000 WHERE id = $1`, fileID); err != nil {
			fileDone <- err
			return
		}
		fileDone <- tx.Commit(ctx)
	}()

	var filePID int
	select {
	case filePID = <-filePIDCh:
	case err := <-fileDone:
		t.Fatalf("file update exited before reporting PID: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for file update PID")
	}
	waitPIDBlockedBy(t, ctx, pool, filePID, storePID, "bitrate update blocked on storeEpisodeFileNumbers", fileDone)

	// Release gate so storeEpisodeFileNumbers finishes relinking and commits,
	// then bitrate update completes cleanly with bitrate=6000.
	if err := gateTx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-storeDone; err != nil {
		t.Fatalf("storeEpisodeFileNumbers failed (possible 40P01): %v", err)
	}
	if err := <-fileDone; err != nil {
		t.Fatalf("concurrent bitrate update failed (possible 40P01): %v", err)
	}

	var linkedEp string
	var gotBitrate int
	if err := pool.QueryRow(ctx, `SELECT episode_id, bitrate FROM media_files WHERE id = $1`, fileID).Scan(&linkedEp, &gotBitrate); err != nil {
		t.Fatal(err)
	}
	if linkedEp != epZ || gotBitrate != 6000 {
		t.Fatalf("after interleaving 1: file=(%s, %d), want (%s, 6000)", linkedEp, gotBitrate, epZ)
	}
	for _, ep := range []string{epZ, ep3} {
		var maxBitrate int
		if err := pool.QueryRow(ctx, `SELECT max_bitrate FROM episode_catalog_entries WHERE media_folder_id = $1 AND episode_id = $2`, folder, ep).Scan(&maxBitrate); err != nil {
			t.Fatalf("read max_bitrate for %s: %v", ep, err)
		}
		if maxBitrate != 6000 {
			t.Fatalf("episode %s max_bitrate = %d, want 6000", ep, maxBitrate)
		}
	}

	// Interleaving 2: remove the gate trigger, mislink the file back to epA,
	// let a bitrate update lock media_files first, start storeEpisodeFileNumbers
	// and verify it blocks on the file lock before locking catalog entries, then
	// commit the bitrate update and confirm both finish cleanly.
	if _, err := pool.Exec(ctx, fmt.Sprintf(`DROP TRIGGER IF EXISTS %s ON public.episodes`, gateTrig)); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE media_files SET episode_id = $1, bitrate = 4000 WHERE id = $2`, epA, fileID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE episodes SET provider_numbering = NULL WHERE content_id = $1`, epZ); err != nil {
		t.Fatal(err)
	}

	txFirst, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = txFirst.Rollback(context.Background()) }()
	var firstPID int
	if err := txFirst.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&firstPID); err != nil {
		t.Fatal(err)
	}
	if _, err := txFirst.Exec(ctx, `UPDATE media_files SET bitrate = 7000 WHERE id = $1`, fileID); err != nil {
		t.Fatal(err)
	}

	storeDone2 := make(chan error, 1)
	go func() {
		storeDone2 <- svc.storeEpisodeFileNumbers(orderCtx, series, targets, true)
	}()

	// Verify storeEpisodeFileNumbers blocks on txFirst's file lock BEFORE
	// locking the parent media_items row: while storeEpisodeFileNumbers is
	// blocked, txFirst can still acquire FOR NO KEY UPDATE on media_items (the
	// order scanner episode linking / RefreshSeriesAirDates uses) without 40P01.
	deadline2 := time.Now().Add(5 * time.Second)
	for {
		var blocked bool
		if err := pool.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM pg_stat_activity
				WHERE state = 'active' AND $1 = ANY(pg_blocking_pids(pid))
			)`, firstPID).Scan(&blocked); err != nil {
			t.Fatal(err)
		}
		if blocked {
			break
		}
		if time.Now().After(deadline2) {
			t.Fatal("timed out waiting for storeEpisodeFileNumbers to block on txFirst")
		}
		select {
		case err := <-storeDone2:
			t.Fatalf("storeEpisodeFileNumbers exited before blocking on txFirst: %v", err)
		case <-ctx.Done():
			t.Fatalf("context cancelled waiting for storeEpisodeFileNumbers: %v", ctx.Err())
		case <-ticker.C:
		}
	}
	if _, err := txFirst.Exec(ctx, `SELECT 1 FROM media_items WHERE content_id = $1 FOR NO KEY UPDATE`, series); err != nil {
		t.Fatalf("txFirst lock parent series after file lock (possible 40P01): %v", err)
	}
	if err := txFirst.Commit(ctx); err != nil {
		t.Fatalf("txFirst commit: %v", err)
	}
	if err := <-storeDone2; err != nil {
		t.Fatalf("storeEpisodeFileNumbers interleaving 2 failed: %v", err)
	}

	if err := pool.QueryRow(ctx, `SELECT episode_id, bitrate FROM media_files WHERE id = $1`, fileID).Scan(&linkedEp, &gotBitrate); err != nil {
		t.Fatal(err)
	}
	if linkedEp != epZ || gotBitrate != 7000 {
		t.Fatalf("after interleaving 2: file=(%s, %d), want (%s, 7000)", linkedEp, gotBitrate, epZ)
	}
	for _, ep := range []string{epZ, ep3} {
		var maxBitrate int
		if err := pool.QueryRow(ctx, `SELECT max_bitrate FROM episode_catalog_entries WHERE media_folder_id = $1 AND episode_id = $2`, folder, ep).Scan(&maxBitrate); err != nil {
			t.Fatalf("read max_bitrate for %s: %v", ep, err)
		}
		if maxBitrate != 7000 {
			t.Fatalf("episode %s max_bitrate = %d, want 7000", ep, maxBitrate)
		}
	}

	// Interleaving 3: renumberSeriesEpisodes with zero moves still locks
	// media_files before parent media_items and episode_catalog_entries so a
	// concurrent file-then-series writer cannot 40P01 deadlock with it.
	if _, err := pool.Exec(ctx, `UPDATE media_files SET episode_id = $1, bitrate = 4000 WHERE id = $2`, epA, fileID); err != nil {
		t.Fatal(err)
	}
	txRenFirst, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = txRenFirst.Rollback(context.Background()) }()
	var renFirstPID int
	if err := txRenFirst.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&renFirstPID); err != nil {
		t.Fatal(err)
	}
	if _, err := txRenFirst.Exec(ctx, `UPDATE media_files SET bitrate = 8000 WHERE id = $1`, fileID); err != nil {
		t.Fatal(err)
	}
	renDone3 := make(chan error, 1)
	go func() {
		renDone3 <- svc.renumberSeriesEpisodes(orderCtx, series, nil, targets, "tvdb")
	}()
	deadline3 := time.Now().Add(5 * time.Second)
	for {
		var blocked bool
		if err := pool.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM pg_stat_activity
				WHERE state = 'active' AND $1 = ANY(pg_blocking_pids(pid))
			)`, renFirstPID).Scan(&blocked); err != nil {
			t.Fatal(err)
		}
		if blocked {
			break
		}
		if time.Now().After(deadline3) {
			t.Fatal("timed out waiting for renumberSeriesEpisodes to block on txRenFirst")
		}
		select {
		case err := <-renDone3:
			t.Fatalf("renumberSeriesEpisodes exited before blocking on txRenFirst: %v", err)
		case <-ctx.Done():
			t.Fatalf("context cancelled waiting for renumberSeriesEpisodes: %v", ctx.Err())
		case <-ticker.C:
		}
	}
	if _, err := txRenFirst.Exec(ctx, `SELECT 1 FROM media_items WHERE content_id = $1 FOR NO KEY UPDATE`, series); err != nil {
		t.Fatalf("txRenFirst lock parent series after file lock (possible 40P01): %v", err)
	}
	if err := txRenFirst.Commit(ctx); err != nil {
		t.Fatalf("txRenFirst commit: %v", err)
	}
	if err := <-renDone3; err != nil {
		t.Fatalf("renumberSeriesEpisodes with zero moves failed: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT episode_id, bitrate FROM media_files WHERE id = $1`, fileID).Scan(&linkedEp, &gotBitrate); err != nil {
		t.Fatal(err)
	}
	if linkedEp != epZ || gotBitrate != 8000 {
		t.Fatalf("after interleaving 3: file=(%s, %d), want (%s, 8000)", linkedEp, gotBitrate, epZ)
	}
	for _, ep := range []string{epZ, ep3} {
		var maxBitrate int
		if err := pool.QueryRow(ctx, `SELECT max_bitrate FROM episode_catalog_entries WHERE media_folder_id = $1 AND episode_id = $2`, folder, ep).Scan(&maxBitrate); err != nil {
			t.Fatalf("read max_bitrate for %s: %v", ep, err)
		}
		if maxBitrate != 8000 {
			t.Fatalf("episode %s max_bitrate = %d, want 8000", ep, maxBitrate)
		}
	}

	// Verify lockSeriesMediaFiles covers missing files, extra files, and files
	// linked by episode_id whose content_id points to a different media item
	// (paths prepareEpisodeHistory and applyEpisodeMerges touch).
	otherSeries, _, _ := insertRenumberTestSeries(t, pool, 677_000_000, "Other Series Mismatched File")
	var missingFileID, extraFileID, mismatchedFileID int
	if err := pool.QueryRow(ctx, `
		INSERT INTO media_files (content_id, episode_id, media_folder_id, file_path, resolution, bitrate, missing_since)
		VALUES ($1, $2, $3, $4, '720p', 2000, NOW())
		RETURNING id`,
		series, epA, folder, "/tv/Relink Lock Order Show/Season 01/S01E01-missing.mkv",
	).Scan(&missingFileID); err != nil {
		t.Fatal(err)
	}
	extraID := series + "-extra-bts"
	if _, err := pool.Exec(ctx, `
		INSERT INTO media_extras (content_id, parent_id, kind, title)
		VALUES ($1, $2, 'behind_the_scenes', 'Behind the Scenes')`,
		extraID, series); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `
		INSERT INTO media_files (content_id, extra_id, media_folder_id, file_path, resolution, bitrate)
		VALUES ($1, $2, $3, $4, '1080p', 3000)
		RETURNING id`,
		series, extraID, folder, "/tv/Relink Lock Order Show/Featurettes/bts.mkv",
	).Scan(&extraFileID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `
		INSERT INTO media_files (content_id, episode_id, media_folder_id, file_path, resolution, bitrate)
		VALUES ($1, $2, $3, $4, '720p', 2500)
		RETURNING id`,
		otherSeries, epA, folder, "/tv/Other Series/Season 01/mismatched.mkv",
	).Scan(&mismatchedFileID); err != nil {
		t.Fatal(err)
	}

	lockTx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lockTx.Rollback(context.Background()) }()
	if err := lockSeriesMediaFiles(ctx, lockTx, series); err != nil {
		t.Fatalf("lockSeriesMediaFiles: %v", err)
	}
	for _, tc := range []struct {
		name string
		id   int
	}{
		{"present", fileID},
		{"missing", missingFileID},
		{"extra", extraFileID},
		{"mismatched_content_id", mismatchedFileID},
	} {
		var locked bool
		if err := pool.QueryRow(ctx, `
			SELECT NOT EXISTS (
				SELECT 1 FROM media_files WHERE id = $1 FOR NO KEY UPDATE SKIP LOCKED
			)`, tc.id).Scan(&locked); err != nil {
			t.Fatalf("probe lock on %s file %d: %v", tc.name, tc.id, err)
		}
		if !locked {
			t.Fatalf("lockSeriesMediaFiles did not lock %s file %d", tc.name, tc.id)
		}
	}
	if err := lockTx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
}

func waitAnyPIDBlockedBy(t *testing.T, ctx context.Context, pool *pgxpool.Pool, blockerPID int, label string, done <-chan error) int {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		var waiterPID int
		err := pool.QueryRow(ctx, `
			SELECT pid FROM pg_stat_activity
			WHERE state = 'active' AND $1 = ANY(pg_blocking_pids(pid))
			LIMIT 1`, blockerPID).Scan(&waiterPID)
		if err == nil && waiterPID > 0 {
			return waiterPID
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s to block on pid %d", label, blockerPID)
		}
		select {
		case err := <-done:
			t.Fatalf("%s exited before blocking on pid %d: %v", label, blockerPID, err)
		case <-ctx.Done():
			t.Fatalf("context cancelled waiting for %s: %v", label, ctx.Err())
		case <-ticker.C:
		}
	}
}

func TestEpisodeNumberingNoDeadlockWithAdminTitleEditDB(t *testing.T) {
	testEpisodeNumberingDuringAdminEdit(t, false)
}

func TestEpisodeNumberingNoDeadlockWithAdminAirDateEditDB(t *testing.T) {
	testEpisodeNumberingDuringAdminEdit(t, true)
}

// Pause an admin edit after it locks the episode but before the catalog
// trigger runs. An air-date edit must also recompute the parent series dates.
func testEpisodeNumberingDuringAdminEdit(t *testing.T, airDate bool) {
	t.Helper()
	pool := chainBuiltinTestPool(t)
	ctx := t.Context()

	series, _, nonce := insertRenumberTestSeries(t, pool, 678_000_000, "Admin Edit Lock Order Show")
	var folder int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('series', $1, true) RETURNING id`,
		fmt.Sprintf("admin-edit-lock-%d", nonce)).Scan(&folder); err != nil {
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

	epA := series + "-a-first"
	epZ := series + "-z-second"
	for _, stmt := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO episodes (content_id, series_id, season_number, episode_number, title, metadata_source)
		  VALUES ($1, $3, 1, 1, 'Alpha', 'provider'),
		         ($2, $3, 1, 2, 'Zulu', 'provider')`, []any{epA, epZ, series}},
		{`INSERT INTO episode_libraries (episode_id, media_folder_id, first_seen_at)
		  VALUES ($1, $3, NOW()), ($2, $3, NOW())`, []any{epA, epZ, folder}},
		{`INSERT INTO media_files (content_id, episode_id, media_folder_id, file_path, resolution, bitrate, multi_episode_start, multi_episode_end)
		  VALUES ($1, $2, $3, $4, '1080p', 4000, 1, 2)`, []any{series, epA, folder, "/tv/Admin Edit Lock Order Show/Season 01/Admin Edit Lock Order Show - S01E01-E02.mkv"}},
	} {
		if _, err := pool.Exec(ctx, stmt.sql, stmt.args...); err != nil {
			t.Fatal(err)
		}
	}

	// Gate UpdateMetadata on epZ in a BEFORE UPDATE trigger on public.episodes:
	// PostgreSQL has already acquired FOR NO KEY UPDATE on episodes(epZ), and
	// trg_episode_catalog_entries_episodes has not yet locked
	// episode_catalog_entries(folder, epZ).
	lockKey := int64(727498000) + int64(folder)
	suffix := fmt.Sprintf("%d_%d", folder, time.Now().UnixNano()%1000000000)
	gateFn := "test_7274_title_gate_" + suffix
	gateTrig := "trg_test_7274_title_gate_" + suffix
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
		BEFORE UPDATE ON public.episodes
		FOR EACH ROW
		WHEN (NEW.content_id = '%s' AND NEW.title IS DISTINCT FROM OLD.title)
		EXECUTE FUNCTION public.%s()`, gateTrig, epZ, gateFn)); err != nil {
		t.Fatal(err)
	}

	repo := catalog.NewEpisodeRepository(pool)
	svc := &MetadataService{dbPool: pool}
	orderCtx := withEpisodeStructure(ctx, episodeStructure{provider: "tvdb", fileNumbers: true})

	runCase := func(name, newTitle string, newAirDate *string, writer func() error) {
		t.Helper()
		gateTx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatalf("%s: begin gate: %v", name, err)
		}
		defer func() { _ = gateTx.Rollback(context.Background()) }()
		var gatePID int
		if err := gateTx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&gatePID); err != nil {
			t.Fatalf("%s: gate pid: %v", name, err)
		}
		if _, err := gateTx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, lockKey); err != nil {
			t.Fatalf("%s: acquire gate: %v", name, err)
		}

		editDone := make(chan error, 1)
		go func() {
			titleCopy := newTitle
			upd := &catalog.MetadataUpdate{Title: &titleCopy, AirDate: newAirDate}
			editDone <- repo.UpdateMetadata(ctx, epZ, upd)
		}()
		editPID := waitAnyPIDBlockedBy(t, ctx, pool, gatePID, name+" admin edit", editDone)

		writerDone := make(chan error, 1)
		go func() {
			writerDone <- writer()
		}()
		_ = waitAnyPIDBlockedBy(t, ctx, pool, editPID, name+" numbering writer", writerDone)

		if err := gateTx.Rollback(ctx); err != nil {
			t.Fatalf("%s: release gate: %v", name, err)
		}
		if err := <-editDone; err != nil {
			t.Fatalf("%s: admin UpdateMetadata failed (possible 40P01): %v", name, err)
		}
		if err := <-writerDone; err != nil {
			t.Fatalf("%s: numbering writer failed (possible 40P01): %v", name, err)
		}

		var gotTitle, gotSortKey string
		if err := pool.QueryRow(ctx, `
			SELECT e.title, ece.sort_key
			FROM episodes e
			JOIN episode_catalog_entries ece ON ece.episode_id = e.content_id AND ece.media_folder_id = $2
			WHERE e.content_id = $1`, epZ, folder).Scan(&gotTitle, &gotSortKey); err != nil {
			t.Fatalf("%s: read post-commit state: %v", name, err)
		}
		if gotTitle != newTitle {
			t.Fatalf("%s: title = %q, want %q", name, gotTitle, newTitle)
		}
		if gotSortKey == "" {
			t.Fatalf("%s: sort_key empty after commit", name)
		}
		if newAirDate != nil {
			var matches bool
			if err := pool.QueryRow(ctx, `
				SELECT e.air_date = $2::date AND m.last_air_date_at = e.air_date
				FROM episodes e JOIN media_items m ON m.content_id = e.series_id
				WHERE e.content_id = $1`, epZ, *newAirDate).Scan(&matches); err != nil || !matches {
				t.Fatalf("%s: episode and series should both have date %s, err = %v", name, *newAirDate, err)
			}
		}
	}

	targets1 := []EpisodeResult{
		{SeasonNumber: 1, EpisodeNumber: 1, FileNumbered: true, FileSeasonNumber: 1, FileEpisodeNumber: 1},
		{SeasonNumber: 1, EpisodeNumber: 2, FileNumbered: true, FileSeasonNumber: 1, FileEpisodeNumber: 2},
	}
	if airDate {
		date := "2001-01-02"
		runCase("air date without relink", "Bravo Revised", &date, func() error {
			return svc.storeEpisodeFileNumbers(orderCtx, series, targets1, false)
		})
		testAirDateDuringImport(t, pool, epZ, series)
		return
	}
	runCase("title without relink", "Bravo Title", nil, func() error {
		return svc.storeEpisodeFileNumbers(orderCtx, series, targets1, false)
	})

	if _, err := pool.Exec(ctx, `UPDATE episodes SET provider_numbering = NULL WHERE content_id = $1`, epZ); err != nil {
		t.Fatal(err)
	}
	runCase("storeEpisodeFileNumbers(relink=true)", "Charlie Title", nil, func() error {
		return svc.storeEpisodeFileNumbers(orderCtx, series, targets1, true)
	})

	if _, err := pool.Exec(ctx, `UPDATE episodes SET unlisted = true WHERE content_id = $1`, epZ); err != nil {
		t.Fatal(err)
	}
	runCase("reconcileDefaultOrderListing", "Delta Title", nil, func() error {
		listing := defaultOrderListing{
			listed: []EpisodeResult{
				{SeasonNumber: 1, EpisodeNumber: 1},
				{SeasonNumber: 1, EpisodeNumber: 2},
			},
			loadedSeasons: []int32{1},
			shownSeasons:  []int32{1},
		}
		return svc.reconcileDefaultOrderListing(ctx, series, listing, false)
	})
}

// An import can already own the episode when the admin edit starts.
// It still needs the series to finish its own air-date recompute.
func testAirDateDuringImport(t *testing.T, pool *pgxpool.Pool, episode, series string) {
	t.Helper()
	ctx := t.Context()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err := tx.Exec(ctx, `SELECT 1 FROM episodes WHERE content_id = $1 FOR NO KEY UPDATE`, episode); err != nil {
		t.Fatal(err)
	}
	date := "2002-01-02"
	done := make(chan error, 1)
	go func() {
		done <- catalog.NewEpisodeRepository(pool).UpdateMetadata(ctx, episode, &catalog.MetadataUpdate{AirDate: &date})
	}()
	waitAnyPIDBlockedBy(t, ctx, pool, int(tx.Conn().PgConn().PID()), "air date during import", done)
	if err := catalog.RefreshSeriesAirDates(ctx, tx, []string{series}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	var matches bool
	if err := pool.QueryRow(ctx, `SELECT last_air_date_at = $2::date FROM media_items WHERE content_id = $1`,
		series, date).Scan(&matches); err != nil || !matches {
		t.Fatalf("series should have date %s after import, err = %v", date, err)
	}
}
