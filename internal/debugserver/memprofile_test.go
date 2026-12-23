package debugserver

import (
	"net"
	"runtime"
	"testing"
)

// TestMemoryProfilingFollowsTheListener: a process without the listener
// samples nothing, and one with it samples at the rate Go started with, or
// what was allocated before main would be weighed wrongly.
func TestMemoryProfilingFollowsTheListener(t *testing.T) {
	t.Cleanup(func() { runtime.MemProfileRate = startupRate })
	if startupRate == 0 {
		t.Fatal("Go started without heap profile sampling")
	}
	SetMemoryProfiling(false)
	if runtime.MemProfileRate != 0 {
		t.Fatalf("rate without the listener = %d, want 0", runtime.MemProfileRate)
	}
	SetMemoryProfiling(true)
	if runtime.MemProfileRate != startupRate {
		t.Fatalf("rate with the listener = %d, want %d", runtime.MemProfileRate, startupRate)
	}

	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = taken.Close() }()
	if _, err := Start(Config{Listen: taken.Addr().String()}, "test"); err == nil {
		t.Fatal("Start on a taken port succeeded")
	}
	if runtime.MemProfileRate != 0 {
		t.Fatalf("rate after the listener failed to start = %d, want 0", runtime.MemProfileRate)
	}
}
