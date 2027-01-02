package scanner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
)

// backendPID returns the PID of the backend that runs tx.
func backendPID(t *testing.T, tx pgx.Tx) int {
	t.Helper()
	var pid int
	if err := tx.QueryRow(t.Context(), `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
		t.Fatalf("read the holder's backend pid: %v", err)
	}
	return pid
}

// awaitBlockedBy polls pg_stat_activity until a backend waits on a lock the
// holder backend holds. It counts no other waiter: CI runs the packages' tests
// against one database, and other packages wait on locks too. It fails the test
// when done delivers first: a Reconcile that returned did not wait for the open
// prune.
func awaitBlockedBy(t *testing.T, pool *pgxpool.Pool, holder int, done <-chan error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case err := <-done:
			t.Fatalf("Reconcile returned (%v) before the concurrent prune committed, want it blocked on the folder lock", err)
		case <-ctx.Done():
			t.Fatalf("no backend waited for backend %d: %v", holder, ctx.Err())
		case <-ticker.C:
		}
		var waiting bool
		if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE $1 = ANY(pg_blocking_pids(pid)))`, holder).Scan(&waiting); err != nil {
			t.Fatalf("read pg_stat_activity: %v", err)
		}
		if waiting {
			return
		}
	}
}

// snapshotReconcileRow is one stored snapshot row of a scan test.
type snapshotReconcileRow struct {
	columns   string
	xmin      string
	firstSeen time.Time
	lastSeen  time.Time
	fileCount int
}

// snapshotReconcileLibrary seeds a movies library with roots, stored as its
// library paths, and returns its folder and a scanner.
func snapshotReconcileLibrary(t *testing.T, roots ...string) (*pgxpool.Pool, *models.MediaFolder, *Scanner) {
	t.Helper()
	return snapshotReconcileLibraryOfType(t, "movies", roots...)
}

// snapshotReconcileLibraryOfType seeds a library of folderType with roots and
// returns its folder and a scanner.
func snapshotReconcileLibraryOfType(t *testing.T, folderType string, roots ...string) (*pgxpool.Pool, *models.MediaFolder, *Scanner) {
	t.Helper()
	pool := newScannerTestPool(t)
	folderID := seedDeadRootTestFolder(t, pool, folderType, fmt.Sprintf("Snapshot reconciliation %d", time.Now().UnixNano()))
	folder := &models.MediaFolder{ID: folderID, Type: folderType}
	snapshotReconcileSetPaths(t, pool, folder, roots)
	return pool, folder, NewScanner(NewFileRepository(pool), "", nil, 2, false, time.Hour)
}

// snapshotReconcileSetPaths commits paths as the library paths, as an admin's
// edit does, and sets them on folder, the copy a scan loads.
func snapshotReconcileSetPaths(t *testing.T, pool *pgxpool.Pool, folder *models.MediaFolder, paths []string) {
	t.Helper()
	paths = slices.Clone(paths)
	if _, err := catalog.NewFolderRepository(pool).Update(t.Context(), folder.ID, catalog.UpdateFolderInput{Paths: &paths}); err != nil {
		t.Fatalf("set library paths: %v", err)
	}
	folder.Paths = paths
}

// snapshotReconcileMovie writes one movie file in its own folder under root and
// returns that folder.
func snapshotReconcileMovie(t *testing.T, root, title string, seed byte) string {
	t.Helper()
	dir := filepath.Join(root, title)
	writeRelinkTestMedia(t, filepath.Join(dir, title+".mkv"), seed)
	return dir
}

func snapshotReconcileScan(t *testing.T, scan *Scanner, folder *models.MediaFolder) *ScanResult {
	t.Helper()
	result, err := scan.ScanFolder(t.Context(), folder)
	if err != nil {
		t.Fatalf("scan library: %v", err)
	}
	if result.Errors != 0 {
		t.Fatalf("scan errors = %d, want 0", result.Errors)
	}
	return result
}

// snapshotReconcileRead reads the group, location and group location the scan
// recorded at path, and requires wantRows of them.
func snapshotReconcileRead(t *testing.T, pool *pgxpool.Pool, folderID int, path string, wantRows int) map[string]snapshotReconcileRow {
	t.Helper()
	rows, err := pool.Query(t.Context(), `
		SELECT 'group', to_jsonb(s)::text, s.xmin::text, first_seen_at, last_seen_at, observed_file_count
		FROM scanned_media_groups s WHERE media_folder_id = $1 AND sample_observed_root_path = $2
		UNION ALL
		SELECT 'location', to_jsonb(s)::text, s.xmin::text, first_seen_at, last_seen_at, observed_file_count
		FROM observed_media_locations s WHERE media_folder_id = $1 AND observed_root_path = $2
		UNION ALL
		SELECT 'group_location', to_jsonb(s)::text, s.xmin::text, first_seen_at, last_seen_at, 0
		FROM media_group_locations s WHERE media_folder_id = $1 AND observed_root_path = $2`, folderID, path)
	if err != nil {
		t.Fatalf("read snapshots for %s: %v", path, err)
	}
	defer rows.Close()
	snapshots := make(map[string]snapshotReconcileRow)
	for rows.Next() {
		var table string
		var row snapshotReconcileRow
		if err := rows.Scan(&table, &row.columns, &row.xmin, &row.firstSeen, &row.lastSeen, &row.fileCount); err != nil {
			t.Fatalf("read snapshot row: %v", err)
		}
		if _, exists := snapshots[table]; exists {
			t.Fatalf("%s at %s: more than one row, want at most one", table, path)
		}
		snapshots[table] = row
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate snapshot rows: %v", err)
	}
	if len(snapshots) != wantRows {
		t.Errorf("snapshots at %s = %v, want %d rows", path, snapshots, wantRows)
	}
	return snapshots
}

// snapshotReconcileFileIDs returns the IDs of the files stored under root and
// requires want of them.
func snapshotReconcileFileIDs(t *testing.T, scan *Scanner, folderID int, root string, want int) []int {
	t.Helper()
	files, err := scan.fileRepo.GetByFolderAndPathPrefix(t.Context(), folderID, root)
	if err != nil {
		t.Fatalf("read files under %s: %v", root, err)
	}
	if len(files) != want {
		t.Fatalf("files under %s = %d, want %d", root, len(files), want)
	}
	ids := make([]int, 0, len(files))
	for _, file := range files {
		ids = append(ids, file.ID)
	}
	return ids
}

func snapshotReconcileCheckFirstSeen(t *testing.T, before, after map[string]snapshotReconcileRow) {
	t.Helper()
	for table, previous := range before {
		if current, ok := after[table]; !ok || !current.firstSeen.Equal(previous.firstSeen) {
			t.Errorf("%s first_seen_at = %s (present %t), want %s", table, current.firstSeen, ok, previous.firstSeen)
		}
	}
}

func snapshotReconcileCheckUnchanged(t *testing.T, table string, before, after map[string]snapshotReconcileRow) {
	t.Helper()
	previous, hadRow := before[table]
	current, hasRow := after[table]
	if !hadRow || !hasRow || current.columns != previous.columns || current.xmin != previous.xmin {
		t.Errorf("%s row = %s xmin=%s (present %t), want %s xmin=%s (present %t)",
			table, current.columns, current.xmin, hasRow, previous.columns, previous.xmin, hadRow)
	}
}

// TestPartialWalkKeepsUnseenSnapshotsDB: a scan that could not read part of the
// tree prunes nothing, and a scan that finds a row unchanged leaves it alone,
// whether it walks the library or scans one file.
func TestPartialWalkKeepsUnseenSnapshotsDB(t *testing.T) {
	root := t.TempDir()
	x := snapshotReconcileMovie(t, root, "Alpha (2020)", 1)
	y := snapshotReconcileMovie(t, root, "Beta (2021)", 2)
	pool, folder, scan := snapshotReconcileLibrary(t, root)
	snapshotReconcileScan(t, scan, folder)
	xBefore := snapshotReconcileRead(t, pool, folder.ID, x, 3)
	yBefore := snapshotReconcileRead(t, pool, folder.ID, y, 3)
	if err := os.RemoveAll(y); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "missing"), filepath.Join(root, "dangling")); err != nil {
		t.Fatal(err)
	}
	snapshotReconcileScan(t, scan, folder)
	yAfter := snapshotReconcileRead(t, pool, folder.ID, y, 3)
	xAfter := snapshotReconcileRead(t, pool, folder.ID, x, 3)
	for _, table := range []string{"group", "location", "group_location"} {
		snapshotReconcileCheckUnchanged(t, table, yBefore, yAfter)
		snapshotReconcileCheckUnchanged(t, table, xBefore, xAfter)
	}

	if err := scan.ScanFile(t.Context(), filepath.Join(x, "Alpha (2020).mkv"), folder); err != nil {
		t.Fatalf("scan file: %v", err)
	}
	xFile := snapshotReconcileRead(t, pool, folder.ID, x, 3)
	yFile := snapshotReconcileRead(t, pool, folder.ID, y, 3)
	for _, table := range []string{"group", "location", "group_location"} {
		snapshotReconcileCheckUnchanged(t, table, xBefore, xFile)
		snapshotReconcileCheckUnchanged(t, table, yBefore, yFile)
	}
}

// TestCompleteRescanPrunesUnseenSnapshotsDB: a complete rescan deletes the
// snapshots of what it did not see, also when it sends the rest in several parts.
func TestCompleteRescanPrunesUnseenSnapshotsDB(t *testing.T) {
	for _, tc := range []struct {
		name       string
		emptyScope bool
		batchRows  int
	}{
		{name: "removed_movie", batchRows: snapshotBatchRows},
		{name: "scope_without_media", emptyScope: true, batchRows: snapshotBatchRows},
		{name: "removed_movie_in_parts", batchRows: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			previous := snapshotBatchRows
			snapshotBatchRows = tc.batchRows
			t.Cleanup(func() { snapshotBatchRows = previous })
			emptyScope := tc.emptyScope
			root := t.TempDir()
			xRoot, yRoot := root, root
			if emptyScope {
				xRoot, yRoot = filepath.Join(root, "R1"), filepath.Join(root, "R2")
			}
			x := snapshotReconcileMovie(t, xRoot, "Alpha (2020)", 1)
			y := snapshotReconcileMovie(t, yRoot, "Beta (2021)", 2)
			z := snapshotReconcileMovie(t, xRoot, "Gamma (2022)", 3)
			roots := []string{xRoot}
			if emptyScope {
				roots = append(roots, yRoot)
			}
			pool, folder, scan := snapshotReconcileLibrary(t, roots...)
			snapshotReconcileScan(t, scan, folder)
			snapshotReconcileRead(t, pool, folder.ID, x, 3)
			snapshotReconcileRead(t, pool, folder.ID, y, 3)
			if err := os.RemoveAll(y); err != nil {
				t.Fatal(err)
			}
			if emptyScope {
				if err := os.WriteFile(filepath.Join(yRoot, "notes.txt"), []byte("notes"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			snapshotReconcileScan(t, scan, folder)
			snapshotReconcileRead(t, pool, folder.ID, y, 0)
			snapshotReconcileRead(t, pool, folder.ID, x, 3)
			snapshotReconcileRead(t, pool, folder.ID, z, 3)
		})
	}
}

// TestSnapshotPartsCommitTogetherDB: a snapshot sent in parts stores all rows with
// one time, or none when a later part fails.
func TestSnapshotPartsCommitTogetherDB(t *testing.T) {
	pool, folder, _ := snapshotReconcileLibrary(t, t.TempDir())
	previous := snapshotBatchRows
	snapshotBatchRows = 1
	t.Cleanup(func() { snapshotBatchRows = previous })
	location := func(path string) models.ObservedMediaLocation {
		return models.ObservedMediaLocation{ObservedRootPath: path, LocationType: "movie", State: "resolved"}
	}
	stored := func() (rows, times int) {
		t.Helper()
		if err := pool.QueryRow(t.Context(), `SELECT count(*), count(DISTINCT last_seen_at) FROM observed_media_locations WHERE media_folder_id = $1`,
			folder.ID).Scan(&rows, &times); err != nil {
			t.Fatal(err)
		}
		return rows, times
	}
	// PostgreSQL refuses a zero byte in text.
	if err := observedLocationSnapshot.reconcile(t.Context(), pool, folder.ID, []models.ObservedMediaLocation{location("/m/a"), location("/m/\x00")}, ""); err == nil {
		t.Fatal("reconcile succeeded with a row the database refuses")
	}
	if rows, _ := stored(); rows != 0 {
		t.Errorf("%d rows stored by a failed snapshot, want none", rows)
	}
	if err := observedLocationSnapshot.reconcile(t.Context(), pool, folder.ID, []models.ObservedMediaLocation{location("/m/a"), location("/m/b"), location("/m/c")}, ""); err != nil {
		t.Fatal(err)
	}
	if rows, times := stored(); rows != 3 || times != 1 {
		t.Errorf("%d rows with %d times, want 3 with one", rows, times)
	}
}

// TestLibraryPathReplacementPrunesRemovedPathSnapshotsDB: a complete scan deletes
// the snapshots under a library path the admin removed and keeps those under an
// offline root; a scan that loaded the paths before an edit deletes nothing, so
// it cannot remove the files or snapshots the scan of the edit wrote under the
// new path.
// The root names sort differently in byte order (B-root, Z-root, a-root) and in
// en_US order (a-root, B-root, Z-root), so a sweep that compared the paths in the
// database's own order could find equal sets unequal and delete nothing.
func TestLibraryPathReplacementPrunesRemovedPathSnapshotsDB(t *testing.T) {
	roots := func() (aRoot, bRoot, cRoot string) {
		root := t.TempDir()
		return filepath.Join(root, "a-root"), filepath.Join(root, "B-root"), filepath.Join(root, "Z-root")
	}

	t.Run("unreachable_replacement_defers_cleanup_until_recovery", func(t *testing.T) {
		aRoot, bRoot, _ := roots()
		a := snapshotReconcileMovie(t, aRoot, "Alpha (2020)", 1)
		pool, folder, scan := snapshotReconcileLibrary(t, aRoot)
		snapshotReconcileScan(t, scan, folder)

		checkOldPath := func(wantFiles, wantSnapshots int) {
			t.Helper()
			files, err := NewFileRepository(pool).GetByFolderAndPathPrefix(t.Context(), folder.ID, aRoot)
			if err != nil {
				t.Fatal(err)
			}
			if len(files) != wantFiles {
				t.Errorf("old path has %d files, want %d", len(files), wantFiles)
			}
			snapshotReconcileRead(t, pool, folder.ID, a, wantSnapshots)
		}
		checkOldPath(1, 3)
		snapshotReconcileSetPaths(t, pool, folder, []string{bRoot})

		dropAt := func(phase string) context.Context {
			return WithProgressReporter(t.Context(), func(update ProgressUpdate) {
				if update.Phase == phase && update.CurrentScope == bRoot {
					if err := os.RemoveAll(bRoot); err != nil {
						t.Fatal(err)
					}
				}
			})
		}
		checkOutage := func(ctx context.Context) *ScanResult {
			t.Helper()
			result, err := scan.ScanFolder(ctx, folder)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(result.UnreachableRoots, folder.Paths) || result.FilesDeleted != 0 {
				t.Errorf("unreachable roots = %v, deleted = %d, want [%s] and 0", result.UnreachableRoots, result.FilesDeleted, bRoot)
			}
			checkOldPath(1, 3)
			warning, err := catalog.NewFolderRepository(pool).GetScanWarning(ctx, folder.ID)
			if err != nil || warning.Code == nil || *warning.Code != "dead_root" {
				t.Fatalf("scan warning = %+v, %v, want dead_root", warning, err)
			}
			return result
		}

		// Lose the replacement before the walk, retry while it is still
		// offline, then disconnect before the movie or its extra is read.
		snapshotReconcileMovie(t, bRoot, "Beta (2021)", 2)
		checkOutage(dropAt("walking"))
		checkOutage(t.Context())
		snapshotReconcileMovie(t, bRoot, "Beta (2021)", 2)
		checkOutage(dropAt("processing"))
		dir := snapshotReconcileMovie(t, bRoot, "Beta (2021)", 2)
		writeRelinkTestMedia(t, filepath.Join(dir, "Extras", "making-of.mkv"), 3)
		// The scanner commits this retirement before the extra fails.
		score := writeNoVideoTestFile(t, bRoot, "Score (2021)", "Score (2021).mkv")
		seedAudioOnlyMovieRow(t, scan.fileRepo, folder.ID, score)
		scan.ffprobePath = writeNoVideoTestProbe(t).path
		if result := checkOutage(dropAt("reconciling")); result.Missing != 1 {
			t.Errorf("missing = %d, want 1 retired file", result.Missing)
		}

		b := snapshotReconcileMovie(t, bRoot, "Beta (2021)", 2)
		snapshotReconcileScan(t, scan, folder)
		checkOldPath(0, 0)
		snapshotReconcileRead(t, pool, folder.ID, b, 3)
	})

	t.Run("removed_path_pruned_offline_root_kept", func(t *testing.T) {
		aRoot, bRoot, cRoot := roots()
		a := snapshotReconcileMovie(t, aRoot, "Alpha (2020)", 1)
		b := snapshotReconcileMovie(t, bRoot, "Beta (2021)", 2)
		c := snapshotReconcileMovie(t, cRoot, "Gamma (2022)", 3)
		pool, folder, scan := snapshotReconcileLibrary(t, aRoot, bRoot)
		snapshotReconcileScan(t, scan, folder)
		aBefore := snapshotReconcileRead(t, pool, folder.ID, a, 3)
		snapshotReconcileRead(t, pool, folder.ID, b, 3)
		ctx := t.Context()
		fileID := snapshotReconcileFileIDs(t, scan, folder.ID, bRoot, 1)[0]
		item, _ := seedRelinkItem(t, pool, folder.Type, strconv.FormatInt(time.Now().UnixNano(), 10))
		if err := scan.fileRepo.UpdateContentID(ctx, fileID, filepath.Join(b, "Beta (2021).mkv"), item); err != nil {
			t.Fatal(err)
		}
		if err := scan.libraryRepo.UpsertForMovieFile(ctx, item, folder.ID, fileID); err != nil {
			t.Fatal(err)
		}
		// A previous scan hid a missing title and kept it for the grace
		// period. Its file is the only remaining link to this library.
		hidden, _ := seedRelinkItem(t, pool, folder.Type, strconv.FormatInt(time.Now().UnixNano(), 10))
		if _, err := pool.Exec(ctx, `INSERT INTO media_files (media_folder_id, file_path, content_id, missing_since)
			VALUES ($1, $2, $3, now() - interval '2 days')`, folder.ID, filepath.Join(bRoot, "Hidden.mkv"), hidden); err != nil {
			t.Fatal(err)
		}
		snapshotReconcileSetPaths(t, pool, folder, []string{aRoot, cRoot})
		snapshotReconcileScan(t, scan, folder)
		snapshotReconcileRead(t, pool, folder.ID, b, 0)
		if rows, err := scan.libraryRepo.GetByItem(ctx, item); err != nil || len(rows) != 0 {
			t.Fatalf("removed movie still listed after the first scan: %v, %v", rows, err)
		}
		var retained bool
		if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM media_items WHERE content_id = $1)`, hidden).Scan(&retained); err != nil || retained {
			t.Fatalf("expired hidden movie retained after its last file row was removed = %t, %v", retained, err)
		}
		aAfter := snapshotReconcileRead(t, pool, folder.ID, a, 3)
		snapshotReconcileCheckFirstSeen(t, aBefore, aAfter)
		cBefore := snapshotReconcileRead(t, pool, folder.ID, c, 3)
		if err := os.RemoveAll(cRoot); err != nil {
			t.Fatal(err)
		}
		result := snapshotReconcileScan(t, scan, folder)
		if len(result.UnreachableRoots) != 1 || result.UnreachableRoots[0] != cRoot {
			t.Errorf("unreachable roots = %v, want [%s]", result.UnreachableRoots, cRoot)
		}
		cAfter := snapshotReconcileRead(t, pool, folder.ID, c, 3)
		for _, table := range []string{"group", "location", "group_location"} {
			snapshotReconcileCheckUnchanged(t, table, cBefore, cAfter)
		}
	})

	t.Run("replacement_keeps_movie_until_match", func(t *testing.T) {
		ctx := t.Context()
		oldRoot, newRoot, _ := roots()
		oldDir := snapshotReconcileMovie(t, oldRoot, "Alpha (2020)", 1)
		pool, folder, scan := snapshotReconcileLibrary(t, oldRoot)
		scan.emptyTrashAfterScan = true
		snapshotReconcileScan(t, scan, folder)
		fileID := snapshotReconcileFileIDs(t, scan, folder.ID, oldRoot, 1)[0]
		item, _ := seedRelinkItem(t, pool, folder.Type, strconv.FormatInt(time.Now().UnixNano(), 10))
		if err := scan.fileRepo.UpdateContentID(ctx, fileID, filepath.Join(oldDir, "Alpha (2020).mkv"), item); err != nil {
			t.Fatal(err)
		}
		added := time.Now().UTC().Truncate(time.Second).Add(-24 * time.Hour)
		if err := scan.libraryRepo.Upsert(ctx, item, folder.ID, added); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `WITH picks AS (
			INSERT INTO library_collections (id, library_id, slug, title, collection_type)
			VALUES ($1, $2, $1, 'Staff Picks', 'manual') RETURNING id
		)
		INSERT INTO library_collection_items (collection_id, media_item_id, position)
		SELECT id, $1, 0 FROM picks`, item, folder.ID); err != nil {
			t.Fatal(err)
		}

		// The new path has the same film, but the matcher has not linked it yet.
		newDir := snapshotReconcileMovie(t, newRoot, "Alpha (2020)", 1)
		snapshotReconcileSetPaths(t, pool, folder, []string{newRoot})
		snapshotReconcileScan(t, scan, folder)
		// Another scan during grace must leave the hidden title alone too.
		snapshotReconcileScan(t, scan, folder)
		var title string
		if err := pool.QueryRow(ctx, `SELECT mi.title FROM media_items mi
			JOIN library_collection_items ci ON ci.media_item_id = mi.content_id
			WHERE mi.content_id = $1 AND ci.collection_id = $1`, item).Scan(&title); err != nil || title != "Seeded" {
			t.Fatalf("title and collection before the replacement matched = %q, %v", title, err)
		}
		newID := snapshotReconcileFileIDs(t, scan, folder.ID, newRoot, 1)[0]
		if err := scan.fileRepo.UpdateContentID(ctx, newID, filepath.Join(newDir, "Alpha (2020).mkv"), item); err != nil {
			t.Fatal(err)
		}
		if err := scan.libraryRepo.UpsertForMovieFile(ctx, item, folder.ID, newID); err != nil {
			t.Fatal(err)
		}
		rows, err := scan.libraryRepo.GetByItem(ctx, item)
		if err != nil || len(rows) != 1 || !rows[0].FirstSeenAt.Equal(added) {
			t.Fatalf("replacement should keep the original date added %v: %v, %v", added, rows, err)
		}
	})

	t.Run("interrupted_scan_does_not_strand_expired_title", func(t *testing.T) {
		ctx := t.Context()
		aRoot, bRoot, _ := roots()
		snapshotReconcileMovie(t, aRoot, "Alpha (2020)", 1)
		pool, folder, scan := snapshotReconcileLibrary(t, aRoot)
		hidden, _ := seedRelinkItem(t, pool, folder.Type, strconv.FormatInt(time.Now().UnixNano(), 10))
		if _, err := pool.Exec(ctx, `INSERT INTO media_files (media_folder_id, file_path, content_id, missing_since)
			VALUES ($1, $2, $3, now() - interval '2 days')`, folder.ID, filepath.Join(bRoot, "Hidden.mkv"), hidden); err != nil {
			t.Fatal(err)
		}
		// Reconciliation fails once, as on a restart or a lost connection.
		outage := fmt.Sprintf("reconcile_outage_%d", folder.ID)
		restore := func() {
			_, _ = pool.Exec(context.Background(), fmt.Sprintf(`DROP TRIGGER IF EXISTS %[1]s ON media_items; DROP FUNCTION IF EXISTS %[1]s()`, outage))
		}
		t.Cleanup(restore)
		if _, err := pool.Exec(ctx, fmt.Sprintf(`
			CREATE FUNCTION %[1]s() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'outage'; END $$;
			CREATE TRIGGER %[1]s BEFORE DELETE ON media_items FOR EACH ROW
				WHEN (OLD.content_id = '%[2]s') EXECUTE FUNCTION %[1]s()`, outage, hidden)); err != nil {
			t.Fatal(err)
		}
		if _, err := scan.ScanFolder(ctx, folder); err == nil {
			t.Fatal("scan succeeded during the outage")
		}
		restore()
		snapshotReconcileScan(t, scan, folder)
		var items, files int
		if err := pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM media_items WHERE content_id = $1),
			(SELECT count(*) FROM media_files WHERE content_id = $1)`, hidden).Scan(&items, &files); err != nil {
			t.Fatal(err)
		}
		if items != 0 || files != 0 {
			t.Fatalf("expired title left %d items and %d file rows after the retry, want none", items, files)
		}
	})

	episode := filepath.Join("Harbor Lights", "Season 01", "Harbor Lights S01E01.mkv")
	for _, tc := range []struct {
		name, libraryType, file string
		keep, singleFile, extra bool
	}{
		{name: "series", libraryType: "series", file: episode},
		{name: "series_file_scan", libraryType: "series", file: episode, singleFile: true},
		{name: "series_extra", libraryType: "series", file: filepath.Join("Harbor Lights", "Shorts", "Clip.mkv"), extra: true},
		{name: "movies", libraryType: "movies", file: episode, keep: true},
		{name: "mixed_episode", libraryType: "mixed", file: episode},
		{name: "mixed_movie", libraryType: "mixed", file: filepath.Join("Harbor Lights (2022)", "Harbor Lights (2022).mkv"), keep: true},
	} {
		t.Run("removed_path_added_to_other_library/"+tc.name, func(t *testing.T) {
			ctx := t.Context()
			aRoot, bRoot, _ := roots()
			snapshotReconcileMovie(t, aRoot, "Alpha (2020)", 1)
			path := filepath.Join(bRoot, tc.file)
			writeRelinkTestMedia(t, path, 2)
			pool, movies, scan := snapshotReconcileLibrary(t, aRoot, bRoot)
			snapshotReconcileScan(t, scan, movies)
			fileID := snapshotReconcileFileIDs(t, scan, movies.ID, bRoot, 1)[0]
			item, _ := seedRelinkItem(t, pool, movies.Type, strconv.FormatInt(time.Now().UnixNano(), 10))
			if err := scan.fileRepo.UpdateContentID(ctx, fileID, path, item); err != nil {
				t.Fatal(err)
			}
			if err := scan.libraryRepo.UpsertForMovieFile(ctx, item, movies.ID, fileID); err != nil {
				t.Fatal(err)
			}
			snapshotReconcileSetPaths(t, pool, movies, []string{aRoot})
			snapshotReconcileScan(t, scan, movies)

			other := &models.MediaFolder{ID: seedDeadRootTestFolder(t, pool, tc.libraryType, "Other"), Type: tc.libraryType}
			snapshotReconcileSetPaths(t, pool, other, []string{bRoot})
			if tc.extra {
				// An episode beside Shorts makes its clips extras of the show.
				writeRelinkTestMedia(t, filepath.Join(bRoot, episode), 3)
			}
			if !tc.keep && !tc.extra {
				// A hold can appear after the scan has looked for one.
				if _, err := scan.upsertScannedFile(ctx, models.MediaFile{MediaFolderID: other.ID, FilePath: path, BaseType: "series"}, nil); !errors.Is(err, errScanIdentityChanged) {
					t.Fatalf("taking over a held movie: %v, want errScanIdentityChanged", err)
				}
			}
			if tc.singleFile {
				if err := scan.ScanFile(ctx, path, other); err != nil {
					t.Fatal(err)
				}
			} else {
				snapshotReconcileScan(t, scan, other)
			}
			file, err := scan.fileRepo.GetByPath(ctx, path)
			if tc.extra {
				// The extra waits for its show, so it has no row yet.
				if !errors.Is(err, ErrFileNotFound) {
					t.Fatalf("held extra still has a row after the new library's scan: %v", err)
				}
				file = &models.MediaFile{}
			} else if err != nil || file.MediaFolderID != other.ID || file.MissingSince != nil {
				t.Fatalf("file after the new library's scan = %+v, %v, want it present in library %d", file, err, other.ID)
			}
			var exists bool
			if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM media_items WHERE content_id = $1)`, item).Scan(&exists); err != nil {
				t.Fatal(err)
			}
			if linked := file.ContentID == item; linked != tc.keep || exists != tc.keep {
				t.Errorf("movie match kept = %t and title kept = %t in a %s library, want %t", linked, exists, tc.libraryType, tc.keep)
			}
		})
	}

	t.Run("removed_path_still_covered_by_parent_library", func(t *testing.T) {
		ctx := t.Context()
		parentRoot, otherRoot, _ := roots()
		childRoot := filepath.Join(parentRoot, "Kids")
		movieDir := snapshotReconcileMovie(t, childRoot, "Alpha (2020)", 1)
		path := filepath.Join(movieDir, "Alpha (2020).mkv")
		snapshotReconcileMovie(t, otherRoot, "Beta (2021)", 2)
		pool, parent, scan := snapshotReconcileLibrary(t, parentRoot)
		snapshotReconcileScan(t, scan, parent)
		fileID := snapshotReconcileFileIDs(t, scan, parent.ID, childRoot, 1)[0]
		item := fmt.Sprintf("overlap-movie-%d", fileID)
		if _, err := pool.Exec(ctx, `INSERT INTO media_items (content_id, type, title, status)
			VALUES ($1, 'movie', 'Alpha', 'released')`, item); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = $1`, item)
		})
		if err := scan.fileRepo.UpdateContentID(ctx, fileID, path, item); err != nil {
			t.Fatal(err)
		}
		if err := scan.libraryRepo.UpsertForMovieFile(ctx, item, parent.ID, fileID); err != nil {
			t.Fatal(err)
		}

		// Scanning the nested root last hands the same file row to the child.
		child := &models.MediaFolder{ID: seedDeadRootTestFolder(t, pool, "movies", "Kids"), Type: "movies"}
		snapshotReconcileSetPaths(t, pool, child, []string{childRoot, otherRoot})
		snapshotReconcileScan(t, scan, child)
		if got := snapshotReconcileFileIDs(t, scan, child.ID, childRoot, 1)[0]; got != fileID {
			t.Fatalf("child scan got file %d, want %d", got, fileID)
		}
		snapshotReconcileRead(t, pool, child.ID, movieDir, 3)
		// A move can pause after the child has selected and held this row.
		source, err := scan.fileRepo.GetByPath(ctx, path)
		if err != nil {
			t.Fatal(err)
		}
		held := scanStateFromMediaFile(source)
		if err := scan.fileRepo.holdMoveSource(ctx, child.ID, held); err != nil {
			t.Fatal(err)
		}
		snapshotReconcileSetPaths(t, pool, child, []string{otherRoot})
		result := snapshotReconcileScan(t, scan, child)
		if result.FilesDeleted != 0 {
			t.Errorf("deleted %d files, want none", result.FilesDeleted)
		}
		snapshotReconcileRead(t, pool, child.ID, movieDir, 0)
		var stale bool
		if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM media_item_libraries
			WHERE media_folder_id = $1 AND content_id = $2)`, child.ID, item).Scan(&stale); err != nil {
			t.Fatal(err)
		}
		if stale {
			t.Error("removed root still supplies a movie membership")
		}
		file, err := scan.fileRepo.GetByPath(ctx, path)
		if err != nil {
			t.Fatalf("shared file after removing child root: %v", err)
		}
		if file.ID != fileID || file.MediaFolderID != parent.ID || file.ContentID != item || file.MissingSince != nil {
			t.Errorf("file %d in library %d, item %q, missing since %v, want present file %d in library %d for %q",
				file.ID, file.MediaFolderID, file.ContentID, file.MissingSince, fileID, parent.ID, item)
		}
		target := models.MediaFile{MediaFolderID: child.ID, FilePath: filepath.Join(otherRoot, "Moved.mkv")}
		if ok, err := scan.fileRepo.RelinkMovedFile(ctx, held, target); err != nil || ok {
			t.Fatalf("late relink took the parent's row: %v, %v", ok, err)
		}
		if ok, err := scan.fileRepo.RetitleMovedFile(ctx, held, target); err != nil || ok {
			t.Fatalf("late retitle took the parent's row: %v, %v", ok, err)
		}
	})

	for _, confirmed := range []bool{false, true} {
		t.Run(fmt.Sprintf("transfer_commits_after_inventory/confirmed=%t", confirmed), func(t *testing.T) {
			ctx := t.Context()
			root := t.TempDir()
			pool, source, scan := snapshotReconcileLibrary(t, root)
			owner := seedDeadRootTestFolder(t, pool, "movies", "Parent")
			var id int
			if err := pool.QueryRow(ctx, `INSERT INTO media_files (media_folder_id, file_path, file_size)
				VALUES ($1, $2, 1024) RETURNING id`, source.ID, filepath.Join(root, "Alpha.mkv")).Scan(&id); err != nil {
				t.Fatal(err)
			}
			if _, err := pool.Exec(ctx, `INSERT INTO downloaded_subtitles (media_file_id, provider, language, format, s3_key)
				VALUES ($1, 'test', 'en', 'srt', $2)`, id, fmt.Sprintf("transfer-%d.srt", id)); err != nil {
				t.Fatal(err)
			}
			// The transfer's timestamp predates the scan, but the scan still
			// sees the old owner until the other connection commits.
			tx, err := pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(ctx) }()
			if _, err := tx.Exec(ctx, `UPDATE media_files SET media_folder_id = $1, updated_at = clock_timestamp() WHERE id = $2`, owner, id); err != nil {
				t.Fatal(err)
			}
			at, err := scan.scanInventoryTime(ctx)
			if err != nil {
				t.Fatal(err)
			}
			scope, err := scan.scanScope(ctx, source, source.Paths, source.Paths)
			if err != nil {
				t.Fatal(err)
			}
			if len(scope.unseenExisting) != 1 || scope.unseenExisting[0].ID != id {
				t.Fatalf("old inventory did not see file %d", id)
			}
			if err := tx.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			if err := scan.applyScopedScan(ctx, source, scope, confirmed, nil, at); err != nil {
				t.Fatal(err)
			}
			var kept bool
			if err := pool.QueryRow(ctx, `SELECT EXISTS (
				SELECT 1 FROM media_files mf JOIN downloaded_subtitles ds ON ds.media_file_id = mf.id
				WHERE mf.id = $1 AND mf.media_folder_id = $2 AND mf.missing_since IS NULL
			)`, id, owner).Scan(&kept); err != nil || !kept || scope.result.Missing != 0 || scope.result.FilesDeleted != 0 {
				t.Fatalf("transferred file and subtitle kept = %t, missing = %d, deleted = %d: %v",
					kept, scope.result.Missing, scope.result.FilesDeleted, err)
			}
		})
	}

	t.Run("stale_scan_keeps_new_path_rows", func(t *testing.T) {
		aRoot, bRoot, cRoot := roots()
		snapshotReconcileMovie(t, aRoot, "Alpha (2020)", 1)
		snapshotReconcileMovie(t, bRoot, "Beta (2021)", 2)
		c := snapshotReconcileMovie(t, cRoot, "Gamma (2022)", 3)
		pool, folder, scan := snapshotReconcileLibrary(t, aRoot, bRoot)
		snapshotReconcileScan(t, scan, folder)
		// The scan that loaded the old paths and is still running.
		stale := *folder
		snapshotReconcileSetPaths(t, pool, folder, []string{aRoot, cRoot})
		// The scan the edit enqueued writes the new path's snapshots.
		snapshotReconcileScan(t, scan, folder)
		cBefore := snapshotReconcileRead(t, pool, folder.ID, c, 3)
		cIDs := snapshotReconcileFileIDs(t, scan, folder.ID, cRoot, 1)
		// The old scan reaches its sweep.
		snapshotReconcileScan(t, scan, &stale)
		cAfter := snapshotReconcileRead(t, pool, folder.ID, c, 3)
		for _, table := range []string{"group", "location", "group_location"} {
			snapshotReconcileCheckUnchanged(t, table, cBefore, cAfter)
		}
		if ids := snapshotReconcileFileIDs(t, scan, folder.ID, cRoot, 1); !slices.Equal(ids, cIDs) {
			t.Errorf("new path file ids = %v, want %v", ids, cIDs)
		}
		// The old scan indexed the removed path again. The next one cleans it up.
		snapshotReconcileFileIDs(t, scan, folder.ID, bRoot, 1)
		snapshotReconcileScan(t, scan, folder)
		snapshotReconcileFileIDs(t, scan, folder.ID, bRoot, 0)
	})

	t.Run("path_restored_before_delete_keeps_files", func(t *testing.T) {
		aRoot, bRoot, _ := roots()
		snapshotReconcileMovie(t, aRoot, "Alpha (2020)", 1)
		snapshotReconcileMovie(t, bRoot, "Beta (2021)", 2)
		pool, folder, scan := snapshotReconcileLibrary(t, aRoot, bRoot)
		snapshotReconcileScan(t, scan, folder)
		snapshotReconcileSetPaths(t, pool, folder, []string{aRoot})
		loaded := folder.Paths
		listed, err := scan.fileRepo.listIDsOutsideRoots(t.Context(), folder.ID, loaded, loaded)
		if err != nil {
			t.Fatal(err)
		}
		if want := snapshotReconcileFileIDs(t, scan, folder.ID, bRoot, 1); !slices.Equal(listed, want) {
			t.Fatalf("listed files outside the library = %v, want %v", listed, want)
		}
		// The edit commits after the scan listed the files, before it deletes them.
		snapshotReconcileSetPaths(t, pool, folder, []string{aRoot, bRoot})
		retired, err := scan.fileRepo.retireOutsideRoots(t.Context(), folder.ID, listed, loaded, loaded)
		if err != nil || retired.Deleted != 0 || retired.Missing != 0 {
			t.Fatalf("retired = %+v, %v, want no deleted or missing files", retired, err)
		}
		snapshotReconcileFileIDs(t, scan, folder.ID, bRoot, 1)
	})

	t.Run("empty_roots_refused", func(t *testing.T) {
		aRoot, _, _ := roots()
		a := snapshotReconcileMovie(t, aRoot, "Alpha (2020)", 1)
		pool, folder, scan := snapshotReconcileLibrary(t, aRoot)
		snapshotReconcileScan(t, scan, folder)
		before := snapshotReconcileRead(t, pool, folder.ID, a, 3)
		sweeps := map[string]func() error{
			"group": func() error {
				return NewScannedGroupRepository(pool).DeleteOutsideRoots(t.Context(), folder.ID, nil, folder.Paths)
			},
			"location": func() error {
				return NewObservedLocationRepository(pool).DeleteOutsideRoots(t.Context(), folder.ID, nil, folder.Paths)
			},
			"group_location": func() error {
				return NewGroupLocationRepository(pool).DeleteOutsideRoots(t.Context(), folder.ID, []string{}, folder.Paths)
			},
		}
		for table, sweep := range sweeps {
			if err := sweep(); err == nil {
				t.Errorf("%s sweep over no roots = nil, want an error", table)
			}
		}
		after := snapshotReconcileRead(t, pool, folder.ID, a, 3)
		for _, table := range []string{"group", "location", "group_location"} {
			snapshotReconcileCheckUnchanged(t, table, before, after)
		}
	})
}

func TestFullScanReportsOfflineNestedRootsDB(t *testing.T) {
	parent := filepath.Join(t.TempDir(), "library")
	child := filepath.Join(parent, "child")
	item := snapshotReconcileMovie(t, child, "Alpha (2020)", 1)
	pool, folder, scan := snapshotReconcileLibrary(t, parent, child)
	snapshotReconcileScan(t, scan, folder)

	// The child looks empty at the first probe. Both mounts disappear
	// before the walk, so the second probe supersedes that diagnosis.
	if err := os.RemoveAll(item); err != nil {
		t.Fatal(err)
	}
	ctx := WithProgressReporter(t.Context(), func(update ProgressUpdate) {
		if update.Phase == "walking" && update.CurrentScope == parent {
			if err := os.RemoveAll(parent); err != nil {
				t.Fatal(err)
			}
		}
	})
	result, err := scan.ScanFolder(ctx, folder)
	if err != nil {
		t.Fatal(err)
	}
	if result.MissingSkippedProtected != 1 {
		t.Errorf("protected files = %d, want 1", result.MissingSkippedProtected)
	}
	warning, err := catalog.NewFolderRepository(pool).GetScanWarning(ctx, folder.ID)
	if err != nil {
		t.Fatal(err)
	}
	if warning.Code == nil || *warning.Code != "dead_root" || warning.Message == nil {
		t.Fatal("expected a dead_root warning with a message")
	}
	if strings.Count(*warning.Message, child) != 1 {
		t.Errorf("expected the offline child exactly once in %q", *warning.Message)
	}
}

func TestFullScanPreservesCatalogItemForRenewedMoveDB(t *testing.T) {
	t.Run("populated", func(t *testing.T) { checkRenewedMove(t, false) })
	t.Run("confirmed empty", func(t *testing.T) { checkRenewedMove(t, true) })
}

func checkRenewedMove(t *testing.T, empty bool) {
	t.Helper()
	ctx := t.Context()
	root := t.TempDir()
	path := filepath.Join(snapshotReconcileMovie(t, root, "Alpha (2020)", 1), "Alpha (2020).mkv")
	snapshotReconcileMovie(t, root, "Keeper (2021)", 2)
	pool, folder, scan := snapshotReconcileLibrary(t, root)
	snapshotReconcileScan(t, scan, folder)
	file, err := scan.fileRepo.GetByPath(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	id, _ := seedRelinkItem(t, pool, folder.Type, strconv.Itoa(file.ID))
	if _, err := pool.Exec(ctx, "UPDATE media_files SET content_id = $1 WHERE id = $2", id, file.ID); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path, filepath.Join(t.TempDir(), "moved.mkv")); err != nil {
		t.Fatal(err)
	}
	if err := scan.fileRepo.MarkMissing(ctx, folder.ID, file.ID, path, time.Now().Add(-2*time.Hour)); err != nil {
		t.Fatal(err)
	}

	// The file is already beyond the removal grace. A different scan selects
	// it for a move after this scan took its inventory.
	renew := sync.OnceFunc(func() {
		if err := scan.fileRepo.holdMoveSource(ctx, folder.ID, scanStateFromMediaFile(file)); err != nil {
			t.Error(err)
		}
	})
	full := NewScanner(scan.fileRepo, "", nil, 2, true, time.Hour)
	result, err := full.ScanFolder(WithProgressReporter(ctx, func(update ProgressUpdate) {
		if update.Phase == "reconciling" && update.CurrentScope == "folder" {
			renew()
		}
	}), folder)
	if err != nil {
		t.Fatal(err)
	}
	var linked bool
	if err := pool.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM media_items JOIN media_files USING (content_id) WHERE content_id = $1 AND media_files.id = $2)", id, file.ID).Scan(&linked); err != nil {
		t.Fatal(err)
	}
	if !linked || result.ItemsDeleted != 0 || result.FilesDeleted != 0 {
		t.Fatalf("renewed move lost its title or file: linked=%v, deleted items=%d files=%d", linked, result.ItemsDeleted, result.FilesDeleted)
	}
	// A confirmed empty root deletes the files before membership cleanup.
	wantFiles := 1
	if empty {
		if err := os.Rename(root, filepath.Join(t.TempDir(), "aside")); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(root, 0755); err != nil {
			t.Fatal(err)
		}
		if err := scan.folderRepo.AllowEmptyCleanupOnce(ctx, folder.ID); err != nil {
			t.Fatal(err)
		}
		wantFiles = 2
	}
	if next := snapshotReconcileScan(t, full, folder); next.ItemsDeleted != 1 || next.FilesDeleted != wantFiles {
		t.Fatalf("abandoned move: deleted items=%d files=%d, want one item and %d files", next.ItemsDeleted, next.FilesDeleted, wantFiles)
	}
}

// failFirstQuery cancels the first query whose SQL contains match, as a
// dropped connection or statement timeout would.
type failFirstQuery struct {
	match string
	once  sync.Once
}

func (h *failFirstQuery) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if !strings.Contains(data.SQL, h.match) {
		return ctx
	}
	failed := false
	h.once.Do(func() { failed = true })
	if !failed {
		return ctx
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	return canceled
}

func (*failFirstQuery) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// A full walk that could not look up a moved file's candidates never learns
// which held source it came from. It must not sweep that source as
// abandoned, or the retry loses the row that the destination should keep.
func TestFullScanKeepsHeldMoveWhenCandidateLookupFailsDB(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	source := filepath.Join(snapshotReconcileMovie(t, root, "Alpha (2020)", 1), "Alpha (2020).mkv")
	snapshotReconcileMovie(t, root, "Keeper (2021)", 2)
	_, folder, scan := snapshotReconcileLibrary(t, root)
	snapshotReconcileScan(t, scan, folder)
	file, err := scan.fileRepo.GetByPath(ctx, source)
	if err != nil {
		t.Fatal(err)
	}
	destination := filepath.Join(root, "Alpha (2020) Moved", "Alpha (2020).mkv")
	if err := os.MkdirAll(filepath.Dir(destination), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(source, destination); err != nil {
		t.Fatal(err)
	}
	// An earlier move attempt held the source after it was already missing.
	if err := scan.fileRepo.MarkMissing(ctx, folder.ID, file.ID, source, time.Now().Add(-2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if file, err = scan.fileRepo.GetByPath(ctx, source); err != nil {
		t.Fatal(err)
	}
	if err := scan.fileRepo.holdMoveSource(ctx, folder.ID, scanStateFromMediaFile(file)); err != nil {
		t.Fatal(err)
	}

	cfg, err := pgxpool.ParseConfig(os.Getenv("SILO_TEST_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.Tracer = &failFirstQuery{match: "file_hash = $1 AND file_size = $2 AND extra_id IS NULL"}
	traced, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(traced.Close)
	// Immediate trash cleanup would delete any missing row this walk abandons.
	interrupted := NewScanner(NewFileRepository(traced), "", nil, 1, true, 0)
	result, err := interrupted.ScanFolder(ctx, folder)
	if err != nil || result.Errors != 1 {
		t.Fatalf("want one failed lookup: %+v, %v", result, err)
	}
	if held, err := scan.fileRepo.GetByPath(ctx, source); err != nil || held.ID != file.ID {
		t.Fatalf("held source was swept after a failed candidate lookup: %+v, %v", held, err)
	}

	snapshotReconcileScan(t, NewScanner(scan.fileRepo, "", nil, 1, true, 0), folder)
	moved, err := scan.fileRepo.GetByPath(ctx, destination)
	if err != nil || moved.ID != file.ID {
		t.Fatalf("retry did not move the held row: %+v, %v (want id %d)", moved, err, file.ID)
	}
}

// Scoped scans skip sightings once a full scan's lock session is gone. A
// session lost after the walk's own check must still stop the full scan
// before anything it cannot undo, such as the trash sweep.
func TestFullScanStopsCleanupWhenInventoryLockDropsDB(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	gone := filepath.Join(snapshotReconcileMovie(t, root, "Alpha (2020)", 1), "Alpha (2020).mkv")
	snapshotReconcileMovie(t, root, "Keeper (2021)", 2)
	pool, folder, scan := snapshotReconcileLibrary(t, root)
	snapshotReconcileScan(t, scan, folder)
	if err := os.Remove(gone); err != nil {
		t.Fatal(err)
	}
	var dropped sync.Once
	walk := WithProgressReporter(ctx, func(p ProgressUpdate) {
		if p.Phase != "reconciling" || p.CurrentScope != "folder" {
			return
		}
		dropped.Do(func() {
			// Parallel CI workers can hold the same folder's lock in separate
			// databases. Only drop this database's single-key advisory lock.
			if _, err := pool.Exec(ctx, `SELECT pg_terminate_backend(pid) FROM pg_locks
				WHERE locktype = 'advisory' AND mode = 'ShareLock' AND granted
					AND database = (SELECT oid FROM pg_database WHERE datname = current_database())
					AND objsubid = 1
					AND ((classid::bigint << 32) | objid::bigint) = $1`, fullScanInventoryKey(folder.ID)); err != nil {
				t.Error(err)
			}
		})
	})
	if _, err := NewScanner(scan.fileRepo, "", nil, 1, true, 0).ScanFolder(walk, folder); !errors.Is(err, errFullScanInventoryLost) {
		t.Fatalf("want the scan to stop for its lost lock, got %v", err)
	}
	if _, err := scan.fileRepo.GetByPath(ctx, gone); err != nil {
		t.Fatalf("trash sweep ran without the inventory lock: %v", err)
	}
}
