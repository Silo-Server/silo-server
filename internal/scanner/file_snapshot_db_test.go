package scanner

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/models"
)

func fileScanGroups(t *testing.T, pool *pgxpool.Pool, folderID int) []models.ScannedMediaGroup {
	t.Helper()
	groups, _, err := NewScannedGroupRepository(pool).ListByFolder(t.Context(), folderID, "", "", 10, 0)
	if err != nil {
		t.Fatal(err)
	}
	return groups
}

// A correction can disappear while a directory scan is probing a file.
// Its old group and the group the file rejoined both have stale tallies.
func checkConcurrentGroupMerge(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	show := filepath.Join(root, "Show")
	first := filepath.Join(show, "Season 1", "Show S01E01.mkv")
	second := filepath.Join(show, "Season 1", "Show S01E02.mkv")
	writeRelinkTestMedia(t, first, 1)
	writeRelinkTestMedia(t, second, 2)
	pool, folder, scan := snapshotReconcileLibraryOfType(t, "series", root)
	overrides := NewMediaIdentityOverrideRepository(pool)
	if err := overrides.Upsert(ctx, models.MediaIdentityOverride{
		MediaFolderID: folder.ID, Scope: "file", FilePath: second, ForcedTitle: "Other", ForcedTvdbID: "123",
	}); err != nil {
		t.Fatal(err)
	}
	snapshotReconcileScan(t, scan, folder)
	rows, err := overrides.ListByFolder(ctx, folder.ID)
	if err != nil || len(rows) != 1 {
		t.Fatalf("want one file correction: %+v, %v", rows, err)
	}
	stamp := time.Now().Add(-time.Hour)
	if err := os.Chtimes(second, stamp, stamp); err != nil {
		t.Fatal(err)
	}
	other := NewScanner(NewFileRepository(pool), "", nil, 1, false, time.Hour)
	scan.markerFetcher = func(ctx context.Context, _ string) *IntroCreditsMarkers {
		if err := overrides.Delete(ctx, folder.ID, rows[0].ID); err != nil {
			t.Errorf("removing correction: %v", err)
		} else if result, err := other.ScanFolder(ctx, folder); err != nil || result.Errors != 0 {
			t.Errorf("concurrent merge: %+v, %v", result, err)
		}
		return nil
	}
	if result, err := scan.ScanSubtree(ctx, folder, show); err != nil || result.Errors != 1 {
		t.Fatalf("want one stale write: %+v, %v", result, err)
	}
	if groups := fileScanGroups(t, pool, folder.ID); len(groups) != 1 || groups[0].ObservedFileCount != 2 {
		t.Errorf("expected a single group with both episodes, got %+v", groups)
	}
}

// A file correction can commit between a directory scan's inference and
// its upsert. The rejected upsert must invalidate the old snapshots too.
func TestScanPreservesConcurrentSplitDB(t *testing.T) {
	t.Run("removed split", checkConcurrentGroupMerge)
	for _, mode := range []string{"subtree", "folder"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			root := t.TempDir()
			show := filepath.Join(root, "Show")
			changed := filepath.Join(show, "Season 1", "Show S01E02.mkv")
			writeRelinkTestMedia(t, filepath.Join(show, "Season 1", "Show S01E01.mkv"), 1)
			writeRelinkTestMedia(t, changed, 2)
			third := filepath.Join(show, "Season 1", "Show S01E03.mkv")
			writeRelinkTestMedia(t, third, 5)
			sibling := filepath.Join(root, "Sibling")
			corrected := filepath.Join(sibling, "Season 1", "Sibling S01E02.mkv")
			writeRelinkTestMedia(t, filepath.Join(sibling, "Season 1", "Sibling S01E01.mkv"), 3)
			writeRelinkTestMedia(t, corrected, 4)
			pool, folder, scan := snapshotReconcileLibraryOfType(t, "series", root)
			snapshotReconcileScan(t, scan, folder)
			// The directory scan itself makes two corrections, one in
			// the same show as the concurrent change and one elsewhere.
			correct := func(path, title, id string) error {
				return NewMediaIdentityOverrideRepository(pool).Upsert(ctx, models.MediaIdentityOverride{
					MediaFolderID: folder.ID, Scope: "file", FilePath: path, ForcedTitle: title, ForcedTvdbID: id,
				})
			}
			if err := correct(corrected, "Second", "456"); err != nil {
				t.Fatal(err)
			}
			if err := correct(third, "Third", "789"); err != nil {
				t.Fatal(err)
			}
			// Force both writes through the marker fetch. The file scan
			// finishes before either upsert, so it only sees its own split.
			stamp := time.Now().Add(-time.Hour)
			for _, path := range []string{changed, third} {
				if err := os.Chtimes(path, stamp, stamp); err != nil {
					t.Fatal(err)
				}
			}
			other := NewScanner(NewFileRepository(pool), "", nil, 1, false, time.Hour)
			var once sync.Once
			scan.markerFetcher = func(ctx context.Context, _ string) *IntroCreditsMarkers {
				once.Do(func() {
					if err := correct(changed, "Other", "123"); err != nil {
						t.Errorf("concurrent correction: %v", err)
					} else if err := other.ScanFile(ctx, changed, folder); err != nil {
						t.Errorf("concurrent file scan: %v", err)
					}
				})
				return nil
			}
			var result *ScanResult
			var err error
			if mode == "folder" {
				result, err = scan.ScanFolder(ctx, folder)
			} else {
				result, err = scan.ScanSubtree(ctx, folder, root)
			}
			if err != nil || result.Errors != 1 || result.Unchanged != 2 || result.Updated != 2 {
				t.Fatalf("want one stale write, two corrections and two unchanged episodes: %+v, %v", result, err)
			}
			for dir, want := range map[string]int{show: 3, sibling: 2} {
				location, err := NewObservedLocationRepository(pool).Get(ctx, folder.ID, dir)
				if err != nil || location == nil || location.ContentGroupCount != want || location.PrimaryContentGroupKey != "" {
					t.Errorf("wrong override target for %s: %+v, %v", filepath.Base(dir), location, err)
				}
			}
			if groups := fileScanGroups(t, pool, folder.ID); len(groups) != 5 {
				t.Errorf("expected all five groups, got %d", len(groups))
			}
		})
	}
}

// A split moves a file to another title but leaves its path alone. The old
// title's tag must not reach the new group, where matching would follow it.
func TestScanIgnoresTagsAFileWasCorrectedAwayFromDB(t *testing.T) {
	for _, wrong := range []string{"Able", "Zephyr"} { // sorted before and after the right folder
		t.Run(wrong, func(t *testing.T) {
			root := t.TempDir()
			moved := filepath.Join(root, wrong+" (2025) {tmdb-123}", wrong+" (2025).mkv")
			right := filepath.Join(root, "Harbor (2025) {imdb-tt1111111}", "Harbor (2025).mkv")
			writeRelinkTestMedia(t, moved, 1)
			writeRelinkTestMedia(t, right, 2)
			pool, folder, scan := snapshotReconcileLibraryOfType(t, "movies", root)
			if err := NewMediaIdentityOverrideRepository(pool).Upsert(t.Context(), models.MediaIdentityOverride{
				MediaFolderID: folder.ID, Scope: "file", FilePath: moved, ForcedType: "movie", ForcedTitle: "Harbor", ForcedYear: 2025, ForcedImdbID: "tt1111111",
			}); err != nil {
				t.Fatal(err)
			}
			check := func(step string) {
				t.Helper()
				groups := fileScanGroups(t, pool, folder.ID)
				if len(groups) != 1 || groups[0].ImdbID != "tt1111111" || groups[0].TmdbID != "" {
					t.Errorf("after %s want one group with only the right IMDb ID, got %+v", step, groups)
				}
			}
			snapshotReconcileScan(t, scan, folder)
			check("a full scan")
			for _, file := range []string{moved, right} {
				if err := scan.ScanFile(t.Context(), file, folder); err != nil {
					t.Fatal(err)
				}
				check("scanning " + filepath.Base(file))
			}
		})
	}
}

// A rename can commit the file row and then lose its snapshot transaction.
// On retry the old path has no row and the new one already looks unchanged.
func TestScanFileRetriesInterruptedRenameDB(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	dir := filepath.Join(root, "Harbor (2025) {tmdb-123}")
	sample := filepath.Join(dir, "Harbor (2025) - 1080p.mp4")
	old := filepath.Join(dir, "Harbor (2025) {imdb-tt1111111}.mkv")
	next := filepath.Join(dir, "Harbor (2025) - 2160p.mkv")
	writeRelinkTestMedia(t, sample, 1)
	pool, folder, scan := snapshotReconcileLibraryOfType(t, "movies", root)
	snapshotReconcileScan(t, scan, folder)
	writeRelinkTestMedia(t, old, 2)
	if err := scan.ScanFile(ctx, old, folder); err != nil {
		t.Fatal(err)
	}
	before, err := scan.fileRepo.GetByPath(ctx, old)
	if err != nil {
		t.Fatal(err)
	}
	if groups := fileScanGroups(t, pool, folder.ID); len(groups) != 1 || groups[0].ImdbID != "tt1111111" || groups[0].SampleFilePath != sample {
		t.Fatalf("expected the tag and a different sample, got %+v", groups)
	}
	if err := os.Rename(old, next); err != nil {
		t.Fatal(err)
	}

	interruptBeforeSnapshots(t, pool, folder.ID, "scanned_media_groups", func(ctx context.Context) error { return scan.ScanFile(ctx, next, folder) })
	after, err := scan.fileRepo.GetByPath(ctx, next)
	if err != nil || after.ID != before.ID {
		t.Fatalf("rename did not commit the original file row: %v", err)
	}
	// Retrying the pending check alone must not rewrite the file identity.
	paths := []string{next}
	roots := newScanRootInference(folder.Type, folder.Paths...).add(paths)
	inferred := inferGroupAssignments(paths, folder.Type, folder.ID, roots, nil)
	action, reasons, err := scan.processFile(ctx, next, folder, map[string]*scanStateFile{next: scanStateFromMediaFile(after)}, nil,
		roots[next], inferred.Assignments[next], newExternalSubtitleDirCache(folder.Type), "retry")
	if err != nil || action != actionUnchanged {
		t.Fatalf("provider-only retry changed the file: %v %v %v", action, reasons, err)
	}
	// Another rename in a folder scan must carry the pending check if
	// that scan also stops before it can commit the group snapshot.
	final := filepath.Join(dir, "Harbor (2025) - 2160p.mp4")
	if err := os.Rename(next, final); err != nil {
		t.Fatal(err)
	}
	interruptBeforeSnapshots(t, pool, folder.ID, "scanned_media_groups", func(ctx context.Context) error {
		_, err := scan.ScanFolder(ctx, folder)
		return err
	})
	for _, path := range []string{old, next, final} {
		if err := scan.ScanFile(ctx, path, folder); err != nil {
			t.Fatal(err)
		}
	}
	if groups := fileScanGroups(t, pool, folder.ID); len(groups) != 1 || groups[0].ImdbID != "" || groups[0].TmdbID != "123" || groups[0].SampleFilePath != sample {
		t.Errorf("retry should clear only the unsupported IMDb tag, got %+v", groups)
	}
}

func interruptBeforeSnapshots(t *testing.T, pool *pgxpool.Pool, folderID int, table string, run func(context.Context) error) {
	t.Helper()
	ctx := t.Context()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	if _, err := tx.Exec(ctx, snapshotFolderLockSQL(table), snapshotFolderLockArg(folderID)); err != nil {
		t.Fatal(err)
	}
	scanCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- run(scanCtx) }()
	awaitBlockedBy(t, pool, backendPID(t, tx), done)
	cancel()
	if err := <-done; err == nil {
		t.Fatal("scan succeeded while the snapshot lock was held")
	}
	// The canceled write is already queued on the server. Released too early,
	// the lock would let it commit after all.
	poll := time.NewTicker(10 * time.Millisecond)
	defer poll.Stop()
	for waiting := true; waiting; <-poll.C {
		if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE $1 = ANY(pg_blocking_pids(pid)))`,
			backendPID(t, tx)).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestScanFileRetriesInterruptedGroupChangeDB(t *testing.T) {
	t.Run("blocked departure after removing correction", checkBlockedGroupChange)
	t.Run("retry moved version", func(t *testing.T) { checkInterruptedGroupChange(t, true, true) })
	t.Run("scan only survivor", func(t *testing.T) { checkInterruptedGroupChange(t, false, false) })
	t.Run("scan sample among survivors", func(t *testing.T) { checkInterruptedGroupChange(t, false, true) })
}

func checkBlockedGroupChange(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	show := filepath.Join(root, "Show")
	first := filepath.Join(show, "Season 1", "Show S01E01.mkv")
	second := filepath.Join(show, "Season 1", "Show S01E02.mkv")
	writeRelinkTestMedia(t, first, 1)
	writeRelinkTestMedia(t, second, 2)
	pool, folder, scan := snapshotReconcileLibraryOfType(t, "series", root)
	snapshotReconcileScan(t, scan, folder)
	overrides := NewMediaIdentityOverrideRepository(pool)
	if err := overrides.Upsert(ctx, models.MediaIdentityOverride{
		MediaFolderID: folder.ID, Scope: "file", FilePath: second, ForcedTitle: "Other", ForcedTvdbID: "123",
	}); err != nil {
		t.Fatal(err)
	}
	interruptBeforeSnapshots(t, pool, folder.ID, "scanned_media_groups", func(ctx context.Context) error {
		return scan.ScanFile(ctx, second, folder)
	})
	rows, err := overrides.ListByFolder(ctx, folder.ID)
	if err != nil || len(rows) != 1 {
		t.Fatalf("want one file correction: %+v, %v", rows, err)
	}
	if err := overrides.Delete(ctx, folder.ID, rows[0].ID); err != nil {
		t.Fatal(err)
	}

	// Block only the departure retry. The directory then has a stale
	// single-group tally, even though the second episode never moved back.
	runBlockedRelink(t, "folder", pool, folder, second)
	location, err := NewObservedLocationRepository(pool).Get(ctx, folder.ID, show)
	if err != nil || location == nil || location.ContentGroupCount != 2 || location.PrimaryContentGroupKey != "" {
		t.Fatalf("blocked repair allowed an override against one group: %+v, %v", location, err)
	}
	snapshotReconcileScan(t, scan, folder)
	location, err = NewObservedLocationRepository(pool).Get(ctx, folder.ID, show)
	if err != nil || location == nil || location.ContentGroupCount != 1 || location.PrimaryContentGroupKey == "" {
		t.Errorf("retry did not restore the primary: %+v, %v", location, err)
	}
}

func checkStaleGroupWrites(t *testing.T, scan *Scanner, folder *models.MediaFolder, before *models.MediaFile, held *scanStateFile) {
	t.Helper()
	ctx, other := t.Context(), before.FilePath
	// An older scan of this same path and destination finishes after
	// the interruption. It never saw the departure from Harbor.
	overrides, err := scan.loadIdentityOverrides(ctx, folder.ID)
	if err != nil {
		t.Fatal(err)
	}
	files := []string{other}
	roots := newScanRootInference(folder.Type, folder.Paths...).add(files)
	stale := inferGroupAssignments(files, folder.Type, folder.ID, roots, overrides)
	// A subtree scan loaded the file before the move and now tries
	// to apply the override without recording a departure.
	for _, mode := range []string{"identity", "full upsert"} {
		previous := scanStateFromMediaFile(before)
		if mode == "full upsert" {
			previous.FileSize-- // Changed bytes force a fresh probe.
		}
		_, _, err := scan.processFile(ctx, other, folder, map[string]*scanStateFile{other: previous}, nil,
			roots[other], stale.Assignments[other], newExternalSubtitleDirCache(folder.Type), "")
		if err == nil {
			t.Errorf("stale %s write replaced a pending departure", mode)
		}
	}
	// A move selected before the override can also finish late.
	target := models.MediaFile{MediaFolderID: folder.ID, FilePath: filepath.Join(folder.Paths[0], "Moved.mkv")}
	if ok, err := scan.fileRepo.RelinkMovedFile(ctx, held, target); err != nil || ok {
		t.Fatalf("stale relink changed the source: %v, %v", ok, err)
	}
	if ok, err := scan.fileRepo.RetitleMovedFile(ctx, held, target); err != nil || ok {
		t.Fatalf("stale retitle changed the source: %v, %v", ok, err)
	}
	if err := seedFileSnapshots(ctx, scan.fileRepo.Pool(), folder, stale, nil, "earlier-scan", true); err != nil {
		t.Fatal(err)
	}
}

func checkInterruptedGroupChange(t *testing.T, retryMove, withSibling bool) {
	ctx := t.Context()
	root := t.TempDir()
	dir := filepath.Join(root, "Harbor (2025) {tmdb-123}")
	sample := filepath.Join(dir, "Harbor (2025) - 1080p.mp4")
	other := filepath.Join(root, "Haven {tmdb-123}", "Haven {imdb-tt1111111}.mkv")
	writeRelinkTestMedia(t, sample, 1)
	pool, folder, scan := snapshotReconcileLibraryOfType(t, "movies", root)
	snapshotReconcileScan(t, scan, folder)
	if withSibling {
		// A surviving version sorts before the sample but does not define its title.
		earlier := filepath.Join(root, "Bay {tmdb-123}", "Bay.mkv")
		writeRelinkTestMedia(t, earlier, 3)
		if err := scan.ScanFile(ctx, earlier, folder); err != nil {
			t.Fatal(err)
		}
	}
	writeRelinkTestMedia(t, other, 2)
	if err := scan.ScanFile(ctx, other, folder); err != nil {
		t.Fatal(err)
	}
	groups := fileScanGroups(t, pool, folder.ID)
	if len(groups) != 1 || groups[0].ImdbID != "tt1111111" || groups[0].SampleFilePath != sample {
		t.Fatalf("want tag from the second version, got %+v", groups)
	}
	// A sibling can supply a missing tag without replacing the sample's
	// title or erasing its year.
	if groups[0].BaseTitle != "Harbor" || groups[0].BaseYear != 2025 {
		t.Errorf("sample described as %q (%d)", groups[0].BaseTitle, groups[0].BaseYear)
	}
	before, err := scan.fileRepo.GetByPath(ctx, other)
	if err != nil {
		t.Fatal(err)
	}
	held := scanStateFromMediaFile(before)
	if retryMove {
		if err := scan.fileRepo.holdMoveSource(ctx, folder.ID, held); err != nil {
			t.Fatal(err)
		}
	}
	if err := NewMediaIdentityOverrideRepository(pool).Upsert(ctx, models.MediaIdentityOverride{
		MediaFolderID: folder.ID, Scope: "file", FilePath: other, ForcedTitle: "Other", ForcedTmdbID: "456",
	}); err != nil {
		t.Fatal(err)
	}
	interruptBeforeSnapshots(t, pool, folder.ID, "scanned_media_groups", func(ctx context.Context) error { return scan.ScanFile(ctx, other, folder) })
	moved, err := scan.fileRepo.GetByPath(ctx, other)
	if err != nil || moved.ContentGroupKey == groups[0].ContentGroupKey {
		t.Fatalf("file change did not commit: %v", err)
	}
	if retryMove {
		checkStaleGroupWrites(t, scan, folder, before, held)
	}
	paths := []string{sample}
	if retryMove {
		paths = []string{other, sample}
	}
	for _, path := range paths {
		if err := scan.ScanFile(ctx, path, folder); err != nil {
			t.Fatal(err)
		}
		if path == other {
			repaired, err := scan.fileRepo.GetByPath(ctx, path)
			if err != nil {
				t.Fatal(err)
			}
			if providerCheckPending(scanStateFromMediaFile(repaired)) {
				t.Fatal("successful retry left the provider check pending")
			}
		}
		got, err := NewScannedGroupRepository(pool).Get(ctx, folder.ID, groups[0].GroupKeyVersion, groups[0].ContentGroupKey)
		if err != nil || got == nil || got.ImdbID != "" || got.TmdbID != "123" || got.BaseTitle != "Harbor" || got.BaseYear != 2025 {
			t.Errorf("after scanning %s expected the surviving sample title, year and TMDB ID, got %+v, %v", filepath.Base(path), got, err)
		}
	}
}

// A scoped rescan of unchanged videos records sightings only while a full
// scan holds the inventory lock (see the delayed confirmation test).
// Otherwise it would rewrite each row and all its indexes on every rescan.
func TestIdleSubtreeRescanLeavesUnchangedRowsDB(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	path := filepath.Join(root, "A (2025).mkv")
	writeRelinkTestMedia(t, path, 1)
	pool, folder, scan := snapshotReconcileLibraryOfType(t, "movies", root)
	snapshotReconcileScan(t, scan, folder)
	written := func() time.Time {
		t.Helper()
		var at time.Time
		if err := pool.QueryRow(ctx, `SELECT updated_at FROM media_files WHERE file_path = $1`, path).Scan(&at); err != nil {
			t.Fatal(err)
		}
		return at
	}
	before := written()
	for _, rescan := range []func() error{
		func() error { _, err := scan.ScanSubtree(ctx, folder, root); return err },
		func() error { return scan.ScanFile(ctx, path, folder) },
	} {
		if err := rescan(); err != nil {
			t.Fatal(err)
		}
		if after := written(); !after.Equal(before) {
			t.Errorf("idle rescan rewrote the unchanged row: %v -> %v", before, after)
		}
	}
}

// A full scan can start after a scoped scan saw a file but before its
// sighting is written. Its missing pass must still retire the file.
func TestDelayedSubtreeConfirmationDoesNotHideDeletionDB(t *testing.T) {
	for _, tc := range []struct {
		name, query string
		single      bool
	}{
		{"while processing another file", "file_hash = $1 AND file_size = $2 AND extra_id IS NULL", false},
		{"before writing the batch", "UPDATE media_files SET updated_at", false},
		{"before confirming a single file", "UPDATE media_files SET updated_at", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			root := t.TempDir()
			path := filepath.Join(root, "A (2025).mkv")
			writeRelinkTestMedia(t, path, 1)
			_, folder, scan := snapshotReconcileLibraryOfType(t, "movies", root)
			snapshotReconcileScan(t, scan, folder)
			row, err := scan.fileRepo.GetByPath(ctx, path)
			if err != nil {
				t.Fatal(err)
			}
			writeRelinkTestMedia(t, filepath.Join(root, "B (2024).mkv"), 2)
			// Scoped scans write sightings only while a full scan holds
			// the inventory lock, as the later inventory's scan would.
			inventory, err := scan.fileRepo.holdFullScanInventory(ctx, folder.ID)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = inventory.Release(ctx) }()
			var inventoryAt time.Time
			scoped := newHookedScanner(t, "", tc.query, func() {
				if err := os.Remove(path); err != nil {
					t.Error(err)
					return
				}
				at, err := scan.scanInventoryTime(ctx)
				if err != nil {
					t.Error(err)
				}
				inventoryAt = at
			})
			scoped.SetWorkers(1)
			if tc.single {
				err = scoped.ScanFile(ctx, path, folder)
			} else {
				_, err = scoped.ScanSubtree(ctx, folder, root)
			}
			if err != nil {
				t.Fatal(err)
			}
			if inventoryAt.IsZero() {
				t.Fatal("did not start a later inventory")
			}
			if err := scan.fileRepo.MarkMissingWrittenBefore(ctx, folder.ID, row.ID, path, time.Now(), inventoryAt); err != nil {
				t.Fatalf("older scoped sighting hid a deletion from a newer inventory: %v", err)
			}
		})
	}
}

// An unchanged extra needs no write, but a scoped scan that saw it must still
// keep it from a full scan that missed it while it was away, also when its owner
// is unknown. One deleted again after the scan looked must still go missing.
func TestScopedScanKeepsExtraFromFullScanDB(t *testing.T) {
	const film = "Film (2020)/Film (2020)"
	// The extras pass looks the trailer's owner up after it saw the file.
	const ownerLookup = "WITH candidates AS ("
	for _, full := range []string{"missed it before", "missed one without an owner", "missed it before and it is deleted again", "started meanwhile"} {
		for _, scope := range []string{"file", "folder"} {
			t.Run(full+"/"+scope, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
				defer cancel()
				pool := newScannerTestPool(t)
				lib := newBatchedScanLibrary(t, pool, "movies", []string{film + ".mkv", film + "-trailer.mkv"}, 1)
				lib.scanner.ffprobePath = writeNoVideoTestProbe(t).path
				lib.scan("first scan")
				item := fmt.Sprintf("extra-sighting-%d", lib.folder.ID)
				t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = $1`, item) })
				exec := func(query string, args ...any) {
					t.Helper()
					if _, err := pool.Exec(ctx, query, args...); err != nil {
						t.Error(err)
					}
				}
				exec(`INSERT INTO media_items (content_id, type, title, status) VALUES ($1, 'movie', 'Film', 'matched')`, item)
				exec(`UPDATE media_files SET content_id = $2 WHERE media_folder_id = $1 AND extra_id IS NULL`, lib.folder.ID, item)
				exec(`DELETE FROM movie_match_queue WHERE media_folder_id = $1`, lib.folder.ID)
				lib.scan("attach the trailer")

				trailer, away := filepath.Join(lib.root, film+"-trailer.mkv"), filepath.Join(t.TempDir(), "trailer.mkv")
				move := func(from, to string) {
					t.Helper()
					if err := os.Rename(from, to); err != nil {
						t.Error(err)
					}
				}
				scoped := func(scan *Scanner) {
					t.Helper()
					var err error
					if scope == "file" {
						err = scan.ScanFile(ctx, trailer, lib.folder)
					} else {
						_, err = scan.ScanSubtree(ctx, lib.folder, filepath.Dir(trailer))
					}
					if err != nil {
						t.Error(err)
					}
				}
				// marking runs before the full scan marks what it missed.
				fullScan := func(marking func()) {
					t.Helper()
					if _, err := newHookedScanner(t, lib.scanner.ffprobePath, "SET missing_since = $", marking).ScanFolder(ctx, lib.folder); err != nil {
						t.Error(err)
					}
				}
				ran, gone := false, false
				if strings.HasSuffix(full, "without an owner") {
					exec(`UPDATE media_files SET content_id = NULL WHERE media_folder_id = $1 AND extra_id IS NULL`, lib.folder.ID)
				}
				switch full {
				case "missed it before", "missed one without an owner":
					move(trailer, away)
					fullScan(func() {
						ran = true
						move(away, trailer)
						scoped(lib.scanner)
					})
				case "missed it before and it is deleted again":
					gone = true
					move(trailer, away)
					fullScan(func() {
						move(away, trailer)
						scoped(newHookedScanner(t, lib.scanner.ffprobePath, ownerLookup, func() {
							ran = true
							move(trailer, away)
						}))
					})
				case "started meanwhile":
					walked, proceed, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
					scoped(newHookedScanner(t, lib.scanner.ffprobePath, ownerLookup, func() {
						move(trailer, away)
						go func() {
							defer close(done)
							fullScan(func() {
								close(walked)
								<-proceed
							})
						}()
						select {
						case <-walked:
							ran = true
						case <-done:
						}
						move(away, trailer)
					}))
					close(proceed)
					<-done
				}
				row, err := lib.scanner.fileRepo.GetByPath(ctx, trailer)
				if err != nil {
					t.Fatal(err)
				}
				if !ran || (row.MissingSince != nil) != gone {
					t.Fatalf("hook ran = %v, trailer marked missing = %v; want missing = %v", ran, row.MissingSince != nil, gone)
				}
			})
		}
	}
}

// Without a full scan there is nothing to keep an extra from, so a scoped scan
// must not write the row of an unchanged one, also when another extra beside it
// stays missing.
func TestScopedScanLeavesUnchangedExtraAloneDB(t *testing.T) {
	pool := newScannerTestPool(t)
	lib := newBatchedScanLibrary(t, pool, "movies", []string{"Film (2020)/Film (2020).mkv", "Film (2020)/One-trailer.mkv", "Film (2020)/Two-trailer.mkv"}, 500)
	lib.scanner.ffprobePath = writeNoVideoTestProbe(t).path
	lib.scan("first scan")
	item := fmt.Sprintf("extra-alone-%d", lib.folder.ID)
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = $1`, item) })
	for _, step := range []struct {
		statement string
		args      []any
	}{
		{`INSERT INTO media_items (content_id, type, title, status) VALUES ($1, 'movie', 'Film', 'matched')`, []any{item}},
		{`UPDATE media_files SET content_id = $2 WHERE media_folder_id = $1 AND extra_id IS NULL`, []any{lib.folder.ID, item}},
	} {
		if _, err := pool.Exec(t.Context(), step.statement, step.args...); err != nil {
			t.Fatal(err)
		}
	}
	lib.scan("attach the trailers")
	// Without an owner, neither trailer is handled any further. The missing one
	// has another file on disk than its row describes.
	for _, statement := range []string{
		`UPDATE media_files SET content_id = NULL WHERE media_folder_id = $1 AND extra_id IS NULL`,
		`UPDATE media_files SET missing_since = now(), file_size = file_size + 1 WHERE media_folder_id = $1 AND file_path LIKE '%/Two-trailer.mkv'`,
	} {
		if _, err := pool.Exec(t.Context(), statement, lib.folder.ID); err != nil {
			t.Fatal(err)
		}
	}
	version := func() []string {
		return lib.lines("row version", `SELECT xmin::text FROM media_files WHERE media_folder_id = $1 AND file_path LIKE '%/One-trailer.mkv'`)
	}
	before := version()
	if _, err := lib.scanner.ScanSubtree(t.Context(), lib.folder, filepath.Join(lib.root, "Film (2020)")); err != nil {
		t.Fatal(err)
	}
	if after := version(); !slices.Equal(after, before) {
		t.Errorf("the unchanged trailer's row was written: version %v, then %v", before, after)
	}
}

// newHookedScanner returns a scanner on its own pool that runs fn before its
// first query containing match. It stands in for a scan on any node.
func newHookedScanner(t *testing.T, ffprobe, match string, fn func()) *Scanner {
	t.Helper()
	cfg, err := pgxpool.ParseConfig(os.Getenv("SILO_TEST_DATABASE_URL"))
	if err != nil {
		t.Fatalf("parse database URL: %v", err)
	}
	cfg.ConnConfig.Tracer = &queryOnceHook{match: match, fn: fn}
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatalf("connect hooked pool: %v", err)
	}
	t.Cleanup(pool.Close)
	return NewScanner(NewFileRepository(pool), ffprobe, nil, 2, false, time.Hour)
}

// queryOnceHook runs fn once, before the first query whose SQL contains match.
type queryOnceHook struct {
	match string
	once  sync.Once
	fn    func()
}

func (h *queryOnceHook) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if strings.Contains(data.SQL, h.match) {
		h.once.Do(h.fn)
	}
	return ctx
}

func (*queryOnceHook) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// A migration can mark a cataloged file for a new probe. When that probe
// fails, a full scan that missed the file earlier must still not hide it. A
// file deleted while the probe runs must still be marked missing.
func TestFailedProbeKeepsFileFromOlderFullScanDB(t *testing.T) {
	for _, tc := range []struct {
		name         string
		single, gone bool
	}{
		{"file scan", true, false},
		{"folder scan", false, false},
		{"file scan, deleted during the probe", true, true},
		{"folder scan, deleted during the probe", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			root, away := t.TempDir(), t.TempDir()
			path, moved := filepath.Join(root, "A (2025).mkv"), filepath.Join(away, "A.mkv")
			writeRelinkTestMedia(t, path, 1)
			writeRelinkTestMedia(t, filepath.Join(root, "B (2024).mkv"), 2)
			pool, folder, scan := snapshotReconcileLibraryOfType(t, "movies", root)
			snapshotReconcileScan(t, scan, folder)
			if _, err := pool.Exec(ctx, `UPDATE media_files SET probe_source = NULL, probe_updated_at = now(), duration = 60,
				container = 'mkv', codec_video = 'h264' WHERE media_folder_id = $1`, folder.ID); err != nil {
				t.Fatal(err)
			}

			ffprobe, probed := filepath.Join(away, "ffprobe"), filepath.Join(away, "probed")
			remove := ""
			if tc.gone {
				remove = "rm -f '" + path + "'; "
			}
			writeFakeTool(t, ffprobe, "#!/bin/sh\ncase \"$*\" in *'A (2025)'*) "+remove+"touch '"+probed+"' ;; esac\necho 'Input/output error' >&2\nexit 1\n")
			repair := NewScanner(scan.fileRepo, ffprobe, nil, 2, false, time.Hour)
			if err := os.Rename(path, moved); err != nil {
				t.Fatal(err)
			}
			full := newHookedScanner(t, "", "SET missing_since = $", func() {
				err := os.Rename(moved, path)
				if err == nil && tc.single {
					err = repair.ScanFile(ctx, path, folder)
				} else if err == nil {
					_, err = repair.ScanSubtree(ctx, folder, root)
				}
				if err != nil {
					t.Error(err)
				}
			})
			if _, err := full.ScanFolder(ctx, folder); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(probed); err != nil {
				t.Fatal("the marked file was not probed again")
			}
			row, err := scan.fileRepo.GetByPath(ctx, path)
			if err != nil {
				t.Fatal(err)
			}
			if (row.MissingSince != nil) != tc.gone || row.Duration != 60 {
				t.Fatalf("missing = %v, duration %d; want missing = %v and the stored details", row.MissingSince != nil, row.Duration, tc.gone)
			}
		})
	}
}
