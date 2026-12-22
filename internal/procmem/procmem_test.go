package procmem

import (
	"math"
	"os"
	"runtime"
	"runtime/debug"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Silo-Server/silo-server/internal/nodemetrics"
)

// keepRuntimeSettings puts the collector's settings back when the test ends
// and starts it at Go's defaults, with neither variable set.
func keepRuntimeSettings(t *testing.T) {
	t.Helper()
	percent, limit := debug.SetGCPercent(100), debug.SetMemoryLimit(math.MaxInt64)
	t.Cleanup(func() {
		debug.SetGCPercent(percent)
		debug.SetMemoryLimit(limit)
	})
	for _, name := range []string{"GOGC", "GOMEMLIMIT"} {
		t.Setenv(name, "")
		if err := os.Unsetenv(name); err != nil {
			t.Fatal(err)
		}
	}
}

func gcPercent() int {
	percent := debug.SetGCPercent(100)
	debug.SetGCPercent(percent)
	return percent
}

// TestConfigure: GOGC and GOMEMLIMIT set after the process started, as .env
// sets them, take effect. Otherwise the limit is a share of what the process
// may use, which does not shrink what sizes work outside the Go heap.
func TestConfigure(t *testing.T) {
	const unset = -2
	for _, tc := range []struct {
		name, gogc, limit string
		wantPercent       int
		wantLimit         int64 // unset for the share
	}{
		{name: "defaults", wantPercent: 100, wantLimit: unset},
		{name: "set", gogc: "60", limit: "300MiB", wantPercent: 60, wantLimit: 300 << 20},
		{name: "off", gogc: "off", limit: "off", wantPercent: -1, wantLimit: math.MaxInt64},
		{name: "plain bytes", limit: "1073741824", wantPercent: 100, wantLimit: 1 << 30},
		{name: "invalid", gogc: "lots", limit: "2GB", wantPercent: 100, wantLimit: unset},
	} {
		t.Run(tc.name, func(t *testing.T) {
			keepRuntimeSettings(t)
			available := nodemetrics.ProcessMemoryLimitBytes()
			if tc.gogc != "" {
				t.Setenv("GOGC", tc.gogc)
			}
			if tc.limit != "" {
				t.Setenv("GOMEMLIMIT", tc.limit)
			}
			Configure()
			if got := gcPercent(); got != tc.wantPercent {
				t.Errorf("GC percent = %d, want %d", got, tc.wantPercent)
			}
			got := debug.SetMemoryLimit(-1)
			if tc.wantLimit != unset {
				if got != tc.wantLimit {
					t.Errorf("memory limit = %d, want %d", got, tc.wantLimit)
				}
				return
			}
			if available <= 0 {
				t.Skip("this system reports no memory limit")
			}
			if got <= 0 || got >= available {
				t.Errorf("memory limit = %d with %d available", got, available)
			}
			if after := nodemetrics.ProcessMemoryLimitBytes(); after != available {
				t.Errorf("ProcessMemoryLimitBytes = %d after the limit, want %d", after, available)
			}
		})
	}
}

// TestBeginStartupEnds: the tight collection of startup never outlives it,
// whether or not the server gets to listening, and never replaces an
// operator's GOGC.
func TestBeginStartupEnds(t *testing.T) {
	t.Run("when the server listens", func(t *testing.T) {
		keepRuntimeSettings(t)
		done := BeginStartup()
		if got := gcPercent(); got != startupGCPercent {
			t.Fatalf("GC percent during startup = %d, want %d", got, startupGCPercent)
		}
		done()
		if got := gcPercent(); got != 100 {
			t.Fatalf("GC percent after startup = %d, want 100", got)
		}
	})
	t.Run("after a long startup", func(t *testing.T) {
		keepRuntimeSettings(t)
		synctest.Test(t, func(t *testing.T) {
			BeginStartup()
			time.Sleep(maxStartup + time.Second) //nolint:forbidigo // synctest advances the virtual clock.
			synctest.Wait()
			if got := gcPercent(); got != 100 {
				t.Fatalf("GC percent after %v = %d, want 100", maxStartup, got)
			}
		})
	})
	t.Run("operator's GOGC", func(t *testing.T) {
		keepRuntimeSettings(t)
		t.Setenv("GOGC", "300")
		Configure()
		done := BeginStartup()
		during := gcPercent()
		done()
		if after := gcPercent(); during != 300 || after != 300 {
			t.Fatalf("GC percent = %d during startup and %d after, want 300", during, after)
		}
	})
}

// TestQuietProcessReleasesFreedHeap: memory a burst left free is worth
// returning while the process allocates little, and only then.
func TestQuietProcessReleasesFreedHeap(t *testing.T) {
	func() {
		burst := make([][]byte, 64)
		for i := range burst {
			burst[i] = make([]byte, 1<<20)
		}
		runtime.KeepAlive(burst)
	}()
	runtime.GC()

	heap := readHeap()
	if !heap.shouldRelease(heap.allocated) {
		t.Fatalf("a quiet process with %d releasable bytes keeps them", heap.releasable)
	}
	if heap.shouldRelease(heap.allocated - quietAllocBytes - 1) {
		t.Fatal("a busy process gives up its free heap")
	}
	debug.FreeOSMemory()
	if after := readHeap(); after.shouldRelease(after.allocated) {
		t.Fatalf("%d bytes still releasable after a release", after.releasable)
	}
}
