// Package procmem keeps the Go heap to what the process needs: a soft limit
// from the memory it may use, and freed memory back to the operating system
// once it goes quiet. An operator's GOMEMLIMIT and GOGC win.
package procmem

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"os"
	"runtime/debug"
	"runtime/metrics"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Silo-Server/silo-server/internal/nodemetrics"
)

// limitShare is the part of the memory the process may use that the Go
// runtime tries to stay within. Near it the collector runs more often instead
// of letting garbage double the heap; well below it nothing changes.
//
// The rest is for what the limit does not cover: libvips, ffmpeg and plugin
// processes, and in the all-in-one image PostgreSQL, tuned to a quarter of the
// same memory, with Redis and Meilisearch.
//
// Measured with a test program in a 1000 MB cgroup, 300 MB of it held by
// another process: a 400 MB live heap was killed without a limit, and a 550 MB
// one at 75%. At 70% a 550 MB heap survived every run. A 600 MB heap of small
// linked objects was killed in about half of them, and otherwise kept the
// collector on about two cores. A lower share costs CPU sooner: with 250 MB
// held, 450 MB live took 0.85 of a core at 50% and 0.1 at 70%.
const limitShare = 0.7

// Configure sets the runtime's collector and memory limit. It applies GOGC and
// GOMEMLIMIT itself because the runtime reads them only when the process
// starts, before .env is loaded. Without GOMEMLIMIT the limit is a share of the
// cgroup's or host's memory.
func Configure() {
	if raw := os.Getenv("GOGC"); raw != "" {
		if percent, err := parseGOGC(raw); err != nil {
			slog.Warn("ignoring an invalid setting", "component", "procmem", "setting", "GOGC", "error", err)
		} else {
			debug.SetGCPercent(percent)
		}
	}
	if raw := os.Getenv("GOMEMLIMIT"); raw != "" {
		limit, err := parseGOMEMLIMIT(raw)
		if err == nil {
			debug.SetMemoryLimit(limit)
			return
		}
		slog.Warn("ignoring an invalid setting", "component", "procmem", "setting", "GOMEMLIMIT", "error", err)
	}
	available := nodemetrics.ProcessMemoryLimitBytes()
	if available <= 0 {
		return
	}
	nodemetrics.SetSoftMemoryLimit(int64(float64(available) * limitShare))
}

// settingOff turns either variable's setting off.
const settingOff = "off"

// parseGOGC reads GOGC as the runtime does: a percentage, or off.
func parseGOGC(raw string) (int, error) {
	if raw == settingOff {
		return -1, nil
	}
	percent, err := strconv.ParseInt(raw, 10, 32)
	if err != nil {
		return 0, fmt.Errorf("%q is neither a percentage nor off", raw)
	}
	return int(percent), nil
}

// parseGOMEMLIMIT reads GOMEMLIMIT as the runtime does: bytes, with an
// optional B, KiB, MiB, GiB or TiB, or off.
func parseGOMEMLIMIT(raw string) (int64, error) {
	if raw == settingOff {
		return math.MaxInt64, nil
	}
	number, shift := strings.TrimSuffix(raw, "B"), 0
	for i, unit := range []string{"Ki", "Mi", "Gi", "Ti"} {
		if rest, ok := strings.CutSuffix(number, unit); ok && number != raw {
			number, shift = rest, 10*(i+1)
			break
		}
	}
	limit, err := strconv.ParseInt(number, 10, 64)
	if err != nil || limit < 0 || limit > math.MaxInt64>>shift {
		return 0, fmt.Errorf("%q is not a size such as 2GiB, or off", raw)
	}
	return limit << shift, nil
}

// startupGCPercent is the collection target while the server starts. Startup
// mixes garbage with objects that live as long as the process, and what is
// left between those is never whole pages again: at Go's default a quarter of
// the settled heap was such gaps.
const startupGCPercent = 25

// maxStartup ends the tight collection of a start that takes this long, such
// as one that migrates a large database.
const maxStartup = 10 * time.Minute

// BeginStartup collects tightly until the returned function is called, once
// the server listens, or for maxStartup at most. That restores the target it
// found and returns the memory startup freed. An operator's GOGC applies
// throughout.
func BeginStartup() (done func()) {
	if os.Getenv("GOGC") != "" {
		return func() {}
	}
	previous := debug.SetGCPercent(startupGCPercent)
	finish := sync.OnceFunc(func() {
		debug.SetGCPercent(previous)
		go debug.FreeOSMemory()
	})
	overdue := time.AfterFunc(maxStartup, finish)
	return func() {
		overdue.Stop()
		finish()
	}
}

const (
	quietCheckInterval = 2 * time.Minute
	// quietAllocBytes is the most a quiet process allocates between checks,
	// about half a megabyte a second. A busy one needs its free heap again at
	// once, so returning it would only cost page faults.
	quietAllocBytes = 64 << 20
	// minReleaseBytes is the least worth a collection.
	minReleaseBytes = 16 << 20
)

// ReleaseWhenQuiet returns freed heap memory to the operating system whenever
// the process has gone quiet holding some, until ctx ends. A burst of work
// leaves the heap larger than what stays in use, and the runtime keeps much of
// that for a growth that does not come. It does nothing under GOGC=off, where
// the operator chose not to collect.
func ReleaseWhenQuiet(ctx context.Context) {
	if os.Getenv("GOGC") == settingOff {
		return
	}
	ticker := time.NewTicker(quietCheckInterval)
	defer ticker.Stop()
	last := readHeap().allocated
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		heap := readHeap()
		if heap.shouldRelease(last) {
			debug.FreeOSMemory()
			slog.DebugContext(ctx, "returned unused memory to the operating system", "component", "procmem", "bytes", heap.releasable)
		}
		last = heap.allocated
	}
}

// heapState is what a check reads: the bytes allocated since the process
// started, and the bytes a release would return.
type heapState struct {
	allocated  uint64
	releasable uint64
}

func (h heapState) shouldRelease(lastAllocated uint64) bool {
	return h.allocated-lastAllocated <= quietAllocBytes && h.releasable >= minReleaseBytes
}

func readHeap() heapState {
	samples := []metrics.Sample{
		{Name: "/gc/heap/allocs:bytes"},
		{Name: "/memory/classes/heap/free:bytes"},
		{Name: "/memory/classes/heap/objects:bytes"},
		{Name: "/gc/heap/live:bytes"},
	}
	metrics.Read(samples)
	h := heapState{allocated: samples[0].Value.Uint64(), releasable: samples[1].Value.Uint64()}
	// Objects past what the last collection found live are mostly garbage.
	if objects, live := samples[2].Value.Uint64(), samples[3].Value.Uint64(); objects > live {
		h.releasable += objects - live
	}
	return h
}
