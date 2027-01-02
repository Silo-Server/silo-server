package scanner

import (
	"cmp"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// A library root on its own mount can sit inside another root of the library.
// When its mount hangs, a walk of the outer root that enters it never returns.
// A test cannot hang a real mount, so the mount is gone while the scan probes
// it and back before the walk starts: a scan that enters it lists its folders.
// Whenever it comes back, the scan must keep what is cataloged below it.
func TestScanStaysOutOfOfflineNestedRootDB(t *testing.T) {
	for _, tc := range []struct {
		name  string
		mount string // relative to the outer root; holds the nested root
		scope string // subtree to scan; "" scans the library
		link  string // a second way to the mount, as link -> target
		other bool   // the link lies in a library root of its own
		group string // name the scan catalogs the group directory by, "group" by default
		back  string // phase that finds the mount back, "walking" by default
	}{
		{name: "root is the mount", mount: "group/inner"},
		{name: "mount starts above the root", mount: "group"},
		{name: "subtree scan", mount: "group/inner", scope: "group"},
		{name: "subtree is the mount", mount: "group", scope: "group"},
		{name: "link to the root", mount: "group/inner", link: "zalias -> group/inner"},
		{name: "link to the directory above", mount: "group/inner", link: "alias -> group", group: "alias"},
		{name: "link from another root", mount: "group/inner", link: "alias -> group", other: true},
		{name: "back after the walk of a subtree", mount: "group/inner", scope: "group", back: "processing"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			outer := t.TempDir()
			mount := filepath.Join(outer, tc.mount)
			inner := filepath.Join(outer, "group", "inner")
			healthy := snapshotReconcileMovie(t, filepath.Join(outer, tc.scope), "Healthy (2020)", 1)
			lookalike := snapshotReconcileMovie(t, filepath.Join(outer, "group", "inner2"), "Lookalike (2021)", 3)
			nested := snapshotReconcileMovie(t, inner, "Nested (2022)", 4)
			other := outer
			if name, target, ok := strings.Cut(tc.link, " -> "); ok {
				if tc.other {
					other, target = t.TempDir(), filepath.Join(outer, target)
				}
				if err := os.Symlink(target, filepath.Join(other, name)); err != nil {
					t.Fatal(err)
				}
			}
			pool, folder, scan := snapshotReconcileLibrary(t, slices.Compact([]string{inner, outer, other})...)
			snapshotReconcileScan(t, scan, folder)

			unmounted := filepath.Join(t.TempDir(), "unmounted")
			if err := os.Rename(mount, unmounted); err != nil {
				t.Fatal(err)
			}
			catalogedGroup := filepath.Join(outer, cmp.Or(tc.group, "group"))
			lookalike = filepath.Join(catalogedGroup, "inner2", filepath.Base(lookalike))
			nested = filepath.Join(catalogedGroup, "inner", filepath.Base(nested))
			rows := 3
			if tc.other {
				rows = 2 // the title's group is recorded at the link
			}
			before := snapshotReconcileRead(t, pool, folder.ID, nested, rows)

			back := cmp.Or(tc.back, "walking")
			remounted := false
			ctx := WithProgressReporter(t.Context(), func(update ProgressUpdate) {
				if update.Phase != back || remounted {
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
				t.Fatalf("the scan never reported %s, so the mount stayed away", back)
			}
			for dir := range result.Sidecars {
				if pathWithinAnyRoot(dir, []string{mount, filepath.Dir(nested), filepath.Join(other, "alias", "inner")}) {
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
			if !pathWithinAnyRoot(nested, result.OfflineDirs()) {
				t.Errorf("offline directories = %v do not cover %s, so later steps read it", result.OfflineDirs(), nested)
			}
			if result.New != 0 {
				t.Errorf("new = %d, want none: the files are cataloged under the root", result.New)
			}
			if result.Missing != 0 || result.FilesDeleted != 0 || result.MembershipsRemoved != 0 {
				t.Errorf("missing %d, deleted %d, memberships removed %d, want none", result.Missing, result.FilesDeleted, result.MembershipsRemoved)
			}
			after := snapshotReconcileRead(t, pool, folder.ID, nested, rows)
			for table := range before {
				snapshotReconcileCheckUnchanged(t, table, before, after)
			}

			if result := snapshotReconcileScan(t, scan, folder); result.New != 0 || result.Missing != 0 || result.MissingSkippedProtected != 0 {
				t.Errorf("scan after the mount returned: new %d, missing %d, protected %d, want none", result.New, result.Missing, result.MissingSkippedProtected)
			}
		})
	}
}
