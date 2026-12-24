package debugserver

import "runtime"

// startupRate is the heap profile rate Go started with: one sample per
// 512 KiB allocated, or what GODEBUG=memprofilerate asked for.
var startupRate = runtime.MemProfileRate

// SetMemoryProfiling turns heap profile sampling on or off. Go samples in
// every program that links a heap profile handler, whether or not anything
// serves it, and keeps a record of every distinct sampled stack until the
// process exits: tens of megabytes on a busy server. So a process without the
// listener turns it off, as early in main as it can.
//
// On is always the rate Go started with. A profile weighs every record by the
// current rate, so another one would misstate what was allocated before main.
func SetMemoryProfiling(on bool) {
	if on {
		runtime.MemProfileRate = startupRate
	} else {
		runtime.MemProfileRate = 0
	}
}
