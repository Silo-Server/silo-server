package rootcheck

import (
	"context"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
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

func TestProbeCoordinatorCoalescesBlockedPath(t *testing.T) {
	t.Parallel()

	var calls atomic.Int32
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	coordinator := newProbeCoordinator()
	probe := func(string, func()) Result {
		calls.Add(1)
		<-release
		return Result{Reachable: true}
	}

	results := make(chan Result, 2)
	for range 2 {
		go func() {
			results <- coordinator.probe(context.Background(), "/hung", 20*time.Millisecond, time.Second, probe)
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

	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	coordinator := newProbeCoordinator()

	slowListing := func(_ string, statAnswered func()) Result {
		statAnswered()
		time.Sleep(60 * time.Millisecond) //nolint:forbidigo // The listing must outlast the stat bound to reach the list bound.
		return Result{Reachable: true}
	}
	if got := coordinator.probe(context.Background(), "/slow-list", 20*time.Millisecond, 5*time.Second, slowListing); !got.Reachable {
		t.Fatalf("slow listing after stat = %+v, want reachable", got)
	}
	if got := coordinator.probe(context.Background(), "/slow-list", 20*time.Millisecond, 20*time.Millisecond, slowListing); got.Reachable || got.ErrorCode != ErrCodeTimeout {
		t.Fatalf("slow listing without a list bound = %+v, want timeout", got)
	}

	hungStat := func(string, func()) Result {
		<-release
		return Result{Reachable: true}
	}
	start := time.Now()
	if got := coordinator.probe(context.Background(), "/hung-stat", 20*time.Millisecond, 5*time.Second, hungStat); got.Reachable || got.ErrorCode != ErrCodeTimeout {
		t.Fatalf("hung stat = %+v, want timeout", got)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("hung stat waited %v, want the stat bound, not the list bound", elapsed)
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
