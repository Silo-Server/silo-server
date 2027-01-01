package catalog

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// episodeCatalogRaceFixture is one episode titled "Zulu" in a Series library,
// with two 720p files and a catalog entry.
type episodeCatalogRaceFixture struct {
	pool    *pgxpool.Pool
	series  string
	folder  int
	episode string
	files   [2]int64
}

func newEpisodeCatalogRaceFixture(t *testing.T) episodeCatalogRaceFixture {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	// Exercise the same four-connection limit even on larger builders.
	cfg.MaxConns = 4
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	prefix := fmt.Sprintf("catalog-refresh-lock-%d", time.Now().UnixNano())
	series, episode := prefix+"-series", prefix+"-episode"
	var folder int
	if err := pool.QueryRow(ctx, "INSERT INTO media_folders(type,name,enabled) VALUES('series',$1,true) RETURNING id", prefix).Scan(&folder); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, _ = pool.Exec(cleanup, "DELETE FROM media_files WHERE episode_id = $1", episode)
		_, _ = pool.Exec(cleanup, "DELETE FROM episodes WHERE content_id = $1", episode)
		_, _ = pool.Exec(cleanup, "DELETE FROM media_items WHERE content_id = $1", series)
		_, _ = pool.Exec(cleanup, "DELETE FROM media_folders WHERE id = $1", folder)
	})
	exec("INSERT INTO media_items(content_id,type,title,year) VALUES($1,'series','Lock Series',2020)", series)
	exec("INSERT INTO episodes(content_id,series_id,season_number,episode_number,title) VALUES($1,$2,1,1,'Zulu')", episode, series)
	exec("INSERT INTO episode_libraries(episode_id,media_folder_id) VALUES($1,$2)", episode, folder)
	f := episodeCatalogRaceFixture{pool: pool, series: series, folder: folder, episode: episode}
	for i := range f.files {
		if err := pool.QueryRow(ctx, "INSERT INTO media_files(content_id,episode_id,media_folder_id,file_path,resolution) VALUES($1,$2,$3,$4,'720p') RETURNING id",
			series, episode, folder, fmt.Sprintf("%s-%d.mkv", prefix, i)).Scan(&f.files[i]); err != nil {
			t.Fatal(err)
		}
	}
	if key, codes := f.entry(t); key != "zulu" || fmt.Sprint(codes) != "[720p]" {
		t.Fatalf("seeded entry = %q %v, want zulu [720p]", key, codes)
	}
	return f
}

func (f episodeCatalogRaceFixture) entry(t *testing.T) (sortKey string, resolutionCodes []string) {
	t.Helper()
	if err := f.pool.QueryRow(t.Context(), "SELECT sort_key, resolution_codes FROM episode_catalog_entries WHERE episode_id = $1", f.episode).
		Scan(&sortKey, &resolutionCodes); err != nil {
		t.Fatal(err)
	}
	return sortKey, resolutionCodes
}

// begin opens a transaction and returns it with its backend pid.
func (f episodeCatalogRaceFixture) begin(t *testing.T) (pgx.Tx, int) {
	t.Helper()
	tx, err := f.pool.BeginTx(t.Context(), pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	var pid int
	if err := tx.QueryRow(t.Context(), "SELECT pg_backend_pid()").Scan(&pid); err != nil {
		t.Fatal(err)
	}
	return tx, pid
}

// updateBehind runs an update that must block behind the open
// transaction holder, and returns once it is waiting on holder's locks.
func (f episodeCatalogRaceFixture) updateBehind(t *testing.T, holder int, sql string, args ...any) <-chan error {
	t.Helper()
	done := make(chan error, 1)
	go func() {
		_, err := f.pool.Exec(t.Context(), sql, args...)
		done <- err
	}()
	for tick := time.Tick(10 * time.Millisecond); ; {
		var blocked bool
		if err := f.pool.QueryRow(t.Context(), "SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE $1 = ANY(pg_blocking_pids(pid)))", holder).Scan(&blocked); err != nil {
			t.Fatal(err)
		}
		if blocked {
			return done
		}
		select {
		case err := <-done:
			t.Fatalf("update finished while the other transaction was open (err = %v)", err)
		case <-tick:
		case <-t.Context().Done():
			t.Fatal(t.Context().Err())
		}
	}
}

func TestEpisodeSpanAtIntegerLimitPostgres(t *testing.T) {
	f := newEpisodeCatalogRaceFixture(t)
	tx, _ := f.begin(t)
	ctx := t.Context()
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := tx.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	next := f.episode + "-last"
	exec(`UPDATE episodes SET file_episode_number = 2147483640 WHERE content_id = $1`, f.episode)
	exec(`INSERT INTO episodes (content_id, series_id, season_number, episode_number, file_episode_number, title)
		VALUES ($1, $2, 1, 2, 2147483647, 'Last')`, next, f.series)
	exec(`INSERT INTO episode_libraries (episode_id, media_folder_id) VALUES ($1, $2)`, next, f.folder)
	exec(`UPDATE media_files SET multi_episode_start = 2147483640, multi_episode_end = 2147483647
		WHERE id = $1`, f.files[0])
	check := func(want bool) {
		t.Helper()
		var live, cached bool
		err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM (`+SpannedEpisodeIDsSQL("mf.id = $1")+`) s WHERE s.content_id = $2),
			EXISTS (SELECT 1 FROM episode_catalog_entries WHERE episode_id = $2 AND '720p' = ANY(resolution_codes))`,
			f.files[0], next).Scan(&live, &cached)
		if err != nil || live != want || cached != want {
			t.Fatalf("last episode live=%v cached=%v, want %v, err=%v", live, cached, want, err)
		}
	}
	check(true)
	exec(`UPDATE episodes SET file_episode_number = 2147483647 WHERE content_id = $1`, f.episode)
	check(false)
	// The next position is outside the integer range, so there is no
	// remaining span to record for this deletion.
	exec(`SAVEPOINT last_position`)
	exec(`DELETE FROM episodes WHERE content_id = $1`, f.episode)
	exec(`ROLLBACK TO last_position`)
	exec(`UPDATE episodes SET file_episode_number = 2147483640 WHERE content_id = $1`, f.episode)
	check(true)
	exec(`DELETE FROM episodes WHERE content_id = $1`, f.episode)
	exec(`SET CONSTRAINTS ALL IMMEDIATE`)
	check(false)
	var start, end int
	if err := tx.QueryRow(ctx, `SELECT span_start, span_end FROM episode_catalog_span_reconcile WHERE episode_id = $1`, f.episode).
		Scan(&start, &end); err != nil || start != 2147483641 || end != 2147483647 {
		t.Fatalf("deleted span = %d..%d, err=%v", start, end, err)
	}
}

// The old season loses coverage and the new season gains it. Either
// writer can have selected its refresh targets before seeing the other.
func TestEpisodeAnchorMoveConcurrentSpanPostgres(t *testing.T) {
	for _, first := range []string{"move", "file"} {
		t.Run(first+" first", func(t *testing.T) {
			f := newEpisodeCatalogRaceFixture(t)
			ctx := t.Context()
			oldID, newID := "a-"+f.series, "z-"+f.series
			if _, err := f.pool.Exec(ctx, `INSERT INTO episodes(content_id, series_id, season_number, episode_number, title)
				VALUES ($1,$3,1,2,'Old'), ($2,$3,2,2,'New')`, oldID, newID, f.series); err != nil {
				t.Fatal(err)
			}
			if _, err := f.pool.Exec(ctx, `INSERT INTO episode_libraries(episode_id, media_folder_id)
				VALUES ($1,$3), ($2,$3)`, oldID, newID, f.folder); err != nil {
				t.Fatal(err)
			}
			one := "UPDATE episodes SET file_season_number = 2, file_episode_number = 1 WHERE content_id = $1"
			oneArgs := []any{f.episode}
			two := `INSERT INTO media_files(content_id, episode_id, media_folder_id, file_path, bitrate,
				multi_episode_start, multi_episode_end) VALUES ($1,$2,$3,$1,2000,1,2)`
			twoArgs := []any{f.series, f.episode, f.folder}
			if first == "file" {
				one, two = two, one
				oneArgs, twoArgs = twoArgs, oneArgs
			}
			tx, pid := f.begin(t)
			if _, err := tx.Exec(ctx, one, oneArgs...); err != nil {
				t.Fatal(err)
			}
			done := f.updateBehind(t, pid, two, twoArgs...)
			if err := tx.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			if err := (&QueryExecutor{Pool: f.pool}).reconcileEpisodeCatalogSpans(ctx, f.folder); err != nil {
				t.Fatal(err)
			}
			for id, want := range map[string]int{oldID: 0, newID: 2000} {
				var got int
				if err := f.pool.QueryRow(ctx, "SELECT COALESCE(max_bitrate,0) FROM episode_catalog_entries WHERE episode_id=$1", id).Scan(&got); err != nil || got != want {
					t.Errorf("%s bitrate = %d, err = %v, want %d", id, got, err, want)
				}
			}
		})
	}
}

// A preview can discard a file's marker while its E02 position is empty.
// The edit moving E04 there needs to see the new span after its lock wait.
func TestEpisodePlacementAfterSpanCommitDB(t *testing.T) {
	for _, tc := range []struct {
		name, isolation string
		airDate         bool
	}{
		{"read committed", "read committed", false},
		{"repeatable read", "repeatable read", false},
		{"with air date", "repeatable read", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newEpisodeCatalogRaceFixture(t)
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			target, rival := f.series+"-target", f.series+"-rival"
			batchEquivExec(t, f.pool, `INSERT INTO media_item_libraries(content_id,media_folder_id) VALUES($1,$2)`, f.series, f.folder)
			batchEquivExec(t, f.pool, `INSERT INTO episodes(content_id,series_id,season_number,episode_number,title)
				VALUES($1,$3,1,4,'Alpha'),($2,$3,1,7,'Rival')`, target, rival, f.series)
			batchEquivExec(t, f.pool, `INSERT INTO episode_libraries(episode_id,media_folder_id) VALUES($1,$3),($2,$3)`, target, rival, f.folder)
			batchEquivExec(t, f.pool, `INSERT INTO media_files(content_id,episode_id,media_folder_id,file_path,bitrate)
				VALUES($1,$2,$4,$2,800),($1,$3,$4,$3,1000)`, f.series, target, rival, f.folder)
			cfg := f.pool.Config()
			cfg.ConnConfig.RuntimeParams["default_transaction_isolation"] = tc.isolation
			editor, err := pgxpool.NewWithConfig(ctx, cfg)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(editor.Close)
			gate, _ := f.begin(t)
			number, date := 2, "2001-01-02"
			edit := MetadataUpdate{EpisodeNumber: &number}
			lock, id := "SELECT 1 FROM episodes WHERE content_id=$1 FOR UPDATE", target
			if tc.airDate {
				edit.AirDate = &date
				lock, id = "SELECT 1 FROM media_items WHERE content_id=$1 FOR NO KEY UPDATE", f.series
			}
			if _, err := gate.Exec(ctx, lock, id); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { done <- NewEpisodeRepository(editor).UpdateMetadata(ctx, target, &edit) }()
			waitForLockWaiter(t, f.pool, gate.Conn().PgConn().PID())
			batchEquivExec(t, f.pool, `INSERT INTO media_files(content_id,episode_id,media_folder_id,file_path,bitrate,
				multi_episode_start,multi_episode_end) VALUES($1,$2,$3,$1,2000,1,2)`, f.series, f.episode, f.folder)
			var pending bool
			const hasMarker = `SELECT EXISTS (SELECT FROM episode_catalog_span_reconcile WHERE media_folder_id=$1)`
			if err := f.pool.QueryRow(ctx, hasMarker, f.folder).Scan(&pending); err != nil || !pending {
				t.Fatalf("expected pending span after file insert, err %v", err)
			}
			if err := (&QueryExecutor{Pool: f.pool}).reconcileEpisodeCatalogSpans(ctx, f.folder); err != nil {
				t.Fatal(err)
			}
			if err := f.pool.QueryRow(ctx, hasMarker, f.folder).Scan(&pending); err != nil || pending {
				t.Fatalf("pending before move = %t, err %v", pending, err)
			}
			if err := gate.Rollback(ctx); err != nil {
				t.Fatal(err)
			}
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			var live int
			if err := f.pool.QueryRow(ctx, "SELECT max(bitrate) FROM episode_serving_files($1,$2)", target, f.folder).Scan(&live); err != nil || live != 2000 {
				t.Fatalf("moved episode live bitrate = %d, want 2000, err %v", live, err)
			}
			f.checkBitratePages(ctx, t)
		})
	}
}

// Restoring a missing E01-E02 file refreshes E02 first by ID. Without an
// E01 entry in this library the refresh must then update E01 itself. A move
// must not hold E01 while waiting behind the restore on E02.
func TestEpisodePlacementDuringSharedFileRestoreDB(t *testing.T) {
	for _, setup := range []string{"one library", "two libraries", "missing covered entry"} {
		t.Run(setup, func(t *testing.T) {
			f := newEpisodeCatalogRaceFixture(t)
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			exec := func(sql string, args ...any) {
				t.Helper()
				if _, err := f.pool.Exec(ctx, sql, args...); err != nil {
					t.Fatal(err)
				}
			}
			covered := "a-" + f.series
			exec(`DELETE FROM media_files WHERE episode_id=$1`, f.episode)
			exec(`DELETE FROM episode_libraries WHERE episode_id=$1`, f.episode)
			exec(`INSERT INTO episodes(content_id,series_id,season_number,episode_number,title) VALUES($1,$2,1,2,'Two')`, covered, f.series)
			exec(`INSERT INTO media_item_libraries(content_id,media_folder_id) VALUES($1,$2)`, f.series, f.folder)
			if setup == "two libraries" {
				var other int
				if err := f.pool.QueryRow(ctx, `INSERT INTO media_folders(type,name,enabled) VALUES('series',$1,true) RETURNING id`, f.series).Scan(&other); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _, _ = f.pool.Exec(context.Background(), "DELETE FROM media_folders WHERE id=$1", other) })
				exec(`INSERT INTO media_item_libraries(content_id,media_folder_id) VALUES($1,$2)`, f.series, other)
				exec(`INSERT INTO episode_libraries(episode_id,media_folder_id) VALUES($1,$3),($2,$3)`, f.episode, covered, other)
				exec(`INSERT INTO media_files(content_id,episode_id,media_folder_id,file_path,bitrate)
					VALUES($1,$2,$3,$1||'/other/1',500)`, f.series, f.episode, other)
				// The shared file only serves the first folder. The move
				// must finish even while the other E02 entry is busy.
				unrelated, _ := f.begin(t)
				tag, err := unrelated.Exec(ctx, `SELECT 1 FROM episode_catalog_entries
					WHERE episode_id=$1 AND media_folder_id=$2 FOR UPDATE`, covered, other)
				if err != nil || tag.RowsAffected() != 1 {
					t.Fatalf("unrelated entry: %v, err %v", tag, err)
				}
			}
			lock := "SELECT 1 FROM episode_catalog_entries WHERE episode_id=$1 AND media_folder_id=$2 FOR UPDATE"
			lockArgs := []any{covered, f.folder}
			if setup == "missing covered entry" {
				lock = "SELECT 1 FROM episodes WHERE content_id=$1 FOR UPDATE"
				lockArgs = []any{covered}
			} else {
				exec(`INSERT INTO episode_libraries(episode_id,media_folder_id) VALUES($1,$2)`, covered, f.folder)
				exec(`INSERT INTO media_files(content_id,episode_id,media_folder_id,file_path,bitrate)
					VALUES($1,$2,$3,$1||'/2',800)`, f.series, covered, f.folder)
			}
			var fileID int
			if err := f.pool.QueryRow(ctx, `INSERT INTO media_files(content_id,episode_id,media_folder_id,file_path,bitrate,
				multi_episode_start,multi_episode_end,missing_since) VALUES($1,$2,$3,$1||'/S01E01-E02.mkv',2000,1,2,now()) RETURNING id`,
				f.series, f.episode, f.folder).Scan(&fileID); err != nil {
				t.Fatal(err)
			}
			gate, _ := f.begin(t)
			if tag, err := gate.Exec(ctx, lock, lockArgs...); err != nil || tag.RowsAffected() != 1 {
				t.Fatalf("gate: %v, err %v", tag, err)
			}
			restored, edited := make(chan error, 1), make(chan error, 1)
			go func() {
				_, err := f.pool.Exec(ctx, "UPDATE media_files SET missing_since=NULL WHERE id=$1", fileID)
				restored <- err
			}()
			// In the two-library case the unrelated lock, gate, restore and
			// move use all four connections. Observe both waits on the gate.
			restorer := waitForLockWaiter(t, gate, gate.Conn().PgConn().PID())
			go func() {
				four := 4
				edited <- NewEpisodeRepository(f.pool).UpdateMetadata(ctx, f.episode, &MetadataUpdate{EpisodeNumber: &four})
			}()
			waitForLockWaiter(t, gate, restorer)
			if err := gate.Rollback(ctx); err != nil {
				t.Fatal(err)
			}
			if restoreErr, editErr := <-restored, <-edited; restoreErr != nil || editErr != nil {
				t.Fatalf("restore = %v, move = %v", restoreErr, editErr)
			}
			var moved bool
			if err := f.pool.QueryRow(ctx, `SELECT e.episode_number=4 AND mf.missing_since IS NULL
				FROM media_files mf JOIN episodes e ON e.content_id=mf.episode_id WHERE mf.id=$1`, fileID).Scan(&moved); err != nil || !moved {
				t.Fatalf("expected restored file and moved anchor, err %v", err)
			}
			f.checkBitratePages(ctx, t)
		})
	}
}

// E08 is within ten positions of both E01 and E04, but the file ends
// at E02. A placement-only save needs neither E08 nor the parent series.
func TestEpisodePlacementIgnoresUnrelatedLocksDB(t *testing.T) {
	f := newEpisodeCatalogRaceFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	other := f.series + "-eight"
	if _, err := f.pool.Exec(ctx, `INSERT INTO episodes(content_id,series_id,season_number,episode_number,title)
		VALUES($1,$2,1,8,'Eight')`, other, f.series); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(ctx, `INSERT INTO episode_libraries(episode_id,media_folder_id) VALUES($1,$2)`, other, f.folder); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(ctx, `UPDATE media_files SET multi_episode_start=1,multi_episode_end=2 WHERE id=$1`, f.files[0]); err != nil {
		t.Fatal(err)
	}
	held, _ := f.begin(t)
	tag, err := held.Exec(ctx, `SELECT 1 FROM media_items m JOIN episodes e ON e.series_id=m.content_id
		JOIN episode_catalog_entries c ON c.episode_id=e.content_id WHERE e.content_id=$1 FOR UPDATE`, other)
	if err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("unrelated locks: %v, err %v", tag, err)
	}
	four := 4
	if err := NewEpisodeRepository(f.pool).UpdateMetadata(ctx, f.episode, &MetadataUpdate{EpisodeNumber: &four}); err != nil {
		t.Fatal(err)
	}
}

// An admin removes a library path while another corrects the episode number
// of its shared file. Episode 2 sorts before the anchor by ID, so the edit
// can refresh it with the uncommitted deletion still invisible.
func TestEpisodeEditDuringLibraryFileRemovalDB(t *testing.T) {
	f := newEpisodeCatalogRaceFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := f.pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	covered, other := "a-"+f.series, "z-"+f.series
	exec("INSERT INTO media_item_libraries(content_id, media_folder_id) VALUES ($1,$2)", f.series, f.folder)
	exec("UPDATE episodes SET episode_number = 21 WHERE content_id = $1", f.episode)
	exec(`INSERT INTO episodes(content_id, series_id, season_number, episode_number, title)
		VALUES ($1,$3,1,2,'Two'), ($2,$3,1,8,'Eight')`, covered, other, f.series)
	exec("INSERT INTO episode_libraries(episode_id, media_folder_id) VALUES ($1,$3), ($2,$3)", covered, other, f.folder)
	exec(`INSERT INTO media_files(content_id, episode_id, media_folder_id, file_path, bitrate)
		VALUES ($1,$2,$4,$1||'/2.mkv',800), ($1,$3,$4,$1||'/8.mkv',1000)`, f.series, covered, other, f.folder)
	path := "/" + f.series + "-removed/S01E01-E02.mkv"
	var fileID int
	if err := f.pool.QueryRow(ctx, `INSERT INTO media_files(content_id, episode_id, media_folder_id,
		file_path, bitrate, multi_episode_start, multi_episode_end) VALUES ($1,$2,$3,$4,2000,1,2) RETURNING id`,
		f.series, f.episode, f.folder, path).Scan(&fileID); err != nil {
		t.Fatal(err)
	}

	// Queue both production writers on the same entry, removal first.
	gate, _ := f.begin(t)
	if _, err := gate.Exec(ctx, "SELECT 1 FROM episode_catalog_entries WHERE episode_id = $1 FOR UPDATE", f.episode); err != nil {
		t.Fatal(err)
	}
	removed, edited := make(chan error, 1), make(chan error, 1)
	go func() {
		n, err := RemoveLibraryFiles(ctx, f.pool, f.folder, []int{fileID}, " AND file_path = $2", path)
		if err == nil && n != 1 {
			err = fmt.Errorf("removed %d files, want 1", n)
		}
		removed <- err
	}()
	remover := waitForLockWaiter(t, f.pool, gate.Conn().PgConn().PID())
	go func() {
		one := 1
		edited <- NewEpisodeRepository(f.pool).UpdateMetadata(ctx, f.episode, &MetadataUpdate{EpisodeNumber: &one})
	}()
	waitForLockWaiter(t, f.pool, remover)
	if err := gate.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if removeErr, editErr := <-removed, <-edited; removeErr != nil || editErr != nil {
		t.Fatalf("remove = %v, edit = %v", removeErr, editErr)
	}
	ex := &QueryExecutor{Pool: f.pool, Scope: "episode"}
	def := QueryDefinition{MediaScope: "episode", LibraryIDs: []int{f.folder}, Sort: QuerySort{Field: "bitrate", Order: "desc"}}
	for i := range 2 {
		items, total, more, err := ex.PreviewPage(ctx, def, AccessFilter{AllowedLibraryIDs: []int{f.folder}}, 2, 0, true)
		if err != nil || total != 3 || !more || len(items) != 2 || items[0].ContentID != other || items[1].ContentID != covered {
			t.Errorf("preview %d: want Eight then Two, total %d, more %t, err %v", i, total, more, err)
		}
		var cached, live int
		if err := f.pool.QueryRow(ctx, `SELECT max_bitrate, (SELECT max(bitrate) FROM episode_serving_files($1,$2))
			FROM episode_catalog_entries WHERE episode_id=$1 AND media_folder_id=$2`, covered, f.folder).Scan(&cached, &live); err != nil || cached != 800 || live != cached {
			t.Errorf("preview %d: cached %d, live %d, err %v, want 800", i, cached, live, err)
		}
	}
}

// The file writer cannot see the newly covered episode until creation
// commits. A preview in between can consume the file writer's only marker.
func TestEpisodeCreationDuringSpanRestorePostgres(t *testing.T) {
	f := newEpisodeCatalogRaceFixture(t)
	ctx := t.Context()
	if _, err := f.pool.Exec(ctx, `INSERT INTO media_files(content_id, episode_id, media_folder_id,
		file_path, bitrate, multi_episode_start, multi_episode_end, missing_since)
		VALUES ($1,$2,$3,$1,2000,1,2,now())`, f.series, f.episode, f.folder); err != nil {
		t.Fatal(err)
	}
	ex := &QueryExecutor{Pool: f.pool}
	if err := ex.reconcileEpisodeCatalogSpans(ctx, f.folder); err != nil {
		t.Fatal(err)
	}
	tx, _ := f.begin(t)
	target := f.series + "-new"
	if _, err := tx.Exec(ctx, `INSERT INTO episodes(content_id, series_id, season_number, episode_number, title)
		VALUES ($1,$2,1,2,'Two')`, target, f.series); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, "INSERT INTO episode_libraries(episode_id, media_folder_id) VALUES ($1,$2)", target, f.folder); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(ctx, "UPDATE media_files SET missing_since = NULL WHERE file_path = $1", f.series); err != nil {
		t.Fatal(err)
	}
	if err := ex.reconcileEpisodeCatalogSpans(ctx, f.folder); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := ex.reconcileEpisodeCatalogSpans(ctx, f.folder); err != nil {
		t.Fatal(err)
	}
	var got int
	if err := f.pool.QueryRow(ctx, "SELECT COALESCE(max_bitrate,0) FROM episode_catalog_entries WHERE episode_id=$1", target).Scan(&got); err != nil || got != 2000 {
		t.Fatalf("new episode bitrate = %d, err = %v, want 2000", got, err)
	}
}

// checkBitratePages compares two consecutive descending bitrate pages with
// the live serving files, then checks that no stored bitrate is left behind.
func (f episodeCatalogRaceFixture) checkBitratePages(ctx context.Context, t *testing.T) {
	t.Helper()
	const live = "(SELECT max(bitrate) FROM episode_serving_files(c.episode_id, c.media_folder_id))"
	ex := &QueryExecutor{Pool: f.pool, Scope: "episode"}
	def := QueryDefinition{MediaScope: "episode", LibraryIDs: []int{f.folder}, Sort: QuerySort{Field: "bitrate", Order: "desc"}}
	for i := range 2 {
		items, _, _, err := ex.PreviewPage(ctx, def, AccessFilter{AllowedLibraryIDs: []int{f.folder}}, 2, 0, true)
		if err != nil {
			t.Fatal(err)
		}
		var want []string
		if err := f.pool.QueryRow(ctx, `SELECT ARRAY(SELECT c.episode_id FROM episode_catalog_entries c WHERE c.media_folder_id = $1
			ORDER BY `+live+` DESC NULLS LAST, c.sort_key, c.episode_id LIMIT 2)`, f.folder).Scan(&want); err != nil {
			t.Fatal(err)
		}
		if got := contentIDs(items); !slices.Equal(got, want) {
			t.Errorf("preview %d = %v, want %v", i, got, want)
		}
	}
	var stale []string
	if err := f.pool.QueryRow(ctx, `SELECT ARRAY(SELECT c.episode_id FROM episode_catalog_entries c
		WHERE c.media_folder_id = $1 AND c.max_bitrate IS DISTINCT FROM `+live+`)`, f.folder).Scan(&stale); err != nil {
		t.Fatal(err)
	}
	if len(stale) != 0 {
		t.Errorf("stored bitrate differs from the live files for %v", stale)
	}
}

// A scan links a hidden episode through a shared file while an admin gives an
// episode with no membership the same number. Neither writer can see the
// other's change, and the listed episode has no membership to refresh.
func TestEpisodeCorrectionDuringMembershipScanDB(t *testing.T) {
	const span = `INSERT INTO media_files(content_id, episode_id, media_folder_id, file_path, bitrate,
		multi_episode_start, multi_episode_end) VALUES ($1,$2,$3,'/'||$1||'/S01E01-E02.mkv',2000,1,2)`
	for _, order := range []string{"scan first", "correction first", "link commits last", "file arrives during commit"} {
		t.Run(order, func(t *testing.T) {
			f := newEpisodeCatalogRaceFixture(t)
			ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
			defer cancel()
			exec := func(sql string, args ...any) {
				t.Helper()
				if _, err := f.pool.Exec(ctx, sql, args...); err != nil {
					t.Fatal(err)
				}
			}
			hidden, listed, other := f.series+"-hidden", f.series+"-listed", f.series+"-other"
			exec("INSERT INTO media_item_libraries(content_id, media_folder_id) VALUES ($1,$2)", f.series, f.folder)
			exec(`INSERT INTO episodes(content_id, series_id, season_number, episode_number,
				file_season_number, file_episode_number, title, unlisted, metadata_source)
				VALUES ($1,$4,1,102,1,2,'Hidden',true,'tvdb'), ($2,$4,1,9,NULL,NULL,'Listed',false,'tvdb'),
				($3,$4,1,8,NULL,NULL,'Other',false,'tvdb')`, hidden, listed, other, f.series)
			exec("INSERT INTO episode_libraries(episode_id, media_folder_id) VALUES ($1,$2)", other, f.folder)
			exec(`INSERT INTO media_files(content_id, episode_id, media_folder_id, file_path, bitrate)
				VALUES ($1,$2,$3,'/'||$1||'/S01E08.mkv',1000)`, f.series, other, f.folder)
			spanArgs := []any{f.series, f.episode, f.folder}
			if order == "file arrives during commit" {
				// Nothing at episode 2 hints that the new episode needs a check.
				exec("DELETE FROM episodes WHERE content_id = $1", hidden)
			} else {
				exec(span, spanArgs...)
			}
			f.checkBitratePages(ctx, t)

			scan := func() error {
				_, err := NewEpisodeLibraryRepository(f.pool).ReconcileFolderMembership(ctx, f.folder)
				return err
			}
			two, air := 2, "2020-01-02"
			correction := MetadataUpdate{EpisodeNumber: &two}
			correct := func() error {
				return NewEpisodeRepository(f.pool).UpdateMetadata(ctx, listed, &correction)
			}
			switch order {
			case "scan first", "correction first":
				// An air date also locks the series, so both writers queue on it.
				correction.AirDate = &air
				first, second := scan, correct
				if order == "correction first" {
					first, second = correct, scan
				}
				gate, pid := f.begin(t)
				if _, err := gate.Exec(ctx, "SELECT 1 FROM media_items WHERE content_id = $1 FOR UPDATE", f.series); err != nil {
					t.Fatal(err)
				}
				firstDone, secondDone := make(chan error, 1), make(chan error, 1)
				go func() { firstDone <- first() }()
				waiter := waitForLockWaiter(t, f.pool, uint32(pid))
				go func() { secondDone <- second() }()
				waitForLockWaiter(t, f.pool, waiter)
				if err := gate.Rollback(ctx); err != nil {
					t.Fatal(err)
				}
				if err := errors.Join(<-firstDone, <-secondDone); err != nil {
					t.Fatal(err)
				}
			default:
				tx, _ := f.begin(t)
				write := func(sql string, args ...any) {
					t.Helper()
					if _, err := tx.Exec(ctx, sql, args...); err != nil {
						t.Fatal(err)
					}
				}
				if order == "link commits last" {
					write(restoreEpisodeLink, hidden, f.folder)
					if err := correct(); err != nil {
						t.Fatal(err)
					}
				} else {
					// Run a new episode's commit-time check but hold the commit
					// open. A preview must then keep the new file's marker.
					created := f.series + "-new"
					write(`INSERT INTO episodes(content_id, series_id, season_number, episode_number, title)
						VALUES ($1,$2,1,2,'New')`, created, f.series)
					write(restoreEpisodeLink, created, f.folder)
					write("SET CONSTRAINTS ALL IMMEDIATE")
					exec(span, spanArgs...)
				}
				f.checkBitratePages(ctx, t)
				if err := tx.Commit(ctx); err != nil {
					t.Fatal(err)
				}
			}
			f.checkBitratePages(ctx, t)
		})
	}
}

func TestEpisodeListingConcurrentSpanPostgres(t *testing.T) {
	for _, change := range []string{"relist", "delete", "insert during parking", "delete during parking", "insert during move", "delete during move"} {
		t.Run(change, func(t *testing.T) {
			f := newEpisodeCatalogRaceFixture(t)
			ctx := t.Context()
			series, folder := f.series, f.folder
			exec := func(sql string, args ...any) {
				t.Helper()
				if _, err := f.pool.Exec(ctx, sql, args...); err != nil {
					t.Fatal(err)
				}
			}
			add := func(id string, number int, parked bool) {
				t.Helper()
				exec(`INSERT INTO episodes(content_id, series_id, season_number, episode_number,
					file_season_number, file_episode_number, unlisted, metadata_source, title)
					VALUES($1, $2, 1, $3, 1, 2, $4, 'provider', $1)`, id, series, number, parked)
				exec("INSERT INTO episode_libraries(episode_id, media_folder_id) VALUES($1, $2)", id, folder)
			}
			drain := func() {
				t.Helper()
				if err := (&QueryExecutor{Pool: f.pool}).reconcileEpisodeCatalogSpans(ctx, folder); err != nil {
					t.Fatal(err)
				}
			}
			const span = `INSERT INTO media_files(content_id, episode_id, media_folder_id, file_path,
				bitrate, multi_episode_start, multi_episode_end) VALUES($1, $2, $3, $1, 2000, 1, 2)`
			target, rival := series+"-m", series+"-z"
			want := 2000
			moving := change == "insert during move" || change == "delete during move"
			add(target, 2, moving || change == "relist" || change == "delete")
			switch change {
			case "relist":
				drain()
				tx, _ := f.begin(t)
				if _, err := tx.Exec(ctx, "UPDATE episodes SET unlisted = false WHERE content_id = $1", target); err != nil {
					t.Fatal(err)
				}
				// Neither writer was visible at relist time. A preview can
				// consume both markers while the target still looks parked.
				exec(span, series, f.episode, folder)
				add(rival, 3, false)
				drain()
				if err := tx.Commit(ctx); err != nil {
					t.Fatal(err)
				}
			case "delete":
				gateID := series + "-q"
				add(gateID, 4, true)
				add(rival, 3, false)
				drain()
				gate, pid := f.begin(t)
				if _, err := gate.Exec(ctx, "SELECT 1 FROM episode_catalog_entries WHERE episode_id = $1 FOR UPDATE", gateID); err != nil {
					t.Fatal(err)
				}
				// The file writer holds m and will need z after q. Deleting
				// z must not wait on m while holding z's entry.
				done := f.updateBehind(t, pid, span, series, f.episode, folder)
				deleteCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
				_, deleteErr := f.pool.Exec(deleteCtx, "DELETE FROM episodes WHERE content_id = $1", rival)
				cancel()
				if err := gate.Rollback(ctx); err != nil {
					t.Fatal(err)
				}
				if err := <-done; err != nil || deleteErr != nil {
					t.Fatalf("insert span = %v, delete rival = %v", err, deleteErr)
				}
			case "insert during parking", "delete during parking", "insert during move", "delete during move":
				if moving {
					exec("UPDATE episodes SET file_episode_number = 22 WHERE content_id = $1", target)
				}
				exec(span, series, f.episode, folder)
				insert := change == "insert during parking" || change == "insert during move"
				if !insert {
					add(rival, 3, false)
				}
				drain()
				tx, _ := f.begin(t)
				if insert {
					want = 0
					if _, err := tx.Exec(ctx, `INSERT INTO episodes(content_id, series_id, season_number,
						episode_number, file_episode_number) VALUES($1, $2, 1, 3, 2)`, rival, series); err != nil {
						t.Fatal(err)
					}
				} else if _, err := tx.Exec(ctx, "DELETE FROM episodes WHERE content_id = $1", rival); err != nil {
					t.Fatal(err)
				}
				// The target was listed or parked elsewhere when the rival
				// changed. A preview runs before the rival commits. It keeps the
				// target's marker while an open delete holds the rival's entry.
				if moving {
					exec("UPDATE episodes SET file_episode_number = 2 WHERE content_id = $1", target)
				} else {
					exec("UPDATE episodes SET unlisted = true WHERE content_id = $1", target)
				}
				if err := (&QueryExecutor{Pool: f.pool}).reconcileEpisodeCatalogSpans(ctx, folder); err != nil && (insert || !isLockNotAvailable(err)) {
					t.Fatal(err)
				}
				if err := tx.Commit(ctx); err != nil {
					t.Fatal(err)
				}
			}
			drain()
			var bitrate int
			if err := f.pool.QueryRow(ctx, "SELECT COALESCE(max_bitrate, 0) FROM episode_catalog_entries WHERE episode_id = $1", target).Scan(&bitrate); err != nil || bitrate != want {
				t.Fatalf("cached bitrate = %d, err = %v, want %d", bitrate, err, want)
			}
		})
	}
}

type stallSpanRefresh struct{ seen bool }

func (tr *stallSpanRefresh) TraceQueryStart(ctx context.Context, _ *pgx.Conn, query pgx.TraceQueryStartData) context.Context {
	if query.SQL == "SELECT public.refresh_episode_catalog_entry($1, $2)" {
		tr.seen = true
		<-ctx.Done()
	}
	return ctx
}

func (*stallSpanRefresh) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// Run a competing write after the cleanup commits, before PreviewPage
// takes the snapshot that will determine the page.
type afterSpanCleanup struct{ write func() }

func (*afterSpanCleanup) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	return ctx
}

func (tr *afterSpanCleanup) TraceQueryEnd(_ context.Context, _ *pgx.Conn, data pgx.TraceQueryEndData) {
	if data.CommandTag.String() == "COMMIT" && tr.write != nil {
		tr.write()
		tr.write = nil
	}
}

func TestEpisodeFileSortAfterMarkerCleanupPostgres(t *testing.T) {
	f := newEpisodeCatalogRaceFixture(t)
	ctx := t.Context()
	a, b := f.series+"-a", f.series+"-b"
	batchEquivExec(t, f.pool, `INSERT INTO media_item_libraries(content_id, media_folder_id) VALUES($1,$2)`, f.series, f.folder)
	batchEquivExec(t, f.pool, `INSERT INTO episodes(content_id, series_id, season_number, episode_number,
		file_episode_number, metadata_source, title) VALUES
		($1,$3,1,2,2,'provider','Bravo'), ($2,$3,1,3,2,'provider','Charlie')`, a, b, f.series)
	batchEquivExec(t, f.pool, `INSERT INTO episode_libraries(episode_id, media_folder_id) VALUES($1,$3),($2,$3)`, a, b, f.folder)
	batchEquivExec(t, f.pool, `UPDATE media_files SET multi_episode_start=1, multi_episode_end=2, bitrate=2000 WHERE id=$1`, f.files[0])

	// All three initially share the bitrate, so Bravo and Charlie beat
	// Zulu. Parking Bravo leaves its cached bitrate pending repair.
	// Renaming Charlie makes a stale page distinguishable from both
	// valid snapshots, even if the old page were otherwise unchanged.
	tr := &afterSpanCleanup{write: func() {
		var pending bool
		if err := f.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM episode_catalog_span_reconcile
			WHERE media_folder_id=$1)`, f.folder).Scan(&pending); err != nil || pending {
			t.Fatalf("expected cleanup before edit, pending = %t, err = %v", pending, err)
		}
		batchEquivExec(t, f.pool, `UPDATE episodes SET unlisted = content_id = $1,
			title = CASE WHEN content_id = $2 THEN 'Alpha' ELSE title END
			WHERE content_id IN ($1,$2)`, a, b)
	}}
	ex := QueryExecutor{Pool: searchOptimizationPool(t, tr), Scope: "episode"}
	def := QueryDefinition{MediaScope: "episode", LibraryIDs: []int{f.folder}, Sort: QuerySort{Field: "bitrate", Order: "desc"}}
	for i := range 2 {
		items, total, more, err := ex.PreviewPage(ctx, def, AccessFilter{AllowedLibraryIDs: []int{f.folder}}, 2, 0, true)
		if tr.write != nil {
			t.Fatal("preview did not commit cleanup")
		}
		var ids []string
		for _, item := range items {
			ids = append(ids, item.ContentID)
		}
		if err != nil || total != 3 || !more || !slices.Equal(ids, []string{b, f.episode}) {
			t.Errorf("page %d: got %v, total %d, more %t, err %v, want rival and anchor of three", i, ids, total, more, err)
		}
	}
}

// Two transactions that change different files of one episode, one of which
// then edits the episode, both commit, and the entry reflects both files and
// the edit. Refreshes that only share-locked the episode deadlocked here, and
// refreshes that locked nothing kept the first file's old resolution.
func TestEpisodeCatalogRefreshSerializesFileChangesPostgres(t *testing.T) {
	f := newEpisodeCatalogRaceFixture(t)
	ctx := t.Context()
	scan, pid := f.begin(t)
	if _, err := scan.Exec(ctx, "UPDATE media_files SET resolution = '1080p' WHERE id = $1", f.files[0]); err != nil {
		t.Fatal(err)
	}
	other := f.updateBehind(t, pid, "UPDATE media_files SET resolution = $1 WHERE id = $2", "2160p", f.files[1])
	if _, err := scan.Exec(ctx, "UPDATE episodes SET title = 'Bravo' WHERE content_id = $1", f.episode); err != nil {
		t.Fatalf("episode edit after the file update: %v", err)
	}
	if err := scan.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-other; err != nil {
		t.Fatalf("other file update: %v", err)
	}
	if key, codes := f.entry(t); key != "bravo" || fmt.Sprint(codes) != "[1080p 2160p]" {
		t.Fatalf("entry after both file changes and the edit = %q %v, want bravo [1080p 2160p]", key, codes)
	}
}

func (f episodeCatalogRaceFixture) removeLink(t *testing.T) int {
	t.Helper()
	var folder int
	if err := f.pool.QueryRow(t.Context(), "DELETE FROM episode_libraries WHERE episode_id=$1 RETURNING media_folder_id", f.episode).Scan(&folder); err != nil {
		t.Fatal(err)
	}
	return folder
}

const restoreEpisodeLink = "INSERT INTO episode_libraries(episode_id,media_folder_id) VALUES($1,$2) ON CONFLICT DO NOTHING"

// A fixed snapshot taken before the other writer commits must either
// produce the right keys or fail with 40001 so the transaction can retry.
func (f episodeCatalogRaceFixture) editWithOlderSnapshot(t *testing.T, first pgx.Tx, sql string, args ...any) {
	t.Helper()
	ctx := t.Context()
	err := pgx.BeginTxFunc(ctx, f.pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead}, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT pg_current_snapshot()"); err != nil {
			return err
		}
		if err := first.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		_, err := tx.Exec(ctx, sql, args...)
		return err
	})
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok && pgErr.Code == "40001" {
		_, err = f.pool.Exec(ctx, sql, args...)
	}
	if err != nil {
		t.Fatal(err)
	}
}

// A file or series edit can see neither a new membership nor its entry
// until the restore commits. Both edits must reach the new cursor keys.
func TestEpisodeFileSortDuringMembershipRestorePostgres(t *testing.T) {
	const fileEdit = `UPDATE media_files SET bitrate=3000, resolution='2160p'
		WHERE id=(SELECT MAX(id) FROM media_files WHERE episode_id=$1)`
	const seriesEdit = "UPDATE media_items SET year=2002 WHERE content_id=(SELECT series_id FROM episodes WHERE content_id=$1)"
	for _, tc := range []struct{ name, edit, olderSnapshot string }{
		{"file", fileEdit, ""},
		{"series", seriesEdit, ""},
		{"file with older snapshot", fileEdit, "edit"},
		{"series with older snapshot", seriesEdit, "edit"},
		{"restore with older snapshot", fileEdit, "restore"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newEpisodeCatalogRaceFixture(t)
			ctx := t.Context()
			folder := f.removeLink(t)
			first, pid := f.begin(t)
			firstSQL, firstArgs := restoreEpisodeLink, []any{f.episode, folder}
			secondSQL, secondArgs := tc.edit, []any{f.episode}
			if tc.olderSnapshot == "restore" {
				firstSQL, secondSQL = secondSQL, firstSQL
				firstArgs, secondArgs = secondArgs, firstArgs
			}
			if _, err := first.Exec(ctx, firstSQL, firstArgs...); err != nil {
				t.Fatal(err)
			}
			if tc.olderSnapshot != "" {
				f.editWithOlderSnapshot(t, first, secondSQL, secondArgs...)
			} else {
				done := f.updateBehind(t, pid, secondSQL, secondArgs...)
				if err := first.Commit(ctx); err != nil {
					t.Fatal(err)
				}
				if err := <-done; err != nil {
					t.Fatal(err)
				}
			}
			var matches bool
			if err := f.pool.QueryRow(ctx, `
				SELECT ece.year = si.year AND
					(CASE WHEN file_sort_override THEN direct_bitrate ELSE max_bitrate END) IS NOT DISTINCT FROM mf.bitrate AND
					(CASE WHEN file_sort_override THEN direct_resolution_rank ELSE max_resolution_rank END) = episode_catalog_resolution_rank(mf.resolution)
				FROM episode_catalog_entries ece
				JOIN media_items si ON si.content_id = ece.series_id
				JOIN media_files mf USING (episode_id, media_folder_id)
				WHERE ece.episode_id = $1 AND mf.id = $2`, f.episode, f.files[1]).Scan(&matches); err != nil {
				t.Fatal(err)
			}
			if !matches {
				t.Fatal("restored episode sort keys or year differ from committed inputs")
			}
		})
	}
}

// A file writer can add the membership itself after a second writer
// starts restoring it. Neither should wait for a key the other holds.
func TestEpisodeFileSortConcurrentFirstLinkPostgres(t *testing.T) {
	f := newEpisodeCatalogRaceFixture(t)
	ctx := t.Context()
	folder := f.removeLink(t)
	writer, pid := f.begin(t)
	if _, err := writer.Exec(ctx, "UPDATE media_files SET bitrate=3000 WHERE id=$1", f.files[0]); err != nil {
		t.Fatal(err)
	}
	other := f.updateBehind(t, pid, restoreEpisodeLink, f.episode, folder)
	if _, err := writer.Exec(ctx, restoreEpisodeLink, f.episode, folder); err != nil {
		t.Fatal(err)
	}
	if err := writer.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-other; err != nil {
		t.Fatal(err)
	}
}

// The restore consumes all held dates, even when only one file supplies
// the oldest date. An edit can already own the other file before its
// refresh needs the episode.
func TestEpisodeFileSortHeldDateRestorePostgres(t *testing.T) {
	t.Run("edit", func(t *testing.T) { testHeldDateRestore(t, false) })
	t.Run("edit and link", func(t *testing.T) { testHeldDateRestore(t, true) })
}

func testHeldDateRestore(t *testing.T, linkFromWriter bool) {
	f := newEpisodeCatalogRaceFixture(t)
	ctx := t.Context()
	if _, err := f.pool.Exec(ctx, "UPDATE media_files SET missing_since=now() WHERE episode_id=$1", f.episode); err != nil {
		t.Fatal(err)
	}
	folder := f.removeLink(t)
	if _, err := f.pool.Exec(ctx, "UPDATE media_files SET missing_since=NULL WHERE episode_id=$1", f.episode); err != nil {
		t.Fatal(err)
	}
	writer, pid := f.begin(t)
	var held time.Time
	if err := writer.QueryRow(ctx, "SELECT held_episode_first_seen_at FROM media_files WHERE id=$1 FOR NO KEY UPDATE", f.files[1]).Scan(&held); err != nil {
		t.Fatal(err)
	}
	other := f.updateBehind(t, pid, restoreEpisodeLink, f.episode, folder)
	if _, err := writer.Exec(ctx, "UPDATE media_files SET bitrate=3000 WHERE id=$1", f.files[1]); err != nil {
		t.Fatal(err)
	}
	if linkFromWriter {
		if _, err := writer.Exec(ctx, restoreEpisodeLink, f.episode, folder); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-other; err != nil {
		t.Fatal(err)
	}
	var ok bool
	if err := f.pool.QueryRow(ctx, `
		SELECT el.first_seen_at = $2 AND c.max_bitrate = 3000 AND NOT EXISTS (
			SELECT 1 FROM media_files WHERE episode_id=$1 AND held_episode_first_seen_at IS NOT NULL)
		FROM episode_libraries el JOIN episode_catalog_entries c USING (episode_id, media_folder_id)
		WHERE el.episode_id=$1`, f.episode, held).Scan(&ok); err != nil || !ok {
		t.Fatalf("restore lost the held date or the committed bitrate: %v", err)
	}
}

// Changing the middle bitrate leaves both extrema unchanged. A writer with
// an older snapshot then lowers the maximum below that new middle value.
func TestEpisodeFileSortUnchangedExtremaPostgres(t *testing.T) {
	f := newEpisodeCatalogRaceFixture(t)
	ctx := t.Context()
	if _, err := f.pool.Exec(ctx, `
		UPDATE media_files SET bitrate = CASE WHEN id = $1 THEN 1000 ELSE 3000 END
		WHERE episode_id = $2`, f.files[0], f.episode); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(ctx, `
		INSERT INTO media_files(content_id, episode_id, media_folder_id, file_path, resolution, bitrate)
		SELECT content_id, episode_id, media_folder_id, file_path || '.low.mkv', resolution, 500
		FROM media_files WHERE id = $1`, f.files[0]); err != nil {
		t.Fatal(err)
	}

	middle, _ := f.begin(t)
	if _, err := middle.Exec(ctx, "UPDATE media_files SET bitrate=2000 WHERE id=$1", f.files[0]); err != nil {
		t.Fatal(err)
	}
	f.editWithOlderSnapshot(t, middle, "UPDATE media_files SET bitrate=1500 WHERE id=$1", f.files[1])

	var stored, live int
	if err := f.pool.QueryRow(ctx, `
		SELECT CASE WHEN file_sort_override THEN direct_bitrate ELSE max_bitrate END,
		       (SELECT max(bitrate) FROM media_files WHERE episode_id=$1 AND missing_since IS NULL)
		FROM episode_catalog_entries WHERE episode_id=$1`, f.episode).Scan(&stored, &live); err != nil {
		t.Fatal(err)
	}
	if stored != live || live != 2000 {
		t.Fatalf("cursor bitrate = %d, live maximum = %d, want 2000", stored, live)
	}
}
