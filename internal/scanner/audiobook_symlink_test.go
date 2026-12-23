package scanner

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestCollectAudiobookRootScansBrokenSymlinkProtectsReconciliation(t *testing.T) {
	for _, name := range []string{"Missing Author", "missing.mp3", "cover.jpg", "notes.txt"} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			if err := os.WriteFile(filepath.Join(root, "available.mp3"), []byte("audio"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(filepath.Join(root, "missing-target"), filepath.Join(root, name)); err != nil {
				t.Fatal(err)
			}
			scans, err := collectAudiobookRootScans(t.Context(), 11, []string{root}, []string{root}, true, "")
			if err != nil {
				t.Fatal(err)
			}
			if len(scans) != 1 || !scans[0].failed() {
				t.Fatalf("broken symlink must mark root incomplete: %+v", scans)
			}
			if !reflect.DeepEqual(scans[0].candidates, []string{filepath.Join(root, "available.mp3")}) {
				t.Errorf("readable audio should remain a candidate: %v", scans[0].candidates)
			}
			if !reflect.DeepEqual(scans[0].seenPaths, map[string]bool{filepath.Join(root, "available.mp3"): true}) {
				t.Errorf("seen paths should contain only readable audio: %v", scans[0].seenPaths)
			}
			roots, seen, protected := splitAudiobookReconcileRoots(scans)
			if !reflect.DeepEqual(roots, []string{root}) || !reflect.DeepEqual(seen, scans[0].seenPaths) {
				t.Fatalf("healthy paths must remain eligible for reconciliation: roots=%v seen=%v", roots, seen)
			}
			failedPath := filepath.Join(root, name)
			if !reflect.DeepEqual(protected, []string{failedPath}) {
				t.Fatalf("protected paths = %v, want only %s", protected, failedPath)
			}
			for _, path := range []string{failedPath, filepath.Join(failedPath, "Book", "chapter.mp3")} {
				if !pathWithinAnyRoot(path, protected) {
					t.Errorf("failed path or descendant is unprotected: %s", path)
				}
			}
			for _, path := range []string{filepath.Join(root, "available.mp3"), filepath.Join(root, "removed.mp3"), failedPath + "-other"} {
				if pathWithinAnyRoot(path, protected) {
					t.Errorf("unrelated path must remain eligible for reconciliation: %s", path)
				}
			}
		})
	}
}
