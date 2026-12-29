package rootcheck

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"
)

func TestFileAbsence(t *testing.T) {
	t.Parallel()
	for _, scenario := range []string{
		"present file", "nonempty parent", "empty parent", "empty grandparent",
		"dangling symlink", "symlink loop", "empty symlink target", "unreadable parent", "missing root", "empty root",
	} {
		t.Run(scenario, func(t *testing.T) {
			root := t.TempDir()
			dir := filepath.Join(root, "parent")
			if err := os.Mkdir(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, "book.epub")
			wantMissing := false
			wantEmptyAncestor := ""
			switch scenario {
			case "present file":
				if err := os.WriteFile(path, []byte("epub"), 0o600); err != nil {
					t.Fatal(err)
				}
			case "nonempty parent":
				if err := os.Mkdir(filepath.Join(dir, "sibling"), 0o700); err != nil {
					t.Fatal(err)
				}
				wantMissing = true
			case "empty parent", "empty grandparent":
				if scenario == "empty grandparent" {
					path = filepath.Join(dir, "author", "book.epub")
				}
				wantMissing = true
				wantEmptyAncestor = filepath.Base(dir)
			case "dangling symlink", "symlink loop":
				link := filepath.Join(dir, "link")
				target := filepath.Join(dir, "missing")
				if scenario == "symlink loop" {
					target = link
				}
				if err := os.Symlink(target, link); err != nil {
					t.Fatal(err)
				}
				path = filepath.Join(link, "book.epub")
			case "empty symlink target":
				link := filepath.Join(root, "link")
				if err := os.Symlink(dir, link); err != nil {
					t.Fatal(err)
				}
				path = filepath.Join(link, "book.epub")
				wantEmptyAncestor = filepath.Base(link)
			case "unreadable parent":
				if os.Geteuid() == 0 {
					t.Skip("running as root; permission bits are not enforced")
				}
				if err := os.Chmod(dir, 0o000); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
			case "missing root":
				root = filepath.Join(dir, "missing")
				path = filepath.Join(root, "book.epub")
			case "empty root":
				root = dir
			}
			var probes DirectoryProbeCache
			missing, emptyAncestor := probes.FileAbsence(t.Context(), path, root)
			var name string
			if emptyAncestor != nil {
				name = emptyAncestor.Name()
			}
			if missing != wantMissing || name != wantEmptyAncestor {
				t.Fatalf("file missing = %t at empty ancestor %q, want %t and %q", missing, name, wantMissing, wantEmptyAncestor)
			}
		})
	}
}

func TestDirectoryProbeCacheAcrossFiles(t *testing.T) {
	t.Parallel()
	for _, replace := range []bool{true, false} {
		name := "same directory emptied"
		if replace {
			name = "directory replaced"
		}
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			dir := filepath.Join(root, "mount")
			other := filepath.Join(dir, "other")
			if err := os.MkdirAll(other, 0o700); err != nil {
				t.Fatal(err)
			}
			originalTime := time.Unix(1000, 0)
			if err := os.Chtimes(dir, originalTime, originalTime); err != nil {
				t.Fatal(err)
			}
			var probes DirectoryProbeCache
			if missing, empty := probes.FileAbsence(t.Context(), filepath.Join(dir, "first.epub"), root); !missing || empty != nil {
				t.Fatalf("first file missing = %t at empty ancestor %v, want true with a nonempty ancestor", missing, empty)
			}
			changedTime := originalTime.Add(time.Second)
			if replace {
				if err := os.Rename(dir, dir+"-offline"); err != nil {
					t.Fatal(err)
				}
				if err := os.Mkdir(dir, 0o700); err != nil {
					t.Fatal(err)
				}
				changedTime = originalTime // Isolate the inode check.
			} else if err := os.Remove(other); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(dir, changedTime, changedTime); err != nil {
				t.Fatal(err)
			}
			if status := probes.Probe(t.Context(), dir); !status.Reachable || status.Empty {
				t.Fatalf("cached directory status = %+v, want original nonempty result", status)
			}
			missing, empty := probes.FileAbsence(t.Context(), filepath.Join(dir, "second.epub"), root)
			if !missing || empty == nil || !empty.ModTime().Equal(changedTime) {
				t.Fatalf("second file missing = %t at empty ancestor %v, want true with mtime %v", missing, empty, changedTime)
			}
		})
	}
}

// A share that answers stat but lists slowly is responding, so a root check
// waits for the listing instead of reporting the root unreachable (#6341).
// One that never answers stat still times out at the stat bound.
func TestProbeCoordinatorWaitsForSlowListingAfterStat(t *testing.T) {
	t.Parallel()

	const statBound, listBound, listing = 5 * time.Second, 30 * time.Second, 10 * time.Second
	slowListing := func(_ string, statAnswered func()) Result {
		statAnswered()
		<-time.After(listing)
		return Result{Reachable: true}
	}

	cases := []struct {
		name        string
		listBound   time.Duration
		probe       func(string, func()) Result
		wantOK      bool
		wantElapsed time.Duration
	}{
		{"slow listing after stat", listBound, slowListing, true, listing},
		{"slow listing with one bound", statBound, slowListing, false, statBound},
		{"stat never answers", listBound, func(string, func()) Result {
			<-time.After(time.Hour)
			return Result{Reachable: true}
		}, false, statBound},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				got := newProbeCoordinator[Result]().probe(context.Background(), "/root", statBound, tc.listBound, tc.probe,
					func(res Result) Result { return res })
				if got.Reachable != tc.wantOK || (!tc.wantOK && got.ErrorCode != ErrCodeTimeout) {
					t.Fatalf("probe = %+v, want reachable=%v", got, tc.wantOK)
				}
				if elapsed := time.Since(start); elapsed != tc.wantElapsed {
					t.Fatalf("probe answered after %v, want %v", elapsed, tc.wantElapsed)
				}
				// Let the abandoned probe finish so the bubble can end.
				<-time.After(2 * time.Hour)
				synctest.Wait()
			})
		})
	}
}
