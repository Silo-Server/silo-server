package rootcheck

import (
	"context"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Silo-Server/silo-server/internal/fspath"
)

func TestProbeMissingPath(t *testing.T) {
	t.Parallel()

	res := Probe(filepath.Join(t.TempDir(), "does-not-exist"))
	if res.Reachable {
		t.Fatal("Probe(missing path) reported reachable")
	}
	if res.ErrorCode != ErrCodeNotFound {
		t.Fatalf("ErrorCode = %q, want %q", res.ErrorCode, ErrCodeNotFound)
	}
}

// Folders derived from catalog paths arrive fspath-encoded; a non-UTF-8
// directory must probe as reachable.
func TestProbeEncodedNonUTF8Directory(t *testing.T) {
	t.Parallel()

	raw := filepath.Join(t.TempDir(), "B\xe5rd")
	if err := os.Mkdir(raw, 0o755); err != nil {
		t.Skipf("file system rejects non-UTF-8 names: %v", err)
	}
	if err := os.WriteFile(filepath.Join(raw, "poster.jpg"), []byte("x"), 0o644); err != nil {
		t.Fatalf("write file: %v", err)
	}

	res := Probe(fspath.Encode(raw))
	if !res.Reachable || res.Empty {
		t.Fatalf("Probe(encoded dir) = %+v, want reachable and non-empty", res)
	}
}

func TestProbeUnreadableDirectory(t *testing.T) {
	t.Parallel()
	if os.Getuid() == 0 {
		t.Skip("running as root; permission bits are not enforced")
	}

	path := filepath.Join(t.TempDir(), "locked")
	if err := os.Mkdir(path, 0o000); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(path, 0o755) })

	res := Probe(path)
	if res.Reachable {
		t.Fatal("Probe(unreadable dir) reported reachable")
	}
	if res.ErrorCode != ErrCodePermissionDenied {
		t.Fatalf("ErrorCode = %q, want %q", res.ErrorCode, ErrCodePermissionDenied)
	}
}

func TestFileAbsence(t *testing.T) {
	t.Parallel()
	for _, scenario := range []string{
		"present file", "nonempty parent", "empty parent", "empty grandparent",
		"dangling symlink", "symlink loop", "unreadable parent", "missing root", "empty root",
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

func TestDirectoryProbeCacheRetriesFailures(t *testing.T) {
	t.Parallel()
	t.Run("failed stat", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "mount")
		var probes DirectoryProbeCache
		if status := probes.Probe(t.Context(), dir); status.ErrorCode != ErrCodeNotFound {
			t.Fatalf("first probe = %+v, want missing", status)
		}
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if status := probes.Probe(t.Context(), dir); !status.Reachable {
			t.Fatalf("second probe = %+v, want reachable", status)
		}
	})
	t.Run("timeout", func(t *testing.T) {
		dir := t.TempDir()
		// Simulate an in-flight blocked probe and exhaust the caller's
		// budget immediately. The next caller should see the recovery.
		call := &probeCall[directorySample]{done: make(chan struct{})}
		sharedProbes.mu.Lock()
		sharedProbes.inFlight[dir] = call
		sharedProbes.mu.Unlock()
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		var probes DirectoryProbeCache
		status := probes.Probe(ctx, dir)
		sharedProbes.mu.Lock()
		delete(sharedProbes.inFlight, dir)
		sharedProbes.mu.Unlock()
		if status.ErrorCode != ErrCodeTimeout {
			t.Fatalf("first probe = %+v, want timeout", status)
		}
		if status := probes.Probe(t.Context(), dir); !status.Reachable {
			t.Fatalf("second probe = %+v, want reachable", status)
		}
	})
}

func TestProbeCoordinatorCoalescesBlockedPath(t *testing.T) {
	t.Parallel()

	var calls atomic.Int32
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	coordinator := newProbeCoordinator[Result]()
	probe := func(string, func()) Result {
		calls.Add(1)
		<-release
		return Result{Reachable: true}
	}

	results := make(chan Result, 2)
	for range 2 {
		go func() {
			results <- coordinator.probe(context.Background(), "/hung", 20*time.Millisecond, time.Second, probe, func(res Result) Result { return res })
		}()
	}
	for range 2 {
		if result := <-results; result.Reachable || result.ErrorCode != ErrCodeTimeout {
			t.Fatalf("coalesced blocked probe = %+v, want timeout", result)
		}
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("underlying probe calls = %d, want 1", got)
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

func TestProbeManyPreservesOrderAndBoundsConcurrency(t *testing.T) {
	t.Parallel()

	var active atomic.Int32
	var peak atomic.Int32
	probe := func(_ context.Context, path string, _ time.Duration) Result {
		current := active.Add(1)
		for {
			observed := peak.Load()
			if current <= observed || peak.CompareAndSwap(observed, current) {
				break
			}
		}
		time.Sleep(10 * time.Millisecond)
		active.Add(-1)
		return Result{Reachable: true, ErrorMessage: path}
	}

	paths := []string{"one", "two", "three", "four"}
	results := probeMany(context.Background(), paths, time.Second, 2, probe)
	if got := peak.Load(); got > 2 {
		t.Fatalf("peak concurrent probes = %d, want at most 2", got)
	}
	for i, result := range results {
		if result.ErrorMessage != paths[i] {
			t.Fatalf("result[%d] = %q, want %q", i, result.ErrorMessage, paths[i])
		}
	}
}
