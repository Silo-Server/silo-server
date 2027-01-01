package debugserver

import (
	"os"
	"runtime"
)

// defaultMemProfileRate is Go's standard heap profile sampling rate (512 KiB),
// used as a fallback when the omnibus launcher deferred pre-main sampling via
// GODEBUG=memprofilerate=0 + SILO_MEMPROFILE_DEFERRED=1 and profiling is
// enabled later from .env.
const (
	defaultMemProfileRate = 512 * 1024
	deferredMemProfileEnv = "SILO_MEMPROFILE_DEFERRED"
)

// startupRate is the heap profile rate Go started with: one sample per
// 512 KiB allocated, or what GODEBUG=memprofilerate asked for. If the omnibus
// launcher deferred sampling with SILO_MEMPROFILE_DEFERRED=1, fall back to
// Go's default rate when enabling profiling later; an operator's explicit
// GODEBUG=memprofilerate=0 without that marker stays 0.
var startupRate = resolveStartupRate(runtime.MemProfileRate, os.Getenv(deferredMemProfileEnv) == "1")

func resolveStartupRate(rate int, deferred bool) int {
	if rate <= 0 && deferred {
		return defaultMemProfileRate
	}
	return rate
}

// SetMemoryProfiling turns heap profile sampling on or off. Go samples in
// every program that links a heap profile handler, whether or not anything
// serves it, and keeps a record of every distinct sampled stack until the
// process exits: tens of megabytes on a busy server. So a process without the
// listener turns it off, as early in main as it can.
//
// On is always the rate Go started with (or Go's default when startup set
// memprofilerate=0). A profile weighs every record by the current rate, so
// another one would misstate what was allocated before main.
func SetMemoryProfiling(on bool) {
	if on {
		runtime.MemProfileRate = startupRate
	} else {
		runtime.MemProfileRate = 0
	}
}
