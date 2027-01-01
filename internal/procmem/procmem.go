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
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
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
const (
	limitShare = 0.7

	// omnibusLimitShare tightens the Go soft limit when the process shares a
	// container with bundled local PostgreSQL (leaving headroom for
	// PostgreSQL, FFmpeg, and libvips across container sizes).
	omnibusLimitShare = 0.55

	// omnibusBundledPostgresMarker is written by the omnibus init-config script
	// if and only if the container runs the bundled PostgreSQL service.
	omnibusBundledPostgresMarker = "/run/silo-omnibus/postgres.enabled"
)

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
	share := effectiveLimitShare(fileExists)
	nodemetrics.SetSoftMemoryLimit(int64(float64(available) * share))
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func effectiveLimitShare(exists func(string) bool) float64 {
	if exists != nil && exists(omnibusBundledPostgresMarker) {
		return omnibusLimitShare
	}
	return limitShare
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

// quietGCPercent is the collection target while the server is quiet, keeping
// idle heap overhead small until traffic resumes.
const quietGCPercent = 25

// maxStartup ends the tight collection of a start that takes this long, such
// as one that migrates a large database.
const maxStartup = 10 * time.Minute

var nativeTrimState = struct {
	mu    sync.Mutex
	hooks []func()
}{}

// RegisterNativeTrim registers a callback that returns unused native memory
// (for example, libvips caches or allocator arenas) to the operating system.
// Hooks run when startup finishes and whenever ReleaseWhenQuiet releases memory.
func RegisterNativeTrim(fn func()) {
	if fn == nil {
		return
	}
	nativeTrimState.mu.Lock()
	nativeTrimState.hooks = append(nativeTrimState.hooks, fn)
	nativeTrimState.mu.Unlock()
}

func trimNativeMemory() {
	nativeTrimState.mu.Lock()
	hooks := slices.Clone(nativeTrimState.hooks)
	nativeTrimState.mu.Unlock()
	for _, fn := range hooks {
		fn()
	}
}

var quietHookState = struct {
	mu    sync.Mutex
	hooks []func()
}{}

var burstPending atomic.Bool

// RegisterQuietHook registers a callback invoked once whenever the process
// settles into a quiet period (after startup, after an allocation burst, or
// after a caller signals NoteBurst). Subsystems use it to drop post-burst
// retained state such as idle pooled database backends whose private caches
// grew during a scan.
func RegisterQuietHook(fn func()) {
	if fn == nil {
		return
	}
	quietHookState.mu.Lock()
	quietHookState.hooks = append(quietHookState.hooks, fn)
	quietHookState.mu.Unlock()
}

func runQuietHooks() {
	quietHookState.mu.Lock()
	hooks := slices.Clone(quietHookState.hooks)
	quietHookState.mu.Unlock()
	for _, fn := range hooks {
		fn()
	}
}

// NoteBurst records that a burst workload (such as a library scan or artwork
// batch) finished. The next quiet check in ReleaseWhenQuiet runs quiet-entry
// hooks and returns freed memory even if the burst allocated less Go heap than
// quietAllocBytes.
func NoteBurst() {
	burstPending.Store(true)
}

func takeBurst() bool {
	return burstPending.Swap(false)
}

// gcControl coordinates tight GC periods across BeginStartup and
// ReleaseWhenQuiet so overlapping periods never overwrite the saved base GOGC.
var gcControl = struct {
	mu           sync.Mutex
	startupCount int
	quietActive  bool
	baseGOGC     int
	tightened    bool
}{}

func enterTightGC(isStartup bool, percent int, setGCPercent func(int) int) {
	gcControl.mu.Lock()
	defer gcControl.mu.Unlock()
	if isStartup {
		gcControl.startupCount++
	} else {
		gcControl.quietActive = true
	}
	if !gcControl.tightened {
		gcControl.baseGOGC = setGCPercent(percent)
		gcControl.tightened = true
	}
}

func leaveTightGC(isStartup bool, setGCPercent func(int) int) {
	gcControl.mu.Lock()
	defer gcControl.mu.Unlock()
	if isStartup {
		if gcControl.startupCount > 0 {
			gcControl.startupCount--
		}
	} else {
		gcControl.quietActive = false
	}
	if gcControl.tightened && gcControl.startupCount == 0 && !gcControl.quietActive {
		setGCPercent(gcControl.baseGOGC)
		gcControl.tightened = false
	}
}

// BeginStartup collects tightly until the returned function is called, once
// the server listens, or for maxStartup at most. That restores the target it
// found and returns the memory startup freed. An operator's GOGC applies
// throughout.
func BeginStartup() (done func()) {
	if raw := os.Getenv("GOGC"); raw != "" {
		if raw == settingOff {
			return func() {}
		}
		return sync.OnceFunc(func() {
			go trimNativeMemory()
		})
	}
	enterTightGC(true, startupGCPercent, debug.SetGCPercent)
	finish := sync.OnceFunc(func() {
		leaveTightGC(true, debug.SetGCPercent)
		go func() {
			debug.FreeOSMemory()
			trimNativeMemory()
		}()
	})
	overdue := time.AfterFunc(maxStartup, finish)
	return func() {
		overdue.Stop()
		finish()
	}
}

// ReleaseNow returns unused heap and native memory to the operating system
// immediately (for example after deferred startup initialization completes).
// Under GOGC=off it skips the forced Go collection and only runs registered
// native trim hooks.
func ReleaseNow() {
	releaseNow(os.Getenv, debug.FreeOSMemory, trimNativeMemory)
}

func releaseNow(getenv func(string) string, freeOSMemory, trimNative func()) {
	if getenv == nil || getenv("GOGC") != settingOff {
		freeOSMemory()
	}
	trimNative()
}

const (
	quietCheckInterval = 30 * time.Second
	// quietAllocBytes is the most a quiet process allocates between checks,
	// about half a megabyte a second. A busy one needs its free heap again at
	// once, so returning it would only cost page faults.
	quietAllocBytes = 16 << 20
	// minReleaseBytes is the least worth a collection.
	minReleaseBytes = 4 << 20
	// quietHookPassiveCooldown prevents a server hovering near quietAllocBytes
	// from resetting open database pools on every 30s tick when no explicit
	// burst workload (NoteBurst) occurred.
	quietHookPassiveCooldown = 2 * time.Minute
)

// ReleaseWhenQuiet returns freed heap memory to the operating system whenever
// the process has gone quiet holding some, until ctx ends. A burst of work
// leaves the heap larger than what stays in use, and the runtime keeps much of
// that for a growth that does not come. While quiet and GOGC is unset, it also
// tightens GC to quietGCPercent and restores the previous target once activity
// resumes. It does nothing under GOGC=off, where the operator chose not to
// collect.
func ReleaseWhenQuiet(ctx context.Context) {
	if os.Getenv("GOGC") == settingOff {
		return
	}
	ticker := time.NewTicker(quietCheckInterval)
	defer ticker.Stop()
	releaseWhenQuietLoop(ctx, ticker.C, time.Now, readHeap, debug.SetGCPercent, debug.FreeOSMemory, trimNativeMemory, runQuietHooks, takeBurst)
}

func releaseWhenQuietLoop(
	ctx context.Context,
	ticks <-chan time.Time,
	now func() time.Time,
	sample func() heapState,
	setGCPercent func(int) int,
	freeOSMemory func(),
	trimNative func(),
	onEnterQuiet func(),
	consumeBurst func() bool,
) {
	last := sample().allocated
	inQuiet := false
	tightenedByQuiet := false
	quietHookPending := false
	var lastQuietHook time.Time
	defer func() {
		if tightenedByQuiet {
			leaveTightGC(false, setGCPercent)
		}
	}()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticks:
		}
		heap := sample()
		if heap.isQuiet(last) {
			burst := consumeBurst != nil && consumeBurst()
			enteredQuiet := !inQuiet || burst
			inQuiet = true
			if enteredQuiet {
				quietHookPending = true
			}
			if enteredQuiet && !tightenedByQuiet && os.Getenv("GOGC") == "" {
				enterTightGC(false, quietGCPercent, setGCPercent)
				tightenedByQuiet = true
			}
			runHooks := false
			if quietHookPending && onEnterQuiet != nil {
				ts := now()
				if burst || lastQuietHook.IsZero() || ts.Sub(lastQuietHook) >= quietHookPassiveCooldown {
					runHooks = true
					lastQuietHook = ts
					quietHookPending = false
				}
			}
			if runHooks {
				onEnterQuiet()
			}
			if enteredQuiet || runHooks || heap.releasable >= minReleaseBytes {
				freeOSMemory()
				trimNative()
				slog.DebugContext(ctx, "returned unused memory to the operating system", "component", "procmem", "bytes", heap.releasable)
			}
		} else {
			inQuiet = false
			if tightenedByQuiet {
				leaveTightGC(false, setGCPercent)
				tightenedByQuiet = false
			}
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

func (h heapState) isQuiet(lastAllocated uint64) bool {
	return h.allocated-lastAllocated <= quietAllocBytes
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
