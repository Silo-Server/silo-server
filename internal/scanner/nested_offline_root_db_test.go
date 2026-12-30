package scanner

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// A library root on its own mount can sit inside another root of the library.
// When its mount hangs, a walk of the outer root that enters it never returns.
// A test cannot hang a real mount, so the mount is gone while the scan probes
// it and back before the walk starts: a scan that enters it lists its folders.
func TestScanStaysOutOfOfflineNestedRootDB(t *testing.T) {
	for _, tc := range []struct {
		name  string
		mount string // relative to the outer root; holds the nested root
		scope string // subtree to scan; "" scans the library
	}{
		{name: "root is the mount", mount: "group/inner"},
		{name: "mount starts above the root", mount: "group"},
		{name: "subtree scan", mount: "group/inner", scope: "group"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			outer := t.TempDir()
			mount := filepath.Join(outer, tc.mount)
			inner := filepath.Join(outer, "group", "inner")
			healthy := snapshotReconcileMovie(t, filepath.Join(outer, tc.scope), "Healthy (2020)", 1)
			lookalike := snapshotReconcileMovie(t, filepath.Join(outer, "group", "inner2"), "Lookalike (2021)", 3)
			nested := snapshotReconcileMovie(t, inner, "Nested (2022)", 4)
			pool, folder, scan := snapshotReconcileLibrary(t, outer, inner)
			snapshotReconcileScan(t, scan, folder)
			before := snapshotReconcileRead(t, pool, folder.ID, nested, 3)

			unmounted := filepath.Join(t.TempDir(), "unmounted")
			if err := os.Rename(mount, unmounted); err != nil {
				t.Fatal(err)
			}
			remounted := false
			ctx := WithProgressReporter(t.Context(), func(update ProgressUpdate) {
				if update.Phase != "walking" || remounted {
					return
				}
				remounted = true
				if err := os.Rename(unmounted, mount); err != nil {
					t.Error(err)
				}
			})
			var result *ScanResult
			var err error
			if tc.scope == "" {
				result, err = scan.ScanFolder(ctx, folder)
			} else {
				result, err = scan.ScanSubtree(ctx, folder, filepath.Join(outer, tc.scope))
			}
			if err != nil {
				t.Fatal(err)
			}
			if !remounted {
				t.Fatal("the scan never reported walking, so the mount stayed away")
			}
			for dir := range result.Sidecars {
				if pathWithinAnyRoot(dir, []string{mount}) {
					t.Errorf("scan entered the offline mount: read %s", dir)
				}
			}
			for _, dir := range []string{healthy, lookalike} {
				if _, read := result.Sidecars[dir]; read == pathWithinAnyRoot(dir, []string{mount}) {
					t.Errorf("read %s = %t", dir, read)
				}
			}
			if offline := result.OfflineDirs(); !slices.Contains(offline, inner) || !slices.Contains(offline, mount) {
				t.Errorf("offline directories = %v, want %s and %s", offline, inner, mount)
			}
			if result.Missing != 0 || result.FilesDeleted != 0 || result.MembershipsRemoved != 0 {
				t.Errorf("missing %d, deleted %d, memberships removed %d, want none", result.Missing, result.FilesDeleted, result.MembershipsRemoved)
			}
			after := snapshotReconcileRead(t, pool, folder.ID, nested, 3)
			for table := range before {
				snapshotReconcileCheckUnchanged(t, table, before, after)
			}

			if result := snapshotReconcileScan(t, scan, folder); result.New != 0 || result.Missing != 0 || result.MissingSkippedProtected != 0 {
				t.Errorf("scan after the mount returned: new %d, missing %d, protected %d, want none", result.New, result.Missing, result.MissingSkippedProtected)
			}
		})
	}
}
