package metadata

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/scanner"
)

// The scanner holds the series while restoring E02 from an E01-E02 file.
// An older, missing copy of E02 holds the membership's first-seen date.
// Numbering must release that file before it waits for the series.
func TestEpisodeNumberingDuringHeldDateRestoreDB(t *testing.T) {
	for _, operation := range []string{"store", "relink", "renumber", "scanner link", "cancel"} {
		t.Run(operation, func(t *testing.T) { testNumberingDuringHeldDateRestore(t, operation) })
	}
}

func testNumberingDuringHeldDateRestore(t *testing.T, operation string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	pool := chainBuiltinTestPool(t)
	series, _, _ := insertRenumberTestSeries(t, pool, 685_600_000, "Held date")
	folder := addToLibrary(t, pool, series, "", 1, true)
	anchor, covered, other := series+"-1", series+"-2", series+"-3"
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO episodes(content_id,series_id,season_number,episode_number,title) VALUES
		($1,$4,1,1,'Anchor'),($2,$4,1,2,'Covered'),($3,$4,1,3,'Other')`, anchor, covered, other, series)
	exec(`INSERT INTO episode_libraries(episode_id,media_folder_id,first_seen_at)
		VALUES ($1,$3,now()),($2,$3,'2001-01-01')`, anchor, covered, folder)
	exec(`INSERT INTO media_files(content_id,episode_id,media_folder_id,file_path,missing_since)
		VALUES($1,$2,$3,$1||'/S01E02.mkv',now())`, series, covered, folder)
	exec(`DELETE FROM episode_libraries WHERE episode_id=$1`, covered)
	// Insert the span last. A scanner confirming its link already holds
	// the higher file ID before it needs the missing file's retained date.
	path := series + "/S01E01-E02.mkv"
	var fileID int
	if err := pool.QueryRow(ctx, `INSERT INTO media_files(content_id,episode_id,media_folder_id,file_path,bitrate,multi_episode_start,multi_episode_end)
		VALUES($1,$2,$3,$4,2000,1,2) RETURNING id`, series, anchor, folder, path).Scan(&fileID); err != nil {
		t.Fatal(err)
	}

	ready, resume := make(chan struct{}), make(chan struct{})
	scanPool := smallPool(t, 1, queryHook(func(sql string, _ []any) {
		if strings.Contains(sql, "INSERT INTO episode_libraries") && strings.Contains(sql, "SELECT covered.content_id") {
			close(ready)
			select {
			case <-resume:
			case <-ctx.Done():
			}
		}
	}))
	var pid int
	if err := scanPool.QueryRow(ctx, "SELECT pg_backend_pid()").Scan(&pid); err != nil {
		t.Fatal(err)
	}
	scanned := make(chan error, 1)
	go func() {
		repo := scanner.NewFileRepository(scanPool)
		if operation == "scanner link" {
			scanned <- repo.UpdateEpisodeLink(ctx, fileID, path, anchor, 1, 1)
			return
		}
		_, err := repo.BulkLinkEpisodesBySeries(ctx, series)
		scanned <- err
	}()
	select {
	case <-ready:
	case err := <-scanned:
		t.Fatalf("scan ended before restoring E02: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}

	// E03 changes file number without changing the restored span.
	targets := []EpisodeResult{
		{SeasonNumber: 1, EpisodeNumber: 1, FileNumbered: true, FileSeasonNumber: 1, FileEpisodeNumber: 1},
		{SeasonNumber: 1, EpisodeNumber: 2, FileNumbered: true, FileSeasonNumber: 1, FileEpisodeNumber: 2},
		{SeasonNumber: 1, EpisodeNumber: 3, FileNumbered: true, FileSeasonNumber: 1, FileEpisodeNumber: 7},
	}
	s := &MetadataService{dbPool: smallPool(t, 1, nil)}
	writeCtx, stop := context.WithCancel(withEpisodeStructure(ctx, episodeStructure{provider: "tvdb", fileNumbers: true}))
	defer stop()
	written := make(chan error, 1)
	go func() {
		if operation == "renumber" {
			written <- s.renumberSeriesEpisodes(writeCtx, series, []SeasonResult{{SeasonNumber: 1}}, targets, "tvdb")
			return
		}
		written <- s.storeEpisodeFileNumbers(writeCtx, series, targets, operation == "relink")
	}()
	waitAnyPIDBlockedBy(t, ctx, pool, pid, "numbering", written)
	if tag, err := pool.Exec(ctx, `SELECT 1 FROM media_files WHERE episode_id=$1 FOR NO KEY UPDATE NOWAIT`, covered); err != nil || tag.RowsAffected() != 1 {
		t.Errorf("missing file unavailable during numbering wait: %v, err %v", tag, err)
	}
	want := 7
	if operation == "cancel" {
		stop()
		if err := <-written; !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled numbering: %v", err)
		}
		want = 3
	}
	close(resume)
	if err := <-scanned; err != nil {
		t.Fatal(err)
	}
	if operation != "cancel" {
		if err := <-written; err != nil {
			t.Fatal(err)
		}
	}
	var ok bool
	if err := pool.QueryRow(ctx, `SELECT l.first_seen_at='2001-01-01' AND f.held_episode_first_seen_at IS NULL
		AND c.max_bitrate=2000 AND COALESCE(e.file_episode_number,e.episode_number)=$3
		FROM episode_libraries l JOIN episode_catalog_entries c USING(episode_id,media_folder_id)
		JOIN media_files f USING(episode_id,media_folder_id) JOIN episodes e ON e.content_id=$2
		WHERE l.episode_id=$1`, covered, other, want).Scan(&ok); err != nil || !ok {
		t.Fatalf("expected restored first-seen date, shared bitrate and E03 file number %d, err %v", want, err)
	}
}

// A scan restoring a missing link reserves the episode before it can
// refresh the series. Numbering must let the scan finish with both locks.
func TestEpisodeMembershipRestoreDuringFileNumberingDB(t *testing.T) {
	for _, operation := range []string{"target", "covered", "merge", "move", "listing", "air date move"} {
		t.Run(operation, func(t *testing.T) { testRestoreDuringNumbering(t, operation) })
	}
}

func testRestoreDuringNumbering(t *testing.T, operation string) {
	t.Helper()
	pool := chainBuiltinTestPool(t)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	series, _, _ := insertRenumberTestSeries(t, pool, 685_200_000, "Restore")
	folder := addToLibrary(t, pool, series, "", 1, true)
	root := t.TempDir()
	direct := 1
	if operation == "covered" || operation == "air date move" {
		direct = 2
	}
	fileNumber := direct
	if operation == "move" {
		fileNumber = 7 // The file still belongs to this episode after the move.
	}
	path := filepath.Join(root, fmt.Sprintf("Restore - S01E%02d.mkv", fileNumber))
	if err := os.WriteFile(path, make([]byte, 128*1024), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO media_folder_paths(media_folder_id,path) VALUES($1,$2)`, folder, root); err != nil {
		t.Fatal(err)
	}
	lib := &models.MediaFolder{ID: folder, Type: "series", Paths: []string{root}, Enabled: true}
	if err := scanner.NewScanner(scanner.NewFileRepository(pool), "", nil, 1, false, 0).ScanFile(ctx, path, lib); err != nil {
		t.Fatal(err)
	}
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	episode := series + "-direct"
	exec(`INSERT INTO episodes(content_id,series_id,season_number,episode_number,title,tvdb_id,unlisted)
		VALUES($1,$2,1,$3,'Direct',$1,$4)`, episode, series, direct, operation == "listing")
	exec(`UPDATE media_files SET content_id=$1, episode_id=$2, bitrate=2000 WHERE file_path=$3`, series, episode, path)
	wantID, wantNumber := episode, direct
	target := EpisodeResult{SeasonNumber: 1, EpisodeNumber: 1, ProviderIDs: map[string]string{"tvdb": episode}}
	switch operation {
	case "target":
		wantNumber = 7
	case "covered", "air date move":
		// Moving E01 also refreshes E02 through the old span.
		anchor := series + "-anchor"
		exec(`INSERT INTO episodes(content_id,series_id,season_number,episode_number,title) VALUES($1,$2,1,1,'Anchor')`, anchor, series)
		exec(`INSERT INTO episode_libraries(episode_id,media_folder_id) VALUES($1,$2)`, anchor, folder)
		exec(`INSERT INTO media_files(content_id,episode_id,media_folder_id,file_path,bitrate,multi_episode_start,multi_episode_end)
			VALUES($1,$2,$3,$1||'/span',3000,1,2)`, series, anchor, folder)
	case "merge":
		wantID = series + "-keeper"
		exec(`UPDATE episodes SET metadata_source='scanner_fallback', tvdb_id='' WHERE content_id=$1`, episode)
		exec(`INSERT INTO episodes(content_id,series_id,season_number,episode_number,title,tvdb_id)
			VALUES($1,$2,1,2,'Keeper',$3)`, wantID, series, episode)
	case "move":
		target.EpisodeNumber, wantNumber = 7, 7
	}

	// Start the restore statement only once numbering owns the files and
	// series. Stop numbering there until the restore waits on its parent.
	ready, resume := make(chan struct{}), make(chan struct{})
	scanPool := smallPool(t, 4, queryHook(func(sql string, _ []any) {
		if strings.Contains(sql, "WITH target_episode AS") {
			close(ready)
			select {
			case <-resume:
			case <-ctx.Done():
			}
		}
	}))
	scan := scanner.NewScanner(scanner.NewFileRepository(scanPool), "", nil, 1, false, 0)
	done := make(chan error, 1)
	go func() { done <- scan.ScanFile(ctx, path, lib) }()
	select {
	case <-ready:
	case err := <-done:
		t.Fatalf("scan ended before restore: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	writeDuringScan(t, ctx, pool, func() { close(resume) }, done, func(writer *pgxpool.Pool) error {
		if operation == "air date move" {
			date, number := "2001-01-02", 4
			return catalog.NewEpisodeRepository(writer).UpdateMetadata(ctx, series+"-anchor", &catalog.MetadataUpdate{
				AirDate: &date, EpisodeNumber: &number,
			})
		}
		s := &MetadataService{dbPool: writer}
		if operation == "target" || operation == "covered" {
			target.FileNumbered, target.FileSeasonNumber, target.FileEpisodeNumber = true, 1, 7
			return s.storeEpisodeFileNumbers(ctx, series, []EpisodeResult{target}, false)
		}
		return s.renumberSeriesEpisodes(ctx, series, []SeasonResult{{SeasonNumber: 1}}, []EpisodeResult{target}, "tvdb")
	})
	var number, bitrate int
	if err := pool.QueryRow(ctx, `SELECT COALESCE(e.file_episode_number,e.episode_number), c.max_bitrate FROM episodes e
		JOIN episode_libraries l ON l.episode_id=e.content_id
		JOIN episode_catalog_entries c USING (episode_id, media_folder_id)
		WHERE e.content_id=$1 AND l.media_folder_id=$2 AND NOT e.unlisted`, wantID, folder).Scan(&number, &bitrate); err != nil || number != wantNumber || bitrate != 2000 {
		t.Fatalf("restored file number %d, bitrate %d, err %v, want %d and 2000", number, bitrate, err, wantNumber)
	}
}

func writeDuringScan(t *testing.T, ctx context.Context, pool *pgxpool.Pool, start func(), done <-chan error, write func(*pgxpool.Pool) error) {
	t.Helper()
	var pid int
	var parentLocked, started bool
	writer := smallPool(t, 1, queryHook(func(sql string, _ []any) {
		// TraceQueryStart runs before the statement. On the next query the
		// series lock is held. Only start the scanner on the first attempt.
		if parentLocked && !started {
			started = true
			start()
			waitAnyPIDBlockedBy(t, ctx, pool, pid, "scanner", done)
		}
		parentLocked = strings.Contains(sql, "FROM media_items") &&
			(strings.Contains(sql, "FOR UPDATE") || strings.Contains(sql, "FOR NO KEY UPDATE"))
	}))
	if err := writer.QueryRow(ctx, "SELECT pg_backend_pid()").Scan(&pid); err != nil {
		t.Fatal(err)
	}
	err := write(writer)
	if !started {
		t.Fatalf("write ended before scanner gate: %v", err)
	}
	if scanErr := <-done; scanErr != nil || err != nil {
		t.Fatalf("scan: %v, write: %v", scanErr, err)
	}
}

// A scanner links a file that arrived after the numbering pass locked the
// series' files, before or during the update of the episodes.
func TestEpisodeLinkDuringFileNumberingDB(t *testing.T) {
	t.Run("merge", testLateFileDuringMerge)
	for _, phase := range []string{"before update", "during update", "covered", "relink"} {
		t.Run(phase, func(t *testing.T) { testEpisodeLinkDuringWrite(t, phase) })
	}
}

// A missing span can arrive between the file and episode reservations.
// Restoring it refreshes the covered entry before it needs the anchor
// (which has no membership). Numbering needs the same rows in reverse.
func TestLateSpanRestoreDuringNumberingDB(t *testing.T) {
	for _, phase := range []string{"after episode reservation", "at first write"} {
		t.Run(phase, func(t *testing.T) {
			pool := chainBuiltinTestPool(t)
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			series, _, _ := insertRenumberTestSeries(t, pool, 685_500_000, "Late restore")
			folder := addToLibrary(t, pool, series, "", 1, true)
			covered, anchor := "a-"+series, "z-"+series
			if _, err := pool.Exec(ctx, `INSERT INTO episodes(content_id,series_id,season_number,episode_number,title)
				VALUES($1,$3,1,2,'Covered'),($2,$3,1,1,'Anchor')`, covered, anchor, series); err != nil {
				t.Fatal(err)
			}
			if _, err := pool.Exec(ctx, `INSERT INTO episode_libraries(episode_id,media_folder_id) VALUES($1,$2)`, covered, folder); err != nil {
				t.Fatal(err)
			}
			if _, err := pool.Exec(ctx, `INSERT INTO media_files(content_id,episode_id,media_folder_id,file_path,bitrate)
				VALUES($1,$2,$3,$1||'/2',800)`, series, covered, folder); err != nil {
				t.Fatal(err)
			}
			var pid, fileID int
			var reserved, started bool
			restored := make(chan error, 1)
			writer := smallPool(t, 1, queryHook(func(sql string, _ []any) {
				if started {
					return
				}
				if strings.Contains(sql, "FROM media_items WHERE content_id = $1 FOR UPDATE") {
					if err := pool.QueryRow(ctx, `INSERT INTO media_files(content_id,episode_id,media_folder_id,file_path,
						bitrate,multi_episode_start,multi_episode_end,missing_since)
						VALUES($1,$2,$3,$1||'/1-2',2000,1,2,now()) RETURNING id`, series, anchor, folder).Scan(&fileID); err != nil {
						t.Fatal(err)
					}
				}
				if strings.Contains(sql, "FROM episodes WHERE series_id = $1 FOR UPDATE SKIP LOCKED") {
					reserved = true
					return
				}
				if !reserved || (phase == "at first write" && !strings.Contains(sql, "UPDATE episodes e")) {
					return
				}
				started = true
				go func() {
					_, err := pool.Exec(ctx, "UPDATE media_files SET missing_since=NULL WHERE id=$1", fileID)
					restored <- err
				}()
				waitAnyPIDBlockedBy(t, ctx, pool, pid, "restore", restored)
			}))
			if err := writer.QueryRow(ctx, "SELECT pg_backend_pid()").Scan(&pid); err != nil {
				t.Fatal(err)
			}
			target := EpisodeResult{SeasonNumber: 1, EpisodeNumber: 1, FileNumbered: true, FileSeasonNumber: 1, FileEpisodeNumber: 7}
			err := (&MetadataService{dbPool: writer}).storeEpisodeFileNumbers(ctx, series, []EpisodeResult{target}, false)
			if !started {
				t.Fatalf("numbering ended before restore gate: %v", err)
			}
			if restoreErr := <-restored; restoreErr != nil || err != nil {
				t.Fatalf("restore = %v, numbering = %v", restoreErr, err)
			}
			var ok bool
			if err := pool.QueryRow(ctx, `SELECT e.file_episode_number=7 AND mf.missing_since IS NULL AND c.max_bitrate=800
				FROM media_files mf JOIN episodes e ON e.content_id=mf.episode_id
				JOIN episode_catalog_entries c ON c.media_folder_id=mf.media_folder_id AND c.episode_id=$2
				WHERE mf.id=$1`, fileID, covered).Scan(&ok); err != nil || !ok {
				t.Fatalf("expected restored span, moved anchor and direct E02 bitrate, err %v", err)
			}
		})
	}
}

// A file linked after the first file pass can become a merge source.
// Reconfirming its existing link needs the series but no new episode FK.
func testLateFileDuringMerge(t *testing.T) {
	t.Helper()
	pool := chainBuiltinTestPool(t)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	series, _, _ := insertRenumberTestSeries(t, pool, 685_300_000, "Late merge")
	folder := addToLibrary(t, pool, series, "", 1, true)
	from, into := series+"-placeholder", series+"-provider"
	if _, err := pool.Exec(ctx, `INSERT INTO episodes(content_id,series_id,season_number,episode_number,title,metadata_source,tvdb_id)
		VALUES($1,$3,1,1,'Placeholder','scanner_fallback',''),($2,$3,1,2,'Keeper','provider',$2)`, from, into, series); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO episode_libraries(episode_id,media_folder_id) VALUES($1,$2)`, from, folder); err != nil {
		t.Fatal(err)
	}
	path := "/" + series + "/S01E01.mkv"
	var id int
	done := make(chan error, 1)
	writeDuringScan(t, ctx, pool, func() {
		if err := pool.QueryRow(ctx, `INSERT INTO media_files(content_id,episode_id,media_folder_id,file_path,season_number,episode_number)
			VALUES($1,$2,$3,$4,1,1) RETURNING id`, series, from, folder, path).Scan(&id); err != nil {
			t.Fatal(err)
		}
		go func() { done <- scanner.NewFileRepository(pool).UpdateEpisodeLink(ctx, id, path, from, 1, 1) }()
	}, done, func(writer *pgxpool.Pool) error {
		target := EpisodeResult{SeasonNumber: 1, EpisodeNumber: 1, ProviderIDs: map[string]string{"tvdb": into}}
		return (&MetadataService{dbPool: writer}).renumberSeriesEpisodes(ctx, series, []SeasonResult{{SeasonNumber: 1}}, []EpisodeResult{target}, "tvdb")
	})
	var linked string
	if err := pool.QueryRow(ctx, `SELECT episode_id FROM media_files WHERE id=$1`, id).Scan(&linked); err != nil || linked != into {
		t.Fatalf("merged file links to %q, want %q, err %v", linked, into, err)
	}
}

func TestEpisodeLinkDuringAirDateEditDB(t *testing.T) {
	for _, phase := range []string{"air date", "move out", "move in", "change season", "clear and move"} {
		t.Run(phase, func(t *testing.T) { testEpisodeLinkDuringWrite(t, phase) })
	}
	for _, entry := range []string{"old span", "new span", "parked"} {
		t.Run(entry, func(t *testing.T) { testAirDateMoveDuringCatalogRefresh(t, entry) })
	}
}

// A catalog refresh can hold an entry without a foreign key lock on the
// episode. Exercise that dependency separately from UpdateEpisodeLink.
func testAirDateMoveDuringCatalogRefresh(t *testing.T, entry string) {
	t.Helper()
	pool := chainBuiltinTestPool(t)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	series, _, _ := insertRenumberTestSeries(t, pool, 685_400_000, "Move")
	folder := addToLibrary(t, pool, series, "", 1, true)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	anchor := series + "-anchor"
	exec(`INSERT INTO episodes(content_id,series_id,season_number,episode_number,title,file_season_number,file_episode_number,unlisted)
		VALUES($1,$2,1,1,'Anchor',NULL,NULL,false),
			($2||'-old span',$2,1,2,'Old',NULL,NULL,false),
			($2||'-new span',$2,1,5,'New',NULL,NULL,false),
			($2||'-parked',$2,1,104,'Parked',1,4,true)`, anchor, series)
	exec(`INSERT INTO episode_libraries(episode_id,media_folder_id) SELECT content_id,$2 FROM episodes WHERE series_id=$1`, series, folder)
	exec(`INSERT INTO media_files(content_id,episode_id,media_folder_id,file_path,bitrate,multi_episode_start,multi_episode_end)
		VALUES($1,$2,$3,$1||'/span',2000,1,5)`, series, anchor, folder)
	switch entry {
	case "new span":
		exec(`UPDATE episodes SET episode_number=7 WHERE content_id=$1`, anchor)
	case "parked":
		exec(`UPDATE media_files SET multi_episode_end=2 WHERE episode_id=$1`, anchor)
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	tag, err := tx.Exec(ctx, `SELECT 1 FROM episode_catalog_entries WHERE episode_id=$1 FOR NO KEY UPDATE`, series+"-"+entry)
	if err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("lock %s entry: %v, err %v", entry, tag, err)
	}
	done := make(chan error, 1)
	writeDuringScan(t, ctx, pool, func() {
		go func() {
			if err := catalog.RefreshSeriesAirDates(ctx, tx, []string{series}); err != nil {
				_ = tx.Rollback(context.Background())
				done <- err
				return
			}
			done <- tx.Commit(ctx)
		}()
	}, done, func(writer *pgxpool.Pool) error {
		date, number := "2001-01-02", 4
		return catalog.NewEpisodeRepository(writer).UpdateMetadata(ctx, anchor, &catalog.MetadataUpdate{AirDate: &date, EpisodeNumber: &number})
	})
	var number int
	if err := pool.QueryRow(ctx, `SELECT episode_number FROM episodes WHERE content_id=$1`, anchor).Scan(&number); err != nil || number != 4 {
		t.Fatalf("anchor number %d, want 4, err %v", number, err)
	}
}

func testEpisodeLinkDuringWrite(t *testing.T, phase string) {
	t.Helper()
	pool := chainBuiltinTestPool(t)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	series, _, _ := insertRenumberTestSeries(t, pool, 685_100_000, "scanner link")
	var folder int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders(type,name,enabled) VALUES('series',$1,true) RETURNING id`, series).Scan(&folder); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id=$1`, folder) })
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	exec(`INSERT INTO media_item_libraries(content_id,media_folder_id) VALUES($1,$2)`, series, folder)
	covered, anchor, other, gateEp := series+"-b", series+"-m", series+"-o", series+"-z"
	exec(`INSERT INTO episodes(content_id,series_id,season_number,episode_number,metadata_source,title) VALUES
		($1,$5,1,2,'provider','Covered'),($2,$5,1,1,'provider','Anchor'),($3,$5,1,8,'provider','Other'),($4,$5,1,9,'provider','Gate')`,
		covered, anchor, other, gateEp, series)
	exec(`INSERT INTO episode_libraries(episode_id,media_folder_id) SELECT content_id,$2 FROM episodes WHERE series_id=$1`, series, folder)
	exec(`INSERT INTO media_files(content_id,episode_id,media_folder_id,file_path,bitrate) VALUES
		($1,$2,$6,$1||'/2',800),($1,$3,$6,$1||'/1',500),($1,$4,$6,$1||'/8',1000),($1,$5,$6,$1||'/9',100)`, series, covered, anchor, other, gateEp, folder)
	target := func(shown, file int) EpisodeResult {
		return EpisodeResult{SeasonNumber: 1, EpisodeNumber: shown, FileNumbered: true, FileSeasonNumber: 1, FileEpisodeNumber: file}
	}
	wantBitrate := 800
	linkCovered := phase == "covered" || phase == "move out" || phase == "move in" || phase == "change season" || phase == "clear and move"
	if linkCovered {
		exec(`UPDATE media_files SET multi_episode_start=1,multi_episode_end=2,bitrate=2000 WHERE episode_id=$1`, anchor)
		wantBitrate = 900
	}
	linked := make(chan error, 1)
	link := func() {
		var fileID int
		if linkCovered {
			path := "/" + series + "/S01E02.mkv"
			if err := pool.QueryRow(ctx, `INSERT INTO media_files(content_id,media_folder_id,file_path,bitrate,season_number,episode_number)
				VALUES($1,$2,$3,900,1,2) RETURNING id`, series, folder, path).Scan(&fileID); err != nil {
				t.Fatal(err)
			}
			go func() { linked <- scanner.NewFileRepository(pool).UpdateEpisodeLink(ctx, fileID, path, covered, 1, 2) }()
			return
		}
		path := "/" + series + "/S01E01-E02.mkv"
		if err := pool.QueryRow(ctx, `INSERT INTO media_files(content_id,media_folder_id,file_path,bitrate,season_number,episode_number,multi_episode_start,multi_episode_end)
			VALUES($1,$2,$3,2000,1,1,1,2) RETURNING id`, series, folder, path).Scan(&fileID); err != nil {
			t.Fatal(err)
		}
		go func() { linked <- scanner.NewFileRepository(pool).UpdateEpisodeLink(ctx, fileID, path, anchor, 1, 1) }()
	}
	wantSecond := other
	switch phase {
	case "move out", "move in", "change season", "clear and move":
		// Moving the anchor refreshes E02 via the old or new span. The
		// scanner owns E02's catalog entry and needs the series next.
		date, season, number := "2001-01-02", 1, 4
		edit := catalog.MetadataUpdate{AirDate: &date, EpisodeNumber: &number}
		switch phase {
		case "move in":
			exec(`UPDATE episodes SET episode_number=4 WHERE content_id=$1`, anchor)
			number = 1
			wantSecond, wantBitrate = covered, 2000
		case "change season":
			season, number = 2, 1
			edit.SeasonNumber, edit.EpisodeNumber = &season, nil
		case "clear and move":
			exec(`UPDATE episodes SET air_date=$2 WHERE content_id=$1`, anchor, date)
			edit.AirDate, edit.Clear = nil, []string{"air_date"}
		}
		writeDuringScan(t, ctx, pool, link, linked, func(writer *pgxpool.Pool) error {
			return catalog.NewEpisodeRepository(writer).UpdateMetadata(ctx, anchor, &edit)
		})
		var matches bool
		if err := pool.QueryRow(ctx, `SELECT e.season_number=$2 AND e.episode_number=$3
			AND e.air_date IS NOT DISTINCT FROM $4::date AND m.last_air_date_at IS NOT DISTINCT FROM e.air_date
			FROM episodes e JOIN media_items m ON m.content_id=e.series_id WHERE e.content_id=$1`,
			anchor, season, number, edit.AirDate).Scan(&matches); err != nil || !matches {
			t.Fatalf("wrong placement or air date after %s, err %v", phase, err)
		}
	case "air date":
		// The link locks the anchor and both catalog entries. The air-date
		// edit owns the series but has not touched the covered episode yet.
		date := "2001-01-02"
		writeDuringScan(t, ctx, pool, link, linked, func(writer *pgxpool.Pool) error {
			return catalog.NewEpisodeRepository(writer).UpdateMetadata(ctx, covered, &catalog.MetadataUpdate{AirDate: &date})
		})
		var matches bool
		if err := pool.QueryRow(ctx, `SELECT e.air_date = $2::date AND m.last_air_date_at = e.air_date
			FROM episodes e JOIN media_items m ON m.content_id=e.series_id WHERE e.content_id=$1`, covered, date).Scan(&matches); err != nil || !matches {
			t.Fatalf("episode and series should have date %s, err %v", date, err)
		}
		wantSecond, wantBitrate = covered, 2000
	case "before update", "covered":
		// The link holds the episode's foreign key and catalog entry
		// while waiting for the parent series.
		writeDuringScan(t, ctx, pool, link, linked, func(writer *pgxpool.Pool) error {
			return (&MetadataService{dbPool: writer}).storeEpisodeFileNumbers(ctx, series, []EpisodeResult{target(1, 7)}, false)
		})
	case "during update", "relink":
		gate, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = gate.Rollback(context.Background()) }()
		if _, err := gate.Exec(ctx, `SELECT 1 FROM episode_catalog_entries WHERE episode_id=$1 FOR UPDATE`, gateEp); err != nil {
			t.Fatal(err)
		}
		anchorNumber := 21
		relink := phase == "relink"
		if relink {
			// The arriving file matches the unchanged E01. Relinking will
			// discover it while the scanner still owns the file row.
			anchorNumber = 1
			wantSecond, wantBitrate = covered, 2000
		}
		numbered := make(chan error, 1)
		go func() {
			numbered <- (&MetadataService{dbPool: pool}).storeEpisodeFileNumbers(ctx, series,
				[]EpisodeResult{target(1, anchorNumber), target(2, 2), target(8, 8), target(9, 29)}, relink)
		}()
		pid := waitAnyPIDBlockedBy(t, ctx, pool, int(gate.Conn().PgConn().PID()), "numbering", numbered)
		link()
		waitAnyPIDBlockedBy(t, ctx, pool, pid, "scanner link", linked)
		if err := gate.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
		if err := <-numbered; err != nil {
			t.Fatalf("numbering: %v", err)
		}
		if err := <-linked; err != nil {
			t.Fatalf("link: %v", err)
		}
		var number int
		if err := pool.QueryRow(ctx, `SELECT file_episode_number FROM episodes WHERE content_id=$1`, gateEp).Scan(&number); err != nil || number != 29 {
			t.Fatalf("gate file number %d, want 29, err %v", number, err)
		}
	}
	ex := &catalog.QueryExecutor{Pool: pool, Scope: "episode"}
	def := catalog.QueryDefinition{MediaScope: "episode", LibraryIDs: []int{folder}, Sort: catalog.QuerySort{Field: "bitrate", Order: "desc"}}
	for i := range 2 {
		items, total, more, err := ex.PreviewPage(ctx, def, catalog.AccessFilter{AllowedLibraryIDs: []int{folder}}, 2, 0, true)
		if err != nil || total != 4 || !more || len(items) != 2 || items[0].ContentID != anchor || items[1].ContentID != wantSecond {
			t.Errorf("preview %d: want anchor and %s first of four, total %d, more %t, err %v", i, wantSecond, total, more, err)
		}
		var cached, live, pending int
		if err := pool.QueryRow(ctx, `SELECT max_bitrate,
			(SELECT max(bitrate) FROM episode_serving_files($1,$2)),
			(SELECT count(*) FROM episode_catalog_span_reconcile WHERE media_folder_id=$2)
			FROM episode_catalog_entries WHERE episode_id=$1 AND media_folder_id=$2`, covered, folder).Scan(&cached, &live, &pending); err != nil {
			t.Fatal(err)
		}
		if cached != wantBitrate || live != cached || pending != 0 {
			t.Errorf("preview %d: cached %d, live %d, pending %d, want %d, %d, 0", i, cached, live, pending, wantBitrate, wantBitrate)
		}
	}
}

// The series and file writers visit entries in ID order, A before Z. A
// listed insert must not take the parked entry Z before its air-date refresh
// locks the series. File numbering can also visit Z first in display order.
func TestEpisodePlacementConcurrentCatalogRefreshDB(t *testing.T) {
	for _, tc := range []struct {
		name   string
		insert bool
		shared bool
	}{
		{"listed insert and series year", true, false},
		{"file numbers and series year", false, false},
		{"file numbers and shared bitrate", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool := chainBuiltinTestPool(t)
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			series, _, _ := insertRenumberTestSeries(t, pool, 685_000_000, tc.name)
			var folder int
			if err := pool.QueryRow(ctx, `INSERT INTO media_folders(type,name,enabled)
				VALUES ('series',$1,true) RETURNING id`, series).Scan(&folder); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if _, err := pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id = $1`, folder); err != nil {
					t.Error(err)
				}
			})
			if _, err := pool.Exec(ctx, `INSERT INTO media_item_libraries(content_id,media_folder_id) VALUES ($1,$2)`, series, folder); err != nil {
				t.Fatal(err)
			}
			a, z := series+"-a", series+"-z"
			if _, err := pool.Exec(ctx, `INSERT INTO episodes(content_id,series_id,season_number,episode_number,
				file_season_number,file_episode_number,unlisted,metadata_source,title) VALUES
				($1,$3,1,1,1,2,$4,'provider','Z'), ($2,$3,1,3,1,1,false,'provider','A')`, z, a, series, tc.insert); err != nil {
				t.Fatal(err)
			}
			if _, err := pool.Exec(ctx, `INSERT INTO episode_libraries(episode_id,media_folder_id)
				VALUES ($1,$3),($2,$3)`, z, a, folder); err != nil {
				t.Fatal(err)
			}
			if tc.shared || tc.insert {
				if _, err := pool.Exec(ctx, `INSERT INTO media_files(content_id,episode_id,media_folder_id,
					file_path,bitrate,multi_episode_start,multi_episode_end) VALUES ($1,$2,$3,$4,2000,1,2)`,
					series, a, folder, "/"+series+".mkv"); err != nil {
					t.Fatal(err)
				}
			}
			checkParked := func(served bool) {
				t.Helper()
				exec := &catalog.QueryExecutor{Pool: pool, Scope: "episode"}
				def := catalog.QueryDefinition{MediaScope: "episode", LibraryIDs: []int{folder}, Sort: catalog.QuerySort{Field: "bitrate", Order: "desc"}}
				items, _, _, err := exec.PreviewPage(ctx, def, catalog.AccessFilter{AllowedLibraryIDs: []int{folder}}, 2, 0, false)
				if err != nil || len(items) != 2 {
					t.Fatalf("preview returned %d episodes, want 2, err = %v", len(items), err)
				}
				var hasBitrate bool
				if err := pool.QueryRow(ctx, `SELECT max_bitrate IS NOT NULL FROM episode_catalog_entries
					WHERE episode_id = $1 AND media_folder_id = $2`, z, folder).Scan(&hasBitrate); err != nil {
					t.Fatal(err)
				}
				if hasBitrate != served {
					t.Fatalf("parked episode has bitrate = %t, want %t", hasBitrate, served)
				}
			}
			if tc.insert {
				checkParked(true) // Drain setup markers before the listed insert.
			}
			tx, err := pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(context.Background()) }()
			lock := "SELECT 1 FROM media_items WHERE content_id = $1 FOR NO KEY UPDATE"
			edit := "UPDATE media_items SET year = 2026 WHERE content_id = $1"
			if tc.shared {
				lock = "SELECT 1 FROM media_files WHERE content_id = $1 FOR NO KEY UPDATE"
				edit = "UPDATE media_files SET bitrate = 3000 WHERE content_id = $1"
			}
			if _, err := tx.Exec(ctx, lock, series); err != nil {
				t.Fatal(err)
			}
			if !tc.insert {
				// Pause the competing refresh at A before it reaches Z.
				if _, err := tx.Exec(ctx, `SELECT 1 FROM episode_catalog_entries WHERE episode_id = $1 FOR NO KEY UPDATE`, a); err != nil {
					t.Fatal(err)
				}
			}
			done := make(chan error, 1)
			go func() {
				if tc.insert {
					done <- catalog.NewEpisodeRepository(pool).BulkUpsert(ctx, series, []*models.Episode{{
						ContentID: series + "-listed", SeriesID: series, SeasonNumber: 1, EpisodeNumber: 2, Title: "Listed",
					}})
					return
				}
				svc := &MetadataService{dbPool: pool}
				done <- svc.storeEpisodeFileNumbers(ctx, series, []EpisodeResult{
					{SeasonNumber: 1, EpisodeNumber: 1, FileNumbered: true, FileSeasonNumber: 2, FileEpisodeNumber: 2},
					{SeasonNumber: 1, EpisodeNumber: 3, FileNumbered: true, FileSeasonNumber: 2, FileEpisodeNumber: 1},
				}, false)
			}()
			waitAnyPIDBlockedBy(t, ctx, pool, int(tx.Conn().PgConn().PID()), tc.name, done)
			if _, err := tx.Exec(ctx, edit, series); err != nil {
				t.Fatal(err)
			}
			if err := tx.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			if tc.insert {
				checkParked(false)
			}
		})
	}
}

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

// Regression for #7274: relisting an unlisted episode that already has an
// episode_libraries row in reconcileDefaultOrderListing must not synchronously
// lock episode_catalog_entries before RefreshSeriesAirDates locks the parent
// media_items row; otherwise a concurrent series year edit (locking media_items
// then episode_catalog_entries via trg_episode_catalog_entries_series)
// deadlocks with SQLSTATE 40P01. Covers both single-episode and multi-episode
// files.
func TestDefaultOrderRelistLinkedEpisodeNoDeadlockWithSeriesUpdateDB(t *testing.T) {
	pool := chainBuiltinTestPool(t)
	ctx := t.Context()

	runSubcase := func(name string, seedOffset int64, sharedFile bool) {
		t.Helper()
		series, _, nonce := insertRenumberTestSeries(t, pool, seedOffset, "Relist Linked Year Lock "+name)
		var folder int
		if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('series', $1, true) RETURNING id`,
			fmt.Sprintf("relist-linked-%s-%d", name, nonce)).Scan(&folder); err != nil {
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
		ep2 := series + "-s1e2-relist"
		for _, stmt := range []struct {
			sql  string
			args []any
		}{
			{`INSERT INTO episodes (content_id, series_id, season_number, episode_number, unlisted, title, air_date, metadata_source)
			  VALUES ($1, $3, 1, 1, false, 'Ep 1', '2024-01-01', 'provider'),
			         ($2, $3, 1, 2, true,  'Ep 2 Linked Unlisted', '2024-01-08', 'provider')`, []any{ep1, ep2, series}},
			{`INSERT INTO episode_libraries (episode_id, media_folder_id, first_seen_at)
			  VALUES ($1, $3, NOW()), ($2, $3, NOW())`, []any{ep1, ep2, folder}},
		} {
			if _, err := pool.Exec(ctx, stmt.sql, stmt.args...); err != nil {
				t.Fatal(err)
			}
		}
		if sharedFile {
			if _, err := pool.Exec(ctx, `
				INSERT INTO media_files (content_id, episode_id, media_folder_id, file_path, resolution, bitrate, multi_episode_start, multi_episode_end)
				VALUES ($1, $2, $3, $4, '1080p', 4000, 1, 2)`,
				series, ep1, folder, "/"+series+"/S01E01-E02.mkv"); err != nil {
				t.Fatal(err)
			}
		} else {
			if _, err := pool.Exec(ctx, `
				INSERT INTO media_files (content_id, episode_id, media_folder_id, file_path, resolution, bitrate)
				VALUES ($1, $2, $4, $5, '1080p', 4000),
				       ($1, $3, $4, $6, '1080p', 4000)`,
				series, ep1, ep2, folder, "/"+series+"/S01E01.mkv", "/"+series+"/S01E02.mkv"); err != nil {
				t.Fatal(err)
			}
		}

		// Name the AFTER UPDATE trigger with a zzz_ prefix so it fires AFTER
		// trg_episode_catalog_entries_episodes (and before RefreshSeriesAirDates).
		// If trg_episode_catalog_entries_episodes locked ep2's catalog entry,
		// yearTx below blocks on ep2's entry and deadlocks 40P01 on gate release.
		lockKey := int64(727501000) + int64(folder)
		suffix := fmt.Sprintf("%d_%d", folder, time.Now().UnixNano()%1000000000)
		gateFn := "test_7274_relist_linked_gate_" + suffix
		gateTrig := "zzz_test_7274_relist_linked_gate_" + suffix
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
			WHEN (NEW.content_id = '%s' AND NOT NEW.unlisted)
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
					{SeasonNumber: 1, EpisodeNumber: 2},
				},
				loadedSeasons: []int32{1},
				shownSeasons:  []int32{1},
			}
			listDone <- svc.reconcileDefaultOrderListing(ctx, series, listing, false)
		}()
		_ = waitAnyPIDBlockedBy(t, ctx, pool, gatePID, name+" relist gate", listDone)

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
			t.Fatalf("%s: series year update failed (possible 40P01): %v", name, err)
		}

		if err := gateTx.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
		_ = waitAnyPIDBlockedBy(t, ctx, pool, yearPID, name+" RefreshSeriesAirDates on media_items", listDone)

		if err := yearTx.Commit(ctx); err != nil {
			t.Fatalf("%s: commit yearTx: %v", name, err)
		}
		if err := <-listDone; err != nil {
			t.Fatalf("%s: reconcileDefaultOrderListing failed (possible 40P01): %v", name, err)
		}

		var unlisted bool
		var year int
		if err := pool.QueryRow(ctx, `SELECT unlisted FROM episodes WHERE content_id = $1`, ep2).Scan(&unlisted); err != nil {
			t.Fatal(err)
		}
		if err := pool.QueryRow(ctx, `SELECT year FROM media_items WHERE content_id = $1`, series).Scan(&year); err != nil {
			t.Fatal(err)
		}
		if unlisted || year != 2026 {
			t.Fatalf("%s: post-commit state: ep2 unlisted=%v, series year=%d; want false, 2026", name, unlisted, year)
		}
	}

	runSubcase("single", 683_000_000, false)
	runSubcase("shared", 684_000_000, true)
}

// Regression for #7274: when file-order anchor a is displayed second (S01E02)
// and covered episode z is displayed first (S01E01),
// refresh_episode_catalog_entries_for_series (fired by UPDATE media_items SET
// year = ...) must refresh catalog entries in ascending (episode_id,
// media_folder_id) order (a then z), matching
// episode_catalog_entries_media_files_trigger so concurrent shared-file bitrate
// updates cannot deadlock with SQLSTATE 40P01.
func TestSeriesUpdateNoDeadlockWithSharedFileBitrateUpdateDB(t *testing.T) {
	pool := chainBuiltinTestPool(t)
	ctx := t.Context()

	series, _, nonce := insertRenumberTestSeries(t, pool, 685_000_000, "Series Refresh Lock Order Show")
	var folder int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('series', $1, true) RETURNING id`,
		fmt.Sprintf("series-refresh-lock-%d", nonce)).Scan(&folder); err != nil {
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

	// Gate after updating epZ (reproduces the unordered display-order refresh
	// bug where z locked before a) and after updating epA (deterministically
	// verifies aligned a -> z ordering right between the two refreshes).
	runGate := func(name, gateEp string, targetYear, targetBitrate int) {
		t.Helper()
		lockKey := int64(727502000) + int64(folder) + int64(targetYear)
		suffix := fmt.Sprintf("%s_%d_%d", name, folder, time.Now().UnixNano()%1000000000)
		gateFn := "test_7274_series_gate_" + suffix
		gateTrig := "trg_test_7274_series_gate_" + suffix
		t.Cleanup(func() {
			bg := context.Background()
			_, _ = pool.Exec(bg, fmt.Sprintf(`DROP TRIGGER IF EXISTS %s ON public.episode_catalog_entries`, gateTrig))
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
			AFTER UPDATE ON public.episode_catalog_entries
			FOR EACH ROW
			WHEN (NEW.episode_id = '%s' AND NEW.year = %d)
			EXECUTE FUNCTION public.%s()`, gateTrig, gateEp, targetYear, gateFn)); err != nil {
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

		yearPIDCh := make(chan int, 1)
		yearDone := make(chan error, 1)
		go func() {
			tx, err := pool.Begin(ctx)
			if err != nil {
				yearDone <- err
				return
			}
			defer func() { _ = tx.Rollback(context.Background()) }()
			var pid int
			if err := tx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
				yearDone <- err
				return
			}
			yearPIDCh <- pid
			if _, err := tx.Exec(ctx, `UPDATE media_items SET year = $2 WHERE content_id = $1`, series, targetYear); err != nil {
				yearDone <- err
				return
			}
			yearDone <- tx.Commit(ctx)
		}()

		var yearPID int
		select {
		case yearPID = <-yearPIDCh:
		case err := <-yearDone:
			t.Fatalf("%s: year update exited before reporting PID: %v", name, err)
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: timed out waiting for year update PID", name)
		}
		waitPIDBlockedBy(t, ctx, pool, yearPID, gatePID, name+" year gate", yearDone)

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
			if _, err := tx.Exec(ctx, `UPDATE media_files SET bitrate = $2 WHERE episode_id = $1`, epA, targetBitrate); err != nil {
				fileDone <- err
				return
			}
			fileDone <- tx.Commit(ctx)
		}()

		var filePID int
		select {
		case filePID = <-filePIDCh:
		case err := <-fileDone:
			t.Fatalf("%s: bitrate update exited before reporting PID: %v", name, err)
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: timed out waiting for bitrate update PID", name)
		}
		waitPIDBlockedBy(t, ctx, pool, filePID, yearPID, name+" bitrate update on epA", fileDone)

		if err := gateTx.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
		if err := <-yearDone; err != nil {
			t.Fatalf("%s: year update failed (possible 40P01): %v", name, err)
		}
		if err := <-fileDone; err != nil {
			t.Fatalf("%s: bitrate update failed (possible 40P01): %v", name, err)
		}

		for _, ep := range []string{epA, epZ} {
			var gotYear, gotBitrate int
			if err := pool.QueryRow(ctx, `SELECT year, max_bitrate FROM episode_catalog_entries WHERE media_folder_id = $1 AND episode_id = $2`, folder, ep).Scan(&gotYear, &gotBitrate); err != nil {
				t.Fatalf("%s: read entry %s: %v", name, ep, err)
			}
			if gotYear != targetYear || gotBitrate != targetBitrate {
				t.Fatalf("%s: entry %s = (year=%d, bitrate=%d), want (%d, %d)", name, ep, gotYear, gotBitrate, targetYear, targetBitrate)
			}
		}
	}

	runGate("gate_z", epZ, 2026, 6000)
	runGate("gate_a", epA, 2027, 7000)
}
