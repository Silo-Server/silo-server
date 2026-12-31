package procmem

import (
	"context"
	"slices"
	"sync/atomic"
	"testing"
	"time"
)

func resetGCControlForTest(t *testing.T) {
	t.Helper()
	gcControl.mu.Lock()
	origStartup := gcControl.startupCount
	origQuiet := gcControl.quietActive
	origBase := gcControl.baseGOGC
	origTight := gcControl.tightened
	gcControl.startupCount = 0
	gcControl.quietActive = false
	gcControl.baseGOGC = 0
	gcControl.tightened = false
	gcControl.mu.Unlock()

	nativeTrimState.mu.Lock()
	origHooks := slices.Clone(nativeTrimState.hooks)
	nativeTrimState.hooks = nil
	nativeTrimState.mu.Unlock()

	quietHookState.mu.Lock()
	origQuietHooks := slices.Clone(quietHookState.hooks)
	quietHookState.hooks = nil
	quietHookState.mu.Unlock()

	origBurst := burstPending.Swap(false)

	t.Cleanup(func() {
		gcControl.mu.Lock()
		gcControl.startupCount = origStartup
		gcControl.quietActive = origQuiet
		gcControl.baseGOGC = origBase
		gcControl.tightened = origTight
		gcControl.mu.Unlock()

		nativeTrimState.mu.Lock()
		nativeTrimState.hooks = origHooks
		nativeTrimState.mu.Unlock()

		quietHookState.mu.Lock()
		quietHookState.hooks = origQuietHooks
		quietHookState.mu.Unlock()

		burstPending.Store(origBurst)
	})
}

func TestEffectiveLimitShare(t *testing.T) {
	hasBundled := func(p string) bool { return p == omnibusBundledPostgresMarker }
	noBundled := func(string) bool { return false }

	if got := effectiveLimitShare(hasBundled); got != omnibusLimitShare {
		t.Errorf("bundled omnibus share = %v, want %v", got, omnibusLimitShare)
	}
	if got := effectiveLimitShare(noBundled); got != limitShare {
		t.Errorf("external DB share = %v, want %v", got, limitShare)
	}
}

func TestReleaseNowRespectsGOGCOff(t *testing.T) {
	var frees, trims int
	releaseNow(func(string) string { return "off" }, func() { frees++ }, func() { trims++ })
	if frees != 0 || trims != 1 {
		t.Fatalf("GOGC=off: frees=%d trims=%d, want 0/1", frees, trims)
	}

	releaseNow(func(string) string { return "" }, func() { frees++ }, func() { trims++ })
	if frees != 1 || trims != 2 {
		t.Fatalf("default GOGC: frees=%d trims=%d, want 1/2", frees, trims)
	}
}

func TestBeginStartupCallsNativeTrim(t *testing.T) {
	resetGCControlForTest(t)
	t.Setenv("GOGC", "")

	trimmed := make(chan struct{}, 1)
	RegisterNativeTrim(func() {
		select {
		case trimmed <- struct{}{}:
		default:
		}
	})

	done := BeginStartup()
	done()

	select {
	case <-trimmed:
	case <-time.After(5 * time.Second):
		t.Fatal("expected BeginStartup finish to invoke registered native trim hook")
	}
}

func TestReleaseWhenQuietDynamicGOGCTrimAndQuietHooks(t *testing.T) {
	resetGCControlForTest(t)
	t.Setenv("GOGC", "")

	currentGC := 100
	var gcHistory []int
	setGC := func(p int) int {
		prev := currentGC
		currentGC = p
		gcHistory = append(gcHistory, p)
		return prev
	}

	samples := []heapState{
		{allocated: 0, releasable: 0},                                   // initial
		{allocated: 1 << 20, releasable: 1 << 20},                       // tick 1 (t=30s): enter quiet -> quiet hook, release
		{allocated: 2 << 20, releasable: 2 << 20},                       // tick 2 (t=60s): still quiet, < 4 MiB -> no release
		{allocated: 3 << 20, releasable: 4 << 20},                       // tick 3 (t=90s): still quiet, >= 4 MiB -> release, no quiet hook
		{allocated: 3<<20 + quietAllocBytes + 1, releasable: 8 << 20},   // tick 4 (t=120s): busy -> restore GOGC
		{allocated: 4<<20 + quietAllocBytes + 1, releasable: 1 << 20},   // tick 5 (t=140s): passive re-entry within cooldown -> suppressed, stays pending
		{allocated: 4<<20 + quietAllocBytes + 2, releasable: 1 << 20},   // tick 5b (t=160s): still quiet after cooldown expires -> pending quiet hook retries
		{allocated: 4<<20 + 2*quietAllocBytes + 3, releasable: 8 << 20}, // tick 6 (t=300s): busy
		{allocated: 5<<20 + 2*quietAllocBytes + 3, releasable: 1 << 20}, // tick 7 (t=330s): passive re-entry after cooldown -> quiet hook + release
		{allocated: 6<<20 + 2*quietAllocBytes + 3, releasable: 1 << 20}, // tick 8 (t=360s): still quiet + NoteBurst -> quiet hook + release immediately
		{allocated: 6<<20 + 3*quietAllocBytes + 4, releasable: 8 << 20}, // tick 9 (t=390s): busy right after NoteBurst -> must NOT drop burst flag
		{allocated: 7<<20 + 3*quietAllocBytes + 4, releasable: 1 << 20}, // tick 10 (t=420s): quiet within cooldown -> deferred NoteBurst still triggers quiet hook
	}
	var idx atomic.Int32
	sample := func() heapState {
		i := int(idx.Add(1) - 1)
		if i >= len(samples) {
			return samples[len(samples)-1]
		}
		return samples[i]
	}

	var nowNano atomic.Int64
	baseTime := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	nowNano.Store(baseTime.UnixNano())
	nowFn := func() time.Time { return time.Unix(0, nowNano.Load()) }

	var frees, trims, quietHooks atomic.Int32
	trimDone := make(chan struct{}, 10)
	freeFn := func() {
		frees.Add(1)
	}
	trimFn := func() {
		trims.Add(1)
		trimDone <- struct{}{}
	}
	quietHookFn := func() {
		quietHooks.Add(1)
	}

	ticks := make(chan time.Time)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		releaseWhenQuietLoop(ctx, ticks, nowFn, sample, setGC, freeFn, trimFn, quietHookFn, takeBurst)
	}()

	// Tick 1 (t=30s): enters quiet -> tightens GC to 25, runs quiet hook, releases+trims.
	nowNano.Store(baseTime.Add(30 * time.Second).UnixNano())
	ticks <- time.Now()
	<-trimDone
	if currentGC != quietGCPercent {
		t.Fatalf("tick 1 GC = %d, want %d", currentGC, quietGCPercent)
	}
	if frees.Load() != 1 || trims.Load() != 1 || quietHooks.Load() != 1 {
		t.Fatalf("tick 1 frees=%d trims=%d quietHooks=%d, want 1/1/1", frees.Load(), trims.Load(), quietHooks.Load())
	}

	// Tick 2 (t=60s): still quiet, releasable < 4 MiB -> stays 25, no release.
	nowNano.Store(baseTime.Add(60 * time.Second).UnixNano())
	ticks <- time.Now()
	// Tick 3 (t=90s): still quiet, releasable >= 4 MiB -> releases+trims, does NOT re-run quiet hook.
	nowNano.Store(baseTime.Add(90 * time.Second).UnixNano())
	ticks <- time.Now()
	<-trimDone
	if frees.Load() != 2 || trims.Load() != 2 || quietHooks.Load() != 1 {
		t.Fatalf("tick 3 frees=%d trims=%d quietHooks=%d, want 2/2/1", frees.Load(), trims.Load(), quietHooks.Load())
	}

	// Tick 4 (t=120s): busy -> restores GC to 100, no release.
	nowNano.Store(baseTime.Add(120 * time.Second).UnixNano())
	ticks <- time.Now()
	// Tick 5 (t=140s): passive re-entry inside 2m cooldown (110s < 2m) -> suppressed, stays pending.
	nowNano.Store(baseTime.Add(140 * time.Second).UnixNano())
	ticks <- time.Now()
	<-trimDone
	if frees.Load() != 3 || trims.Load() != 3 || quietHooks.Load() != 1 {
		t.Fatalf("tick 5 (within passive cooldown) frees=%d trims=%d quietHooks=%d, want 3/3/1", frees.Load(), trims.Load(), quietHooks.Load())
	}

	// Tick 5b (t=160s): still quiet once cooldown expires (130s >= 2m) -> deferred quiet hook retries.
	nowNano.Store(baseTime.Add(160 * time.Second).UnixNano())
	ticks <- time.Now()
	<-trimDone
	if frees.Load() != 4 || trims.Load() != 4 || quietHooks.Load() != 2 {
		t.Fatalf("tick 5b (deferred hook retry after cooldown) frees=%d trims=%d quietHooks=%d, want 4/4/2", frees.Load(), trims.Load(), quietHooks.Load())
	}

	// Tick 6 (t=300s): busy.
	nowNano.Store(baseTime.Add(300 * time.Second).UnixNano())
	ticks <- time.Now()
	// Tick 7 (t=330s): passive re-entry after 2m cooldown (170s >= 2m) -> runs quiet hook.
	nowNano.Store(baseTime.Add(330 * time.Second).UnixNano())
	ticks <- time.Now()
	<-trimDone
	if frees.Load() != 5 || trims.Load() != 5 || quietHooks.Load() != 3 {
		t.Fatalf("tick 7 (after cooldown) frees=%d trims=%d quietHooks=%d, want 5/5/3", frees.Load(), trims.Load(), quietHooks.Load())
	}

	// Tick 8 (t=360s): already quiet, explicit NoteBurst bypasses passive cooldown -> runs quiet hook & releases.
	nowNano.Store(baseTime.Add(360 * time.Second).UnixNano())
	NoteBurst()
	ticks <- time.Now()
	<-trimDone
	if frees.Load() != 6 || trims.Load() != 6 || quietHooks.Load() != 4 {
		t.Fatalf("tick 8 (NoteBurst) frees=%d trims=%d quietHooks=%d, want 6/6/4", frees.Load(), trims.Load(), quietHooks.Load())
	}

	// Tick 9 (t=390s): NoteBurst followed by a busy tick must preserve the burst flag.
	nowNano.Store(baseTime.Add(390 * time.Second).UnixNano())
	NoteBurst()
	ticks <- time.Now()
	// Tick 10 (t=420s): returns quiet inside the 2m passive cooldown (60s after tick 8) -> preserved burst runs quiet hook.
	nowNano.Store(baseTime.Add(420 * time.Second).UnixNano())
	ticks <- time.Now()
	<-trimDone
	if frees.Load() != 7 || trims.Load() != 7 || quietHooks.Load() != 5 {
		t.Fatalf("tick 10 (NoteBurst preserved across busy tick) frees=%d trims=%d quietHooks=%d, want 7/7/5", frees.Load(), trims.Load(), quietHooks.Load())
	}

	// Cancel restores GC to 100.
	cancel()
	<-done
	if currentGC != 100 {
		t.Fatalf("after cancel GC = %d, want 100", currentGC)
	}
	wantHistory := []int{25, 100, 25, 100, 25, 100, 25, 100}
	if !slices.Equal(gcHistory, wantHistory) {
		t.Fatalf("gcHistory = %v, want %v", gcHistory, wantHistory)
	}
}

func TestReleaseWhenQuietRespectsExplicitGOGC(t *testing.T) {
	resetGCControlForTest(t)
	t.Setenv("GOGC", "200")

	var gcCalls atomic.Int32
	setGC := func(p int) int {
		gcCalls.Add(1)
		return 200
	}

	samples := []heapState{
		{allocated: 0, releasable: 0},
		{allocated: 1 << 20, releasable: 5 << 20},
	}
	var idx atomic.Int32
	sample := func() heapState {
		i := int(idx.Add(1) - 1)
		if i >= len(samples) {
			return samples[len(samples)-1]
		}
		return samples[i]
	}

	released := make(chan struct{}, 1)
	ticks := make(chan time.Time)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		releaseWhenQuietLoop(ctx, ticks, time.Now, sample, setGC, func() {}, func() { released <- struct{}{} }, nil, takeBurst)
	}()

	ticks <- time.Now()
	<-released
	cancel()
	<-done

	if gcCalls.Load() != 0 {
		t.Fatalf("setGCPercent called %d times with explicit GOGC=200, want 0", gcCalls.Load())
	}
}

func TestReleaseWhenQuietSkipsWhenGOGCOff(t *testing.T) {
	resetGCControlForTest(t)
	t.Setenv("GOGC", "off")

	done := make(chan struct{})
	go func() {
		defer close(done)
		ReleaseWhenQuiet(context.Background())
	}()

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("ReleaseWhenQuiet did not return immediately under GOGC=off")
	}
}
