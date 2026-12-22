package debugserver

import (
	"runtime"
	"testing"
)

// TestMemoryProfilingFollowsTheListener: a process without the listener
// samples nothing, one with it samples, and an operator's GODEBUG wins.
func TestMemoryProfilingFollowsTheListener(t *testing.T) {
	before := runtime.MemProfileRate
	t.Cleanup(func() { runtime.MemProfileRate = before })
	t.Setenv("GODEBUG", "")
	SetMemoryProfiling(false)
	if runtime.MemProfileRate != 0 {
		t.Fatalf("rate without the listener = %d, want 0", runtime.MemProfileRate)
	}
	SetMemoryProfiling(true)
	if runtime.MemProfileRate != memoryProfileRate {
		t.Fatalf("rate with the listener = %d, want %d", runtime.MemProfileRate, memoryProfileRate)
	}
	// Set after startup, as .env does: the runtime no longer reads it itself.
	SetMemoryProfiling(false)
	t.Setenv("GODEBUG", "madvdontneed=1,memprofilerate=4096")
	SetMemoryProfiling(true)
	if runtime.MemProfileRate != 4096 {
		t.Fatalf("rate with GODEBUG=memprofilerate=4096 = %d, want 4096", runtime.MemProfileRate)
	}
}
