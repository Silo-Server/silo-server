package scanner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/models"
)

// A file override puts the third episode in a separate group at the same
// location. Scanning the second must neither replace the first as the sample
// nor make its group the only one at that location.
func TestScanFileKeepsSharedSnapshotsDB(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	show := filepath.Join(root, "Show")
	episode := func(n int) string { return filepath.Join(show, "Season 1", fmt.Sprintf("Show S01E%02d.mkv", n)) }
	for n := 1; n <= 3; n++ {
		writeRelinkTestMedia(t, episode(n), byte(n))
	}
	pool, folder, scan := snapshotReconcileLibraryOfType(t, "series", root)
	if err := NewMediaIdentityOverrideRepository(pool).Upsert(ctx, models.MediaIdentityOverride{
		MediaFolderID: folder.ID, Scope: "file", FilePath: episode(3), ForcedTitle: "Other", ForcedTvdbID: "123",
	}); err != nil {
		t.Fatal(err)
	}
	snapshotReconcileScan(t, scan, folder)
	var lastSeen time.Time
	check := func() {
		t.Helper()
		location, err := NewObservedLocationRepository(pool).Get(ctx, folder.ID, show)
		if err != nil || location == nil {
			t.Fatalf("read location: %v, %v", location, err)
		}
		if !lastSeen.IsZero() && !location.LastSeenAt.Equal(lastSeen) {
			t.Error("unchanged split location was rewritten")
		}
		lastSeen = location.LastSeenAt
		if location.ObservedFileCount != 3 || location.SampleFilePath != episode(1) ||
			location.ContentGroupCount != 2 || location.PrimaryContentGroupKey != "" || location.PrimaryGroupKeyVersion != 0 {
			t.Errorf("want three files, first episode sample and two groups without a primary, got %+v", location)
		}
		groups, _, err := NewScannedGroupRepository(pool).ListByFolder(ctx, folder.ID, "", "", 10, 0)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.ContainsFunc(groups, func(g models.ScannedMediaGroup) bool {
			return g.SampleFilePath == episode(1) && g.ObservedFileCount == 2
		}) {
			t.Errorf("want a two-file group with first episode sample, got %+v", groups)
		}
	}
	check()
	// A directory scan writes locations and links in separate transactions.
	// Even if it stopped before linking the second group, overrides must
	// remain blocked by the two groups in media_files.
	if _, err := pool.Exec(ctx, `DELETE FROM media_group_locations WHERE media_folder_id = $1`, folder.ID); err != nil {
		t.Fatal(err)
	}
	if err := scan.ScanFile(ctx, episode(2), folder); err != nil {
		t.Fatal(err)
	}
	check()

	// An interrupted walk may have written the second group's file but
	// left both the original primary and the original set of links.
	if _, err := pool.Exec(ctx, `UPDATE observed_media_locations l
		SET content_group_count = 1, primary_group_key_version = f.group_key_version,
			primary_content_group_key = f.content_group_key
		FROM media_files f WHERE l.media_folder_id = $1 AND f.media_folder_id = $1 AND f.file_path = $2`,
		folder.ID, episode(2)); err != nil {
		t.Fatal(err)
	}
	lastSeen = time.Time{}
	if err := scan.ScanFile(ctx, episode(2), folder); err != nil {
		t.Fatal(err)
	}
	check()
}

func TestScanFileRefreshesGroupOverrideDB(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	path := filepath.Join(root, "Harbor (2025)", "Harbor (2025).mkv")
	writeRelinkTestMedia(t, path, 1)
	pool, folder, scan := snapshotReconcileLibraryOfType(t, "movies", root)
	snapshotReconcileScan(t, scan, folder)
	group := func() models.ScannedMediaGroup {
		t.Helper()
		rows, _, err := NewScannedGroupRepository(pool).ListByFolder(ctx, folder.ID, "", "", 10, 0)
		if err != nil || len(rows) != 1 {
			t.Fatalf("want one group, got %v, %v", rows, err)
		}
		return rows[0]
	}
	initial := group()
	overrides := NewMediaGroupOverrideRepository(pool)
	if err := overrides.Upsert(ctx, models.MediaGroupOverride{
		MediaFolderID: folder.ID, GroupKeyVersion: initial.GroupKeyVersion,
		ContentGroupKey: initial.ContentGroupKey, ForcedTmdbID: "123",
	}); err != nil {
		t.Fatal(err)
	}
	snapshotReconcileScan(t, scan, folder)
	if got := group(); got.TmdbID != "123" {
		t.Fatalf("manual match missing: %+v", got)
	}
	if err := overrides.Delete(ctx, folder.ID, initial.GroupKeyVersion, initial.ContentGroupKey); err != nil {
		t.Fatal(err)
	}
	if err := scan.ScanFile(ctx, path, folder); err != nil {
		t.Fatal(err)
	}
	if got := group(); got.TmdbID != initial.TmdbID || got.OverrideSource != initial.OverrideSource {
		t.Errorf("removed match retained: tmdb=%q, source=%q", got.TmdbID, got.OverrideSource)
	}
}

func TestScanFileSurfacesConflictingTitleDB(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	dir := filepath.Join(root, "On Fire (2024)")
	first := filepath.Join(dir, "On Fire (2024).mkv")
	writeRelinkTestMedia(t, first, 1)
	// Neither clean version can settle the conflict on its own.
	copyPath := filepath.Join(dir, "On Fire (2024).mp4")
	writeRelinkTestMedia(t, copyPath, 3)
	pool, folder, scan := snapshotReconcileLibraryOfType(t, "movies", root)
	snapshotReconcileScan(t, scan, folder)
	second := filepath.Join(dir, "Soul on Fire (2025).mkv")
	writeRelinkTestMedia(t, second, 2)
	if err := scan.ScanFile(ctx, second, folder); err != nil {
		t.Fatal(err)
	}
	if err := scan.ScanFile(ctx, first, folder); err != nil {
		t.Fatal(err)
	}
	groups, _, err := NewScannedGroupRepository(pool).ListByFolder(ctx, folder.ID, "", "", 10, 0)
	if err != nil || len(groups) != 1 {
		t.Fatalf("want one group, got %v, %v", groups, err)
	}
	if groups[0].State != "ambiguous" {
		t.Errorf("conflicting title left group %q", groups[0].State)
	}
	location, err := NewObservedLocationRepository(pool).Get(ctx, folder.ID, dir)
	if err != nil || location == nil || location.State != "ambiguous" {
		t.Errorf("want ambiguous location, got %+v, %v", location, err)
	}
	// Correcting just the clean file does not resolve its sibling.
	if err := NewMediaIdentityOverrideRepository(pool).Upsert(ctx, models.MediaIdentityOverride{
		MediaFolderID: folder.ID, Scope: "file", FilePath: first, ForcedTitle: "On Fire",
	}); err != nil {
		t.Fatal(err)
	}
	if err := scan.ScanFile(ctx, first, folder); err != nil {
		t.Fatal(err)
	}
	if got := fileScanGroups(t, pool, folder.ID); len(got) != 1 || got[0].State != groupStateAmbiguous {
		t.Fatalf("file override hid sibling conflict: %+v", got)
	}
	if err := NewMediaIdentityOverrideRepository(pool).Upsert(ctx, models.MediaIdentityOverride{
		MediaFolderID: folder.ID, Scope: "file", FilePath: second, ForcedTitle: "Other", ForcedTmdbID: "123",
	}); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{second, first, copyPath} {
		if err := scan.ScanFile(ctx, path, folder); err != nil {
			t.Fatal(err)
		}
	}
	current, _, err := NewScannedGroupRepository(pool).ListByFolder(ctx, folder.ID, "", "", 10, 0)
	if err != nil || !slices.ContainsFunc(current, func(g models.ScannedMediaGroup) bool {
		return g.ContentGroupKey == groups[0].ContentGroupKey && g.State == groupStateResolved
	}) {
		t.Errorf("original movie should be resolved after its conflicting sibling leaves: %v", err)
	}
}

func TestScanFileChangesGroupDB(t *testing.T) {
	for _, tc := range []struct {
		name       string
		wantGroups int
	}{
		{"reclassify only file", 1},
		{"add file in another group", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			root := t.TempDir()
			dir := filepath.Join(root, "Show")
			first := filepath.Join(dir, "Season 1", "Show S01E01.mkv")
			writeRelinkTestMedia(t, first, 1)
			pool, folder, scan := snapshotReconcileLibraryOfType(t, "series", root)
			snapshotReconcileScan(t, scan, folder)
			target := first
			if tc.wantGroups == 2 {
				target = filepath.Join(dir, "Season 1", "Show S01E02.mkv")
				writeRelinkTestMedia(t, target, 2)
			}
			if err := NewMediaIdentityOverrideRepository(pool).Upsert(ctx, models.MediaIdentityOverride{
				MediaFolderID: folder.ID, Scope: "file", FilePath: target, ForcedTitle: "Other", ForcedTvdbID: "123",
			}); err != nil {
				t.Fatal(err)
			}
			if err := scan.ScanFile(ctx, target, folder); err != nil {
				t.Fatal(err)
			}
			location, err := NewObservedLocationRepository(pool).Get(ctx, folder.ID, dir)
			if err != nil || location == nil || location.ContentGroupCount != tc.wantGroups ||
				(location.PrimaryContentGroupKey != "") != (tc.wantGroups == 1) || location.State != groupStateResolved {
				t.Errorf("want %d resolved groups and a primary only for a single group, got %+v, %v", tc.wantGroups, location, err)
			}
			if groups := fileScanGroups(t, pool, folder.ID); len(groups) != tc.wantGroups {
				t.Errorf("got %d override targets, want %d", len(groups), tc.wantGroups)
			}
			if tc.wantGroups == 2 {
				// Moving the other episode into the same group removes the split.
				if err := NewMediaIdentityOverrideRepository(pool).Upsert(ctx, models.MediaIdentityOverride{
					MediaFolderID: folder.ID, Scope: "file", FilePath: first, ForcedTitle: "Other", ForcedTvdbID: "123",
				}); err != nil {
					t.Fatal(err)
				}
				if err := scan.ScanFile(ctx, first, folder); err != nil {
					t.Fatal(err)
				}
				location, err = NewObservedLocationRepository(pool).Get(ctx, folder.ID, dir)
				if err != nil || location == nil || location.ContentGroupCount != 1 || location.PrimaryContentGroupKey == "" {
					t.Errorf("want one override target after both files move, got %+v, %v", location, err)
				}
			}
		})
	}
}

func fileScanGroups(t *testing.T, pool *pgxpool.Pool, folderID int) []models.ScannedMediaGroup {
	t.Helper()
	groups, _, err := NewScannedGroupRepository(pool).ListByFolder(t.Context(), folderID, "", "", 10, 0)
	if err != nil {
		t.Fatal(err)
	}
	return groups
}

func TestScanFileRetiresEmptyConflictDB(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	dir := filepath.Join(root, "On Fire (2024)")
	first := filepath.Join(dir, "On Fire (2024).mkv")
	conflict := filepath.Join(dir, "Soul on Fire (2025).mkv")
	writeRelinkTestMedia(t, first, 1)
	pool, folder, scan := snapshotReconcileLibraryOfType(t, "movies", root)
	snapshotReconcileScan(t, scan, folder)
	writeRelinkTestMedia(t, conflict, 2)
	if err := scan.ScanFile(ctx, conflict, folder); err != nil {
		t.Fatal(err)
	}
	if groups := fileScanGroups(t, pool, folder.ID); len(groups) != 1 || groups[0].State != groupStateAmbiguous {
		t.Fatalf("expected one ambiguous group, got %+v", groups)
	}
	for _, path := range []string{first, conflict} {
		if err := NewMediaIdentityOverrideRepository(pool).Upsert(ctx, models.MediaIdentityOverride{
			MediaFolderID: folder.ID, Scope: "file", FilePath: path, ForcedTitle: "Other", ForcedTmdbID: "123",
		}); err != nil {
			t.Fatal(err)
		}
		if err := scan.ScanFile(ctx, path, folder); err != nil {
			t.Fatal(err)
		}
	}
	if groups := fileScanGroups(t, pool, folder.ID); len(groups) != 1 || groups[0].TmdbID != "123" {
		t.Fatalf("expected only the new override target, got %+v", groups)
	}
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

// One version was deleted and the survivor corrected while a directory
// scan probed it. The rejected write must not leave the deleted version
// counted at the location after the scan marks it missing.
func TestScanRepairsConflictedLocationAfterMissingPassDB(t *testing.T) {
	for _, mode := range []string{"subtree", "folder"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			root := t.TempDir()
			dir := filepath.Join(root, "Harbor (2025)")
			survivor := filepath.Join(dir, "Harbor (2025) - 1080p.mkv")
			removed := filepath.Join(dir, "Harbor (2025) - 720p.mkv")
			writeRelinkTestMedia(t, survivor, 1)
			writeRelinkTestMedia(t, removed, 2)
			pool, folder, scan := snapshotReconcileLibraryOfType(t, "movies", root)
			snapshotReconcileScan(t, scan, folder)
			if err := os.Remove(removed); err != nil {
				t.Fatal(err)
			}
			stamp := time.Now().Add(-time.Hour)
			if err := os.Chtimes(survivor, stamp, stamp); err != nil {
				t.Fatal(err)
			}
			other := NewScanner(NewFileRepository(pool), "", nil, 1, false, time.Hour)
			var once sync.Once
			scan.markerFetcher = func(ctx context.Context, _ string) *IntroCreditsMarkers {
				once.Do(func() {
					if err := NewMediaIdentityOverrideRepository(pool).Upsert(ctx, models.MediaIdentityOverride{
						MediaFolderID: folder.ID, Scope: "file", FilePath: survivor, ForcedTitle: "Other", ForcedTmdbID: "999",
					}); err != nil {
						t.Errorf("concurrent correction: %v", err)
					} else if err := other.ScanFile(ctx, survivor, folder); err != nil {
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
			if err != nil || result.Errors != 1 {
				t.Fatalf("want one stale write: %+v, %v", result, err)
			}
			current, err := NewFileRepository(pool).GetByPath(ctx, survivor)
			if err != nil {
				t.Fatal(err)
			}
			location, err := NewObservedLocationRepository(pool).Get(ctx, folder.ID, dir)
			if err != nil || location == nil {
				t.Fatalf("read location: %+v, %v", location, err)
			}
			if location.ContentGroupCount != 1 || location.PrimaryContentGroupKey != current.ContentGroupKey {
				t.Errorf("want the corrected survivor as the only group, got %d groups with primary %q (survivor %q)",
					location.ContentGroupCount, location.PrimaryContentGroupKey, current.ContentGroupKey)
			}
		})
	}
}

// A version moved out of a split folder keeps its group, so no departure
// repairs the folder it left. The move must count that folder again, whether
// a file scan or a directory scan of the destination finds it.
func TestScanFileMoveRepairsLeftLocationDB(t *testing.T) {
	for _, mode := range []string{"file", "subtree"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			root := t.TempDir()
			mixed := filepath.Join(root, "Mixed")
			moving := filepath.Join(mixed, "Bay (2025) {tmdb-123}.mkv")
			writeRelinkTestMedia(t, filepath.Join(root, "Harbor (2025) {tmdb-123}", "Harbor (2025).mkv"), 1)
			writeRelinkTestMedia(t, moving, 2)
			writeRelinkTestMedia(t, filepath.Join(mixed, "Keeper (2021) {tmdb-456}.mkv"), 3)
			pool, folder, scan := snapshotReconcileLibraryOfType(t, "movies", root)
			snapshotReconcileScan(t, scan, folder)
			locations := NewObservedLocationRepository(pool)
			if before, err := locations.Get(ctx, folder.ID, mixed); err != nil || before == nil || before.ContentGroupCount != 2 {
				t.Fatalf("want a split folder before the move: %+v, %v", before, err)
			}
			original, err := scan.fileRepo.GetByPath(ctx, moving)
			if err != nil {
				t.Fatal(err)
			}
			moved := filepath.Join(root, "Bay", "Bay (2025) {tmdb-123}.mkv")
			if err := os.MkdirAll(filepath.Dir(moved), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(moving, moved); err != nil {
				t.Fatal(err)
			}
			if mode == "file" {
				err = scan.ScanFile(ctx, moved, folder)
			} else {
				_, err = scan.ScanSubtree(ctx, folder, filepath.Dir(moved))
			}
			if err != nil {
				t.Fatal(err)
			}
			if row, err := scan.fileRepo.GetByPath(ctx, moved); err != nil || row.ID != original.ID || row.ContentGroupKey != original.ContentGroupKey {
				t.Fatalf("want the row moved within its group: %+v, %v", row, err)
			}
			keeper, err := scan.fileRepo.GetByPath(ctx, filepath.Join(mixed, "Keeper (2021) {tmdb-456}.mkv"))
			if err != nil {
				t.Fatal(err)
			}
			after, err := locations.Get(ctx, folder.ID, mixed)
			if err != nil || after == nil || after.ContentGroupCount != 1 || after.PrimaryContentGroupKey != keeper.ContentGroupKey {
				t.Errorf("folder left by the move still counts it: %+v, %v", after, err)
			}
		})
	}
}

// A group sampled in one folder and linked from another carries that
// folder's repair. An interrupted directory scan can leave its sample folder
// stale, and a file scan in the linked folder must still count it again.
func TestScanFileRepairsLinkedGroupSampleFolderDB(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	harbor := filepath.Join(root, "Harbor")
	keeper := filepath.Join(root, "Mixed", "Keeper (2021) {tmdb-456}.mkv")
	writeRelinkTestMedia(t, filepath.Join(harbor, "Harbor (2025) {tmdb-123}.mkv"), 1)
	writeRelinkTestMedia(t, filepath.Join(root, "Mixed", "Bay (2025) {tmdb-123}.mkv"), 2)
	writeRelinkTestMedia(t, keeper, 3)
	pool, folder, scan := snapshotReconcileLibraryOfType(t, "movies", root)
	snapshotReconcileScan(t, scan, folder)
	intruder := filepath.Join(harbor, "Intruder (2019) {tmdb-999}.mkv")
	writeRelinkTestMedia(t, intruder, 4)
	if err := scan.ScanFile(ctx, intruder, folder); err != nil {
		t.Fatal(err)
	}
	row, err := scan.fileRepo.GetByPath(ctx, intruder)
	if err != nil || row.ObservedRootPath != harbor || !strings.HasSuffix(row.ContentGroupKey, "tmdb-999") {
		t.Fatalf("want a second title in the sample folder: %+v, %v", row, err)
	}
	// The interrupted walk wrote the new title's file but not its location.
	if _, err := pool.Exec(ctx, `UPDATE observed_media_locations l
		SET content_group_count = 1, primary_group_key_version = g.group_key_version,
			primary_content_group_key = g.content_group_key
		FROM scanned_media_groups g WHERE l.media_folder_id = $1 AND g.media_folder_id = $1
			AND l.observed_root_path = $2 AND g.sample_observed_root_path = $2 AND g.content_group_key LIKE '%tmdb-123'`,
		folder.ID, harbor); err != nil {
		t.Fatal(err)
	}
	if err := scan.ScanFile(ctx, keeper, folder); err != nil {
		t.Fatal(err)
	}
	location, err := NewObservedLocationRepository(pool).Get(ctx, folder.ID, harbor)
	if err != nil || location == nil || location.ContentGroupCount != 2 || location.PrimaryContentGroupKey != "" {
		t.Errorf("stale sample folder kept one group and a primary: %+v, %v", location, err)
	}
}

// A flat library keeps every title at its root. A file scan there must not
// recount the whole root while it stays split, which sorts every file, but
// must count it again once only one title is left.
func TestScanFileKeepsSplitRootCountsUntilItStopsSplitDB(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	titles := []string{"Alpha (2020).mkv", "Bravo (2021).mkv", "Charlie (2022).mkv"}
	for i, title := range titles {
		writeRelinkTestMedia(t, filepath.Join(root, title), byte(i+1))
	}
	pool, folder, scan := snapshotReconcileLibraryOfType(t, "movies", root)
	snapshotReconcileScan(t, scan, folder)
	locations := NewObservedLocationRepository(pool)
	if before, err := locations.Get(ctx, folder.ID, root); err != nil || before == nil || before.ContentGroupCount != 3 {
		t.Fatalf("want three titles at the root: %+v, %v", before, err)
	}
	// A stored count the last directory scan wrote stays while the root is split.
	if _, err := pool.Exec(ctx, `UPDATE observed_media_locations SET content_group_count = 7
		WHERE media_folder_id = $1 AND observed_root_path = $2`, folder.ID, root); err != nil {
		t.Fatal(err)
	}
	if err := scan.ScanFile(ctx, filepath.Join(root, titles[0]), folder); err != nil {
		t.Fatal(err)
	}
	if kept, err := locations.Get(ctx, folder.ID, root); err != nil || kept == nil || kept.ContentGroupCount != 7 || kept.PrimaryContentGroupKey != "" {
		t.Errorf("file scan recounted a root that stayed split: %+v, %v", kept, err)
	}
	for _, title := range titles[1:] {
		if err := os.Remove(filepath.Join(root, title)); err != nil {
			t.Fatal(err)
		}
		if err := scan.ScanFile(ctx, filepath.Join(root, title), folder); err != nil {
			t.Fatal(err)
		}
	}
	if err := scan.ScanFile(ctx, filepath.Join(root, titles[0]), folder); err != nil {
		t.Fatal(err)
	}
	last, err := scan.fileRepo.GetByPath(ctx, filepath.Join(root, titles[0]))
	if err != nil {
		t.Fatal(err)
	}
	if one, err := locations.Get(ctx, folder.ID, root); err != nil || one == nil || one.ContentGroupCount != 1 || one.PrimaryContentGroupKey != last.ContentGroupKey {
		t.Errorf("want the remaining title counted as the root's only group: %+v, %v", one, err)
	}
}

func TestScanFileOverlappingGroupChangeDB(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	dir := snapshotReconcileMovie(t, root, "Harbor (2025)", 1)
	path := filepath.Join(dir, "Harbor (2025).mkv")
	pool, folder, scan := snapshotReconcileLibraryOfType(t, "movies", root)
	snapshotReconcileScan(t, scan, folder)

	// Pause the file scan between its file write and its snapshot batch.
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	if _, err := tx.Exec(ctx, snapshotFolderLockSQL("scanned_media_groups"), snapshotFolderLockArg(folder.ID)); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- scan.ScanFile(ctx, path, folder) }()
	awaitBlockedBy(t, pool, backendPID(t, tx), done)
	if _, err := tx.Exec(ctx, `UPDATE media_files SET content_group_key = 'newer', group_key_version = 2
		WHERE media_folder_id = $1 AND file_path = $2`, folder.ID, path); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	got, err := NewObservedLocationRepository(pool).Get(ctx, folder.ID, dir)
	if err != nil || got == nil || got.ContentGroupCount != 1 || got.PrimaryGroupKeyVersion != 2 || got.PrimaryContentGroupKey != "newer" {
		t.Errorf("stale scan displaced the current primary: %+v, %v", got, err)
	}
}

func TestScanFileRetiresReplacedConflictDB(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	dir := filepath.Join(root, "On Fire (2024)")
	old := filepath.Join(dir, "Soul on Fire (2025).mkv")
	writeRelinkTestMedia(t, old, 1)
	pool, folder, scan := snapshotReconcileLibraryOfType(t, "movies", root)
	snapshotReconcileScan(t, scan, folder)
	groups := fileScanGroups(t, pool, folder.ID)
	if len(groups) != 1 || groups[0].State != groupStateAmbiguous {
		t.Fatalf("expected one ambiguous group, got %+v", groups)
	}
	override := NewMediaGroupOverrideRepository(pool)
	g := groups[0]
	if err := override.Upsert(ctx, models.MediaGroupOverride{
		MediaFolderID: folder.ID, GroupKeyVersion: g.GroupKeyVersion, ContentGroupKey: g.ContentGroupKey, ForcedTitle: "On Fire",
	}); err != nil {
		t.Fatal(err)
	}
	if err := scan.ScanFile(ctx, old, folder); err != nil {
		t.Fatal(err)
	}
	location, err := NewObservedLocationRepository(pool).Get(ctx, folder.ID, dir)
	if err != nil || location == nil || location.State != groupStateResolved {
		t.Errorf("sole corrected file left location ambiguous: %+v, %v", location, err)
	}
	if err := override.Delete(ctx, folder.ID, g.GroupKeyVersion, g.ContentGroupKey); err != nil {
		t.Fatal(err)
	}
	if err := scan.ScanFile(ctx, old, folder); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(old); err != nil {
		t.Fatal(err)
	}
	if err := scan.ScanFile(ctx, old, folder); err != nil {
		t.Fatal(err)
	}
	next := filepath.Join(dir, "Other (2025).mkv")
	writeRelinkTestMedia(t, next, 2)
	if err := NewMediaIdentityOverrideRepository(pool).Upsert(ctx, models.MediaIdentityOverride{
		MediaFolderID: folder.ID, Scope: "file", FilePath: next, ForcedTitle: "Other", ForcedTmdbID: "123",
	}); err != nil {
		t.Fatal(err)
	}
	if err := scan.ScanFile(ctx, next, folder); err != nil {
		t.Fatal(err)
	}
	if got := fileScanGroups(t, pool, folder.ID); len(got) != 1 || got[0].SampleFilePath != next {
		t.Errorf("want only the replacement group, got %d groups", len(got))
	}
}

func TestScanFileRepairsSplitSampleDB(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	const title = "On Fire (2024)"
	a := snapshotReconcileMovie(t, filepath.Join(root, "A"), title, 1)
	b := snapshotReconcileMovie(t, filepath.Join(root, "B"), title, 2)
	pool, folder, scan := snapshotReconcileLibraryOfType(t, "movies", root)
	snapshotReconcileScan(t, scan, folder)
	for i, dir := range []string{a, b} {
		conflict := filepath.Join(dir, "Soul on Fire (2025).mkv")
		writeRelinkTestMedia(t, conflict, byte(i+3))
		if err := scan.ScanFile(ctx, conflict, folder); err != nil {
			t.Fatal(err)
		}
	}
	groups := fileScanGroups(t, pool, folder.ID)
	if len(groups) != 1 || groups[0].State != groupStateAmbiguous {
		t.Fatalf("expected one ambiguous group, got %+v", groups)
	}
	if groups[0].SampleObservedRootPath == b {
		a, b = b, a
	}

	// A directory scan splits both roots but stops before updating locations.
	// Scanning B must clear A's primary even with no usable replacement.
	if _, err := pool.Exec(ctx, `UPDATE media_files SET content_group_key = CASE WHEN file_path = $2 THEN 'other' ELSE 'third' END
		WHERE media_folder_id = $1 AND file_path IN ($2, $3)`, folder.ID,
		filepath.Join(a, "Soul on Fire (2025).mkv"), filepath.Join(b, "Soul on Fire (2025).mkv")); err != nil {
		t.Fatal(err)
	}
	if err := scan.ScanFile(ctx, filepath.Join(b, title+".mkv"), folder); err != nil {
		t.Fatal(err)
	}
	location, err := NewObservedLocationRepository(pool).Get(ctx, folder.ID, a)
	if err != nil || location == nil || location.ContentGroupCount != 2 || location.PrimaryContentGroupKey != "" {
		t.Errorf("split sample root still allows an override: %+v, %v", location, err)
	}
	// A retained sample needs a location just as a replacement does.
	forgetLocation := func() {
		t.Helper()
		if _, err := pool.Exec(ctx, `DELETE FROM observed_media_locations
		WHERE media_folder_id = $1 AND observed_root_path = $2`, folder.ID, a); err != nil {
			t.Fatal(err)
		}
	}
	checkSplit := func() {
		t.Helper()
		location, err := NewObservedLocationRepository(pool).Get(ctx, folder.ID, a)
		if err != nil || location == nil || location.ObservedFileCount != 2 || location.ContentGroupCount != 2 ||
			location.PrimaryContentGroupKey != "" || location.PrimaryGroupKeyVersion != 0 {
			t.Errorf("want two files in two groups without a primary at A, got %+v, %v", location, err)
		}
	}
	forgetLocation()
	if err := scan.ScanFile(ctx, filepath.Join(b, title+".mkv"), folder); err != nil {
		t.Fatal(err)
	}
	checkSplit()

	// The walk saved both groups' samples at A before it stopped.
	// When B becomes usable, the other group still advertises A.
	other := groups[0]
	other.ContentGroupKey = "other"
	other.SampleFilePath = filepath.Join(a, "Soul on Fire (2025).mkv")
	if err := NewScannedGroupRepository(pool).Reconcile(ctx, folder.ID, []models.ScannedMediaGroup{other}, ""); err != nil {
		t.Fatal(err)
	}
	forgetLocation()
	// Rescanning the conflicting file rejoins B's group, making B usable.
	if err := scan.ScanFile(ctx, filepath.Join(b, "Soul on Fire (2025).mkv"), folder); err != nil {
		t.Fatal(err)
	}
	requireAmbiguousTarget(t, pool, groups[0], b)
	checkSplit()

	// If B disappears after a walk saved A's files but not its location,
	// the roots API will advertise A. It must still reject a folder override
	// as a split, even though only one of A's files belongs to this group.
	forgetLocation()
	for _, name := range []string{"Soul on Fire (2025).mkv", title + ".mkv"} {
		path := filepath.Join(b, name)
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		if err := scan.ScanFile(ctx, path, folder); err != nil {
			t.Fatal(err)
		}
	}
	group, err := NewScannedGroupRepository(pool).Get(ctx, folder.ID, groups[0].GroupKeyVersion, groups[0].ContentGroupKey)
	if err != nil || group == nil || group.SampleObservedRootPath != a {
		t.Fatalf("want replacement sample at A, got %+v, %v", group, err)
	}
	checkSplit()
}

func TestScanFileAmbiguityTargetsCurrentGroupDB(t *testing.T) {
	for _, tc := range []struct {
		name        string
		empty       bool
		splitBefore bool
		splitAfter  bool
		retry       bool
		noLocation  bool
		stale       bool
	}{
		{name: "sample moves after conflict"},
		{name: "another root has a stale primary", stale: true, splitAfter: true},
		{name: "retry after file changed groups", retry: true},
		{name: "replacement location not yet recorded", retry: true, noLocation: true},
		{name: "empty group refills", empty: true},
		{name: "sample stays in a split location", splitBefore: true},
		{name: "another group splits the sample location", splitAfter: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			root := t.TempDir()
			title := "On Fire (2024)"
			a := filepath.Join(root, "A", title, title+".mkv")
			b := filepath.Join(root, "B", title, title+".mkv")
			writeRelinkTestMedia(t, a, 1)
			if !tc.empty {
				writeRelinkTestMedia(t, b, 2)
			}
			if tc.stale {
				writeRelinkTestMedia(t, filepath.Join(root, "C", title, title+".mkv"), 5)
			}
			pool, folder, scan := snapshotReconcileLibraryOfType(t, "movies", root)
			snapshotReconcileScan(t, scan, folder)
			initial := fileScanGroups(t, pool, folder.ID)
			if len(initial) != 1 {
				t.Fatalf("expected a shared group, got %d", len(initial))
			}
			if initial[0].SampleFilePath == b {
				a, b = b, a
			}
			scanConflict := func() {
				t.Helper()
				conflict := filepath.Join(filepath.Dir(b), "Soul on Fire (2025).mkv")
				writeRelinkTestMedia(t, conflict, 3)
				if err := scan.ScanFile(ctx, conflict, folder); err != nil {
					t.Fatal(err)
				}
			}
			if tc.splitBefore || tc.splitAfter {
				// Add a second group beside the sample without moving it.
				a = filepath.Join(filepath.Dir(a), "Separate (2024).mkv")
				writeRelinkTestMedia(t, a, 4)
			}
			if !tc.empty && !tc.splitBefore {
				scanConflict()
			}
			before := fileScanGroups(t, pool, folder.ID)[0]
			if tc.stale {
				// The scan saved a second group in B but not its location.
				if _, err := pool.Exec(ctx, `UPDATE media_files SET content_group_key = 'other'
					WHERE media_folder_id = $1 AND file_path = $2`, folder.ID, b); err != nil {
					t.Fatal(err)
				}
				b = filepath.Join(root, "C", title, title+".mkv")
			}
			if tc.splitAfter {
				// A directory scan can stop after saving samples but before links.
				if _, err := pool.Exec(ctx, `DELETE FROM media_group_locations WHERE media_folder_id = $1 AND observed_root_path = $2`, folder.ID, filepath.Dir(a)); err != nil {
					t.Fatal(err)
				}
			}
			if err := NewMediaIdentityOverrideRepository(pool).Upsert(ctx, models.MediaIdentityOverride{MediaFolderID: folder.ID, Scope: "file", FilePath: a, ForcedTitle: "Other", ForcedTmdbID: "123"}); err != nil {
				t.Fatal(err)
			}
			if tc.noLocation {
				if _, err := pool.Exec(ctx, `DELETE FROM observed_media_locations WHERE media_folder_id = $1 AND observed_root_path = $2`, folder.ID, filepath.Dir(b)); err != nil {
					t.Fatal(err)
				}
			}
			if tc.retry {
				// The only remaining root has a stale primary. The repair
				// must update both the sample and the override target.
				if _, err := pool.Exec(ctx, `UPDATE observed_media_locations SET primary_content_group_key = 'stale'
					WHERE media_folder_id = $1 AND observed_root_path = $2`, folder.ID, filepath.Dir(b)); err != nil {
					t.Fatal(err)
				}
				// The file write committed, but the snapshot batch did not.
				// The retry no longer sees the original key in media_files.
				if _, err := pool.Exec(ctx, `UPDATE media_files SET content_group_key = 'v1|movie|anchor|tmdb-123'
					WHERE media_folder_id = $1 AND file_path = $2`, folder.ID, a); err != nil {
					t.Fatal(err)
				}
			}
			if err := scan.ScanFile(ctx, a, folder); err != nil {
				t.Fatal(err)
			}
			if tc.empty || tc.splitBefore {
				scanConflict()
			}
			requireAmbiguousTarget(t, pool, before, filepath.Dir(b))
		})
	}
}

func requireAmbiguousTarget(t *testing.T, pool *pgxpool.Pool, before models.ScannedMediaGroup, root string) {
	t.Helper()
	ctx := t.Context()
	group, err := NewScannedGroupRepository(pool).Get(ctx, before.MediaFolderID, before.GroupKeyVersion, before.ContentGroupKey)
	if err != nil || group == nil || group.State != groupStateAmbiguous {
		t.Fatalf("missing ambiguous group: %+v, %v", group, err)
	}
	if group.SampleObservedRootPath != root || !group.LastSeenAt.After(before.LastSeenAt) {
		t.Errorf("want a new sample at %q, got %q at %s", root, group.SampleObservedRootPath, group.LastSeenAt)
	}
	location, err := NewObservedLocationRepository(pool).Get(ctx, before.MediaFolderID, root)
	if err != nil || location == nil || location.PrimaryContentGroupKey != group.ContentGroupKey {
		t.Errorf("sample does not target its group: %+v, %v", location, err)
	}
}

func TestScanFileRefreshesReplacementDB(t *testing.T) {
	t.Run("sole file", func(t *testing.T) { checkReplacementIdentity(t, false) })
	t.Run("another version remains", func(t *testing.T) { checkReplacementIdentity(t, true) })
}

func checkReplacementIdentity(t *testing.T, withSibling bool) {
	t.Helper()
	ctx := t.Context()
	root := t.TempDir()
	dir := filepath.Join(root, "Harbor (2025) {tmdb-123}")
	old := filepath.Join(dir, "Harbor (2025) {imdb-tt1111111}.mkv")
	writeRelinkTestMedia(t, old, 1)
	pool, folder, scan := snapshotReconcileLibraryOfType(t, "movies", root)
	snapshotReconcileScan(t, scan, folder)
	sibling := filepath.Join(dir, "Harbor (2025) - 1080p.mp4")
	if withSibling {
		// Another version shares the TMDB key but supplies no IMDb ID.
		writeRelinkTestMedia(t, sibling, 3)
		if err := scan.ScanFile(ctx, sibling, folder); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Remove(old); err != nil {
		t.Fatal(err)
	}
	if err := scan.ScanFile(ctx, old, folder); err != nil {
		t.Fatal(err)
	}
	replacement := filepath.Join(dir, "Harbor (2025) {imdb-tt2222222}.mkv")
	writeRelinkTestMedia(t, replacement, 2)
	if err := scan.ScanFile(ctx, replacement, folder); err != nil {
		t.Fatal(err)
	}
	groups := fileScanGroups(t, pool, folder.ID)
	if len(groups) != 1 || groups[0].ImdbID != "tt2222222" {
		t.Fatalf("want the replacement's IMDb ID, got %+v", groups)
	}
	if sample := groups[0].SampleFilePath; sample != replacement && (!withSibling || sample != sibling) {
		t.Errorf("sample %q is not a present version", sample)
	}
	if !withSibling {
		return
	}
	// A second replacement must not inherit a departed ID just because
	// the untagged version sorts first.
	if err := os.Remove(replacement); err != nil {
		t.Fatal(err)
	}
	if err := scan.ScanFile(ctx, replacement, folder); err != nil {
		t.Fatal(err)
	}
	next := filepath.Join(dir, "Harbor (2025) {imdb-tt3333333}.mkv")
	writeRelinkTestMedia(t, next, 4)
	if err := scan.ScanFile(ctx, next, folder); err != nil {
		t.Fatal(err)
	}
	if got := fileScanGroups(t, pool, folder.ID)[0].ImdbID; got != "tt3333333" {
		t.Errorf("second replacement kept IMDb ID %q", got)
	}

	// A rename can reuse the old row before a removal event arrives.
	// The surviving sample still has the group key, but neither version
	// supports the IMDb tag any more.
	renamed := filepath.Join(dir, "Harbor (2025) - 2160p.mkv")
	if err := os.Rename(next, renamed); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{renamed, next, renamed} {
		if err := scan.ScanFile(ctx, path, folder); err != nil {
			t.Fatal(err)
		}
	}
	if got := fileScanGroups(t, pool, folder.ID)[0].ImdbID; got != "" {
		t.Errorf("rename kept unsupported IMDb ID %q", got)
	}
}

func TestScanFileRepairsResolvedSampleDB(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	const title = "Harbor (2025) {tmdb-321}"
	a := filepath.Join(root, "A", title)
	old := filepath.Join(a, "Harbor (2025) {imdb-tt1111111} {tvdb-777}.mkv")
	writeRelinkTestMedia(t, old, 1)
	pool, folder, scan := snapshotReconcileLibraryOfType(t, "movies", root)
	snapshotReconcileScan(t, scan, folder)
	groups := fileScanGroups(t, pool, folder.ID)
	if len(groups) != 1 || groups[0].State != groupStateResolved || groups[0].TvdbID != "777" {
		t.Fatalf("expected one resolved group, got %+v", groups)
	}
	b := snapshotReconcileMovie(t, filepath.Join(root, "B"), title, 2)
	if err := scan.ScanFile(ctx, filepath.Join(b, title+".mkv"), folder); err != nil {
		t.Fatal(err)
	}
	// A directory scan committed the group with sample A, but stopped
	// before updating A's location. A is the override path the API returns.
	if _, err := pool.Exec(ctx, `UPDATE observed_media_locations SET primary_content_group_key = 'former'
		WHERE media_folder_id = $1 AND observed_root_path = $2`, folder.ID, a); err != nil {
		t.Fatal(err)
	}
	if err := scan.ScanFile(ctx, filepath.Join(b, title+".mkv"), folder); err != nil {
		t.Fatal(err)
	}
	group := fileScanGroups(t, pool, folder.ID)[0]
	location, err := NewObservedLocationRepository(pool).Get(ctx, folder.ID, group.SampleObservedRootPath)
	if err != nil || location == nil || location.PrimaryContentGroupKey != group.ContentGroupKey {
		t.Errorf("advertised root targets the wrong group: %+v, %v", location, err)
	}

	// A now splits. B still identifies the original group uniquely.
	other := filepath.Join(a, "Other (2025).mkv")
	writeRelinkTestMedia(t, other, 3)
	if err := NewMediaIdentityOverrideRepository(pool).Upsert(ctx, models.MediaIdentityOverride{
		MediaFolderID: folder.ID, Scope: "file", FilePath: other, ForcedTitle: "Other", ForcedTmdbID: "123",
	}); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{other, filepath.Join(b, title+".mkv")} {
		if err := scan.ScanFile(ctx, path, folder); err != nil {
			t.Fatal(err)
		}
	}
	got, err := NewScannedGroupRepository(pool).Get(ctx, folder.ID, group.GroupKeyVersion, group.ContentGroupKey)
	if err != nil || got == nil || got.SampleObservedRootPath != b {
		t.Errorf("want usable sample at B, got %+v, %v", got, err)
	}

	// The usable override path and the source of the IMDb ID now differ.
	if err := os.Remove(old); err != nil {
		t.Fatal(err)
	}
	if err := scan.ScanFile(ctx, old, folder); err != nil {
		t.Fatal(err)
	}
	replacement := filepath.Join(a, "Harbor (2025) {imdb-tt2222222}.mkv")
	writeRelinkTestMedia(t, replacement, 4)
	for _, path := range []string{replacement, replacement, filepath.Join(b, title+".mkv")} {
		if err := scan.ScanFile(ctx, path, folder); err != nil {
			t.Fatal(err)
		}
	}
	got, err = NewScannedGroupRepository(pool).Get(ctx, folder.ID, group.GroupKeyVersion, group.ContentGroupKey)
	if err != nil || got == nil || got.ImdbID != "tt2222222" || got.TvdbID != "" || got.SampleObservedRootPath != b {
		t.Errorf("want the replacement ID and the usable sample at B, got %+v, %v", got, err)
	}
}

func TestScanFileCombinesFileCorrectionsDB(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	dir := filepath.Join(root, "Harbor (2025) {tmdb-123}")
	sample := filepath.Join(dir, "Harbor (2025) - 1080p.mp4")
	sibling := filepath.Join(dir, "Harbor (2025) - 720p.mkv")
	writeRelinkTestMedia(t, sample, 1)
	pool, folder, scan := snapshotReconcileLibraryOfType(t, "movies", root)
	snapshotReconcileScan(t, scan, folder)
	writeRelinkTestMedia(t, sibling, 2)
	files := NewMediaIdentityOverrideRepository(pool)
	for _, correction := range []models.MediaIdentityOverride{
		{MediaFolderID: folder.ID, Scope: "file", FilePath: sample, ForcedTmdbID: "123", ForcedYear: 2021},
		{MediaFolderID: folder.ID, Scope: "file", FilePath: sibling, ForcedTmdbID: "123", ForcedTitle: "Corrected", ForcedTvdbID: "777"},
	} {
		if err := files.Upsert(ctx, correction); err != nil {
			t.Fatal(err)
		}
	}
	for i, path := range []string{sample, sibling, sample, sibling} {
		if err := scan.ScanFile(ctx, path, folder); err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			continue
		}
		g := fileScanGroups(t, pool, folder.ID)[0]
		if g.BaseTitle != "Corrected" || g.BaseYear != 2021 || g.TvdbID != "777" {
			t.Errorf("after scanning %s got %q (%d), TVDB %q", filepath.Base(path), g.BaseTitle, g.BaseYear, g.TvdbID)
		}
		if i == 1 {
			if err := NewMediaGroupOverrideRepository(pool).Upsert(ctx, models.MediaGroupOverride{
				MediaFolderID: folder.ID, GroupKeyVersion: g.GroupKeyVersion, ContentGroupKey: g.ContentGroupKey, ForcedImdbID: "tt4444444",
			}); err != nil {
				t.Fatal(err)
			}
		}
	}
	snapshotReconcileScan(t, scan, folder)
	g := fileScanGroups(t, pool, folder.ID)[0]
	if g.BaseTitle != "Corrected" || g.BaseYear != 2021 || g.TvdbID != "777" || g.ImdbID != "tt4444444" {
		t.Errorf("directory scan lost combined corrections: %q (%d), TVDB %q, IMDb %q", g.BaseTitle, g.BaseYear, g.TvdbID, g.ImdbID)
	}
}

// The first correction of a non-sample version must not replace the
// sample's title. The stored group has no manual source yet, and the
// correction repeats the group's provider ID. The versions sit in
// separate folders, so each file carries its own title.
func TestScanFileFirstCorrectionKeepsSampleTitleDB(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	sample := filepath.Join(root, "Harbor (2025) {tmdb-123}", "Harbor (2025).mp4")
	sibling := filepath.Join(root, "Haven (2025) {tmdb-123}", "Haven (2025).mkv")
	writeRelinkTestMedia(t, sample, 1)
	writeRelinkTestMedia(t, sibling, 2)
	pool, folder, scan := snapshotReconcileLibraryOfType(t, "movies", root)
	snapshotReconcileScan(t, scan, folder)
	before := fileScanGroups(t, pool, folder.ID)
	if len(before) != 1 || before[0].BaseTitle != "Harbor" || before[0].SampleFilePath != sample {
		t.Fatalf("want one Harbor group sampled from the first version, got %+v", before)
	}
	if err := NewMediaIdentityOverrideRepository(pool).Upsert(ctx, models.MediaIdentityOverride{
		MediaFolderID: folder.ID, Scope: "file", FilePath: sibling, ForcedTmdbID: "123", ForcedYear: 2021,
	}); err != nil {
		t.Fatal(err)
	}
	for attempt := 1; attempt <= 2; attempt++ {
		if err := scan.ScanFile(ctx, sibling, folder); err != nil {
			t.Fatal(err)
		}
		g := fileScanGroups(t, pool, folder.ID)[0]
		if g.BaseTitle != "Harbor" || g.BaseYear != 2021 || g.SampleFilePath != sample {
			t.Errorf("scan %d: got %q (%d) sampled from %s, want Harbor (2021) from the first version",
				attempt, g.BaseTitle, g.BaseYear, filepath.Base(g.SampleFilePath))
		}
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

func TestScanFileKeepsSupportedProviderIDsDB(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	dir := filepath.Join(root, "Harbor (2025) {tmdb-123}")
	first := filepath.Join(dir, "Harbor (2025) {imdb-tt1111111} {tvdb-777}.mkv")
	writeRelinkTestMedia(t, first, 1)
	pool, folder, scan := snapshotReconcileLibraryOfType(t, "movies", root)
	snapshotReconcileScan(t, scan, folder)
	other := filepath.Join(dir, "Harbor (2025) {imdb-tt2222222} {tvdb-888}.mp4")
	writeRelinkTestMedia(t, other, 2)
	scanAndCheck := func(path, imdb, tvdb string) {
		t.Helper()
		if err := scan.ScanFile(ctx, path, folder); err != nil {
			t.Fatal(err)
		}
		groups := fileScanGroups(t, pool, folder.ID)
		if len(groups) != 1 || groups[0].ImdbID != imdb || groups[0].TvdbID != tvdb {
			t.Fatalf("want IMDb %s and TVDB %s, got %+v", imdb, tvdb, groups)
		}
	}
	// A live version still supports both IDs, regardless of scan order.
	for _, path := range []string{other, first, other} {
		scanAndCheck(path, "tt1111111", "777")
	}
	// Only TVDB survives on a third version after the first leaves.
	sibling := filepath.Join(dir, "Harbor (2025) {tvdb-777}.mkv")
	writeRelinkTestMedia(t, sibling, 3)
	scanAndCheck(sibling, "tt1111111", "777")
	if err := os.Remove(first); err != nil {
		t.Fatal(err)
	}
	if err := scan.ScanFile(ctx, first, folder); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{other, sibling, other} {
		scanAndCheck(path, "tt2222222", "777")
	}

	// An override supplies evidence even when the file name lacks the tag.
	if err := NewMediaIdentityOverrideRepository(pool).Upsert(ctx, models.MediaIdentityOverride{
		MediaFolderID: folder.ID, Scope: "file", FilePath: sibling, ForcedTitle: "Corrected", ForcedTmdbID: "123", ForcedImdbID: "tt3333333",
	}); err != nil {
		t.Fatal(err)
	}
	scanAndCheck(sibling, "tt3333333", "777")
	scanAndCheck(other, "tt3333333", "777")
	g := fileScanGroups(t, pool, folder.ID)[0]
	if g.OverrideSource != overrideSourceManual || g.BaseTitle != "Corrected" {
		t.Errorf("automatic sibling cleared manual match: %q %q", g.OverrideSource, g.BaseTitle)
	}

	// A group override only takes precedence for the fields it supplies.
	overrides := NewMediaGroupOverrideRepository(pool)
	match := models.MediaGroupOverride{
		MediaFolderID: folder.ID, GroupKeyVersion: g.GroupKeyVersion, ContentGroupKey: g.ContentGroupKey,
		ForcedImdbID: "tt4444444",
	}
	for _, tc := range []struct{ forced, want string }{{"", "Corrected"}, {"Group title", "Group title"}} {
		match.ForcedTitle = tc.forced
		if err := overrides.Upsert(ctx, match); err != nil {
			t.Fatal(err)
		}
		scanAndCheck(other, match.ForcedImdbID, "777")
		if got := fileScanGroups(t, pool, folder.ID)[0]; got.BaseTitle != tc.want {
			t.Errorf("group override %q: title = %q, want %q", tc.forced, got.BaseTitle, tc.want)
		}
	}
	if err := overrides.Delete(ctx, folder.ID, g.GroupKeyVersion, g.ContentGroupKey); err != nil {
		t.Fatal(err)
	}

	// The addition arrived first. Retiring the old version must now
	// refresh the sample and tags without another scan of the survivor.
	if err := os.Remove(sibling); err != nil {
		t.Fatal(err)
	}
	scanAndCheck(sibling, "tt2222222", "888")
	got := fileScanGroups(t, pool, folder.ID)[0]
	if got.SampleFilePath != other || got.OverrideSource != overrideSourceNone {
		t.Errorf("departed version still supplies sample or override: %+v", got)
	}
	scanAndCheck(sibling, "tt2222222", "888")
	if !fileScanGroups(t, pool, folder.ID)[0].LastSeenAt.Equal(got.LastSeenAt) {
		t.Error("retry rewrote unchanged group")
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

func TestScanFileSeedsMissingCountsDB(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	show := filepath.Join(root, "Show")
	episode := filepath.Join(show, "Season 1", "Show S01E01.mkv")
	writeRelinkTestMedia(t, episode, 1)
	writeRelinkTestMedia(t, filepath.Join(show, "Season 1", "Show S01E02.mkv"), 2)
	pool, folder, scan := snapshotReconcileLibraryOfType(t, "series", root)
	interruptBeforeSnapshots(t, pool, folder.ID, "scanned_media_groups", func(ctx context.Context) error {
		_, err := scan.ScanFolder(ctx, folder)
		return err
	})
	if err := scan.ScanFile(ctx, episode, folder); err != nil {
		t.Fatal(err)
	}
	if groups := fileScanGroups(t, pool, folder.ID); len(groups) != 1 || groups[0].ObservedFileCount != 2 {
		t.Errorf("want one group with both episodes, got %+v", groups)
	}
	location, err := NewObservedLocationRepository(pool).Get(ctx, folder.ID, show)
	if err != nil || location == nil || location.ObservedFileCount != 2 {
		t.Errorf("want both episodes at the show location, got %+v, %v", location, err)
	}

	t.Run("a sibling supplies the only IMDb tag", func(t *testing.T) {
		root := t.TempDir()
		dir := filepath.Join(root, "Harbor (2025) {tmdb-123}")
		untagged := filepath.Join(dir, "Harbor (2025) - 1080p.mp4")
		writeRelinkTestMedia(t, untagged, 1)
		writeRelinkTestMedia(t, filepath.Join(dir, "Harbor (2025) {imdb-tt1111111}.mkv"), 2)
		pool, folder, scan := snapshotReconcileLibraryOfType(t, "movies", root)
		interruptBeforeSnapshots(t, pool, folder.ID, "scanned_media_groups", func(ctx context.Context) error {
			_, err := scan.ScanFolder(ctx, folder)
			return err
		})
		if err := scan.ScanFile(t.Context(), untagged, folder); err != nil {
			t.Fatal(err)
		}
		groups := fileScanGroups(t, pool, folder.ID)
		if len(groups) != 1 || groups[0].ObservedFileCount != 2 || groups[0].TmdbID != "123" || groups[0].ImdbID != "tt1111111" {
			t.Errorf("want both versions and both provider IDs, got %+v", groups)
		}
	})

	t.Run("a sibling conflicts with the folder title", func(t *testing.T) {
		root := t.TempDir()
		dir := filepath.Join(root, "On Fire (2024)")
		clean := filepath.Join(dir, "On Fire (2024).mkv")
		writeRelinkTestMedia(t, clean, 1)
		writeRelinkTestMedia(t, filepath.Join(dir, "Soul on Fire (2025).mkv"), 2)
		pool, folder, scan := snapshotReconcileLibraryOfType(t, "movies", root)
		interruptBeforeSnapshots(t, pool, folder.ID, "scanned_media_groups", func(ctx context.Context) error {
			_, err := scan.ScanFolder(ctx, folder)
			return err
		})
		if err := scan.ScanFile(t.Context(), clean, folder); err != nil {
			t.Fatal(err)
		}
		groups := fileScanGroups(t, pool, folder.ID)
		if len(groups) != 1 || groups[0].ObservedFileCount != 2 || groups[0].State != groupStateAmbiguous {
			t.Errorf("want one ambiguous group with both files, got %+v", groups)
		}
		location, err := NewObservedLocationRepository(pool).Get(t.Context(), folder.ID, dir)
		if err != nil || location == nil || location.State != groupStateAmbiguous {
			t.Errorf("want ambiguous location, got %+v, %v", location, err)
		}
	})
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
		if err := scan.fileRepo.holdMoveSource(ctx, held); err != nil {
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

// A version deleted before its interrupted group change finished carries
// the only record of the group it left. A subtree scan that discards the
// row must finish that repair first, or the old group keeps its tag.
func TestSubtreeScanFinishesDepartureBeforeDeletingMissingFileDB(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	sample := filepath.Join(root, "Harbor (2025) {tmdb-123}", "Harbor (2025) - 1080p.mp4")
	other := filepath.Join(root, "Haven {tmdb-123}", "Haven {imdb-tt1111111}.mkv")
	writeRelinkTestMedia(t, sample, 1)
	pool, folder, scan := snapshotReconcileLibraryOfType(t, "movies", root)
	snapshotReconcileScan(t, scan, folder)
	writeRelinkTestMedia(t, other, 2)
	if err := scan.ScanFile(ctx, other, folder); err != nil {
		t.Fatal(err)
	}
	groups := fileScanGroups(t, pool, folder.ID)
	if len(groups) != 1 || groups[0].ImdbID != "tt1111111" {
		t.Fatalf("want the tag from the second version, got %+v", groups)
	}
	if err := NewMediaIdentityOverrideRepository(pool).Upsert(ctx, models.MediaIdentityOverride{
		MediaFolderID: folder.ID, Scope: "file", FilePath: other, ForcedTitle: "Other", ForcedTmdbID: "456",
	}); err != nil {
		t.Fatal(err)
	}
	interruptBeforeSnapshots(t, pool, folder.ID, "scanned_media_groups", func(ctx context.Context) error { return scan.ScanFile(ctx, other, folder) })
	if err := os.Remove(other); err != nil {
		t.Fatal(err)
	}
	// Immediate trash cleanup deletes the row in the same scan.
	if _, err := NewScanner(scan.fileRepo, "", nil, 1, true, 0).ScanSubtree(ctx, folder, filepath.Dir(other)); err != nil {
		t.Fatal(err)
	}
	got, err := NewScannedGroupRepository(pool).Get(ctx, folder.ID, groups[0].GroupKeyVersion, groups[0].ContentGroupKey)
	if err != nil || got == nil || got.ImdbID != "" || got.TmdbID != "123" {
		t.Errorf("old group still describes the deleted version: %+v, %v", got, err)
	}
	if _, err := scan.fileRepo.GetByPath(ctx, other); !errors.Is(err, ErrFileNotFound) {
		t.Errorf("finished departure should let the sweep delete the row, got %v", err)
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
			if err := scan.fileRepo.MarkMissingWrittenBefore(ctx, row.ID, path, time.Now(), inventoryAt); err != nil {
				t.Fatalf("older scoped sighting hid a deletion from a newer inventory: %v", err)
			}
		})
	}
}
