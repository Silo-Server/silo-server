package debugserver

import (
	"runtime"
	"testing"
)

func TestResolveStartupRateDistinguishesDeferredFromExplicitZero(t *testing.T) {
	if got := resolveStartupRate(0, true); got != defaultMemProfileRate {
		t.Fatalf("resolveStartupRate(0, deferred=true) = %d, want %d", got, defaultMemProfileRate)
	}
	if got := resolveStartupRate(0, false); got != 0 {
		t.Fatalf("resolveStartupRate(0, deferred=false) = %d, want 0 (respect explicit GODEBUG=memprofilerate=0)", got)
	}
	if got := resolveStartupRate(128*1024, false); got != 128*1024 {
		t.Fatalf("resolveStartupRate(128KiB, false) = %d, want %d", got, 128*1024)
	}
}

func TestSetMemoryProfilingToggle(t *testing.T) {
	origRate := runtime.MemProfileRate
	origStartup := startupRate
	t.Cleanup(func() {
		runtime.MemProfileRate = origRate
		startupRate = origStartup
	})

	startupRate = resolveStartupRate(0, true)
	SetMemoryProfiling(false)
	if runtime.MemProfileRate != 0 {
		t.Fatalf("MemProfileRate after off = %d, want 0", runtime.MemProfileRate)
	}
	SetMemoryProfiling(true)
	if runtime.MemProfileRate != defaultMemProfileRate {
		t.Fatalf("MemProfileRate after on (deferred) = %d, want %d", runtime.MemProfileRate, defaultMemProfileRate)
	}

	startupRate = resolveStartupRate(0, false)
	SetMemoryProfiling(true)
	if runtime.MemProfileRate != 0 {
		t.Fatalf("MemProfileRate after on (explicit zero) = %d, want 0", runtime.MemProfileRate)
	}
}
