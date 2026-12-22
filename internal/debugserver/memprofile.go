package debugserver

import (
	"os"
	"runtime"
	"strings"
)

// memoryProfileRate is the mean number of bytes allocated between heap
// profile samples while the listener is on. Go keeps a record of every
// distinct sampled stack until the process exits, about 550 bytes each. At
// Go's default of 512 KiB a busy server collects tens of megabytes of them in
// a day; four times that rate halves the records and still finds a holder of
// ten megabytes.
const memoryProfileRate = 2 << 20

// SetMemoryProfiling turns heap profile sampling on or off. Go samples in
// every program that links a heap profile handler, whether or not anything
// serves it, so a process without the listener turns it off, as early in main
// as it can: what was sampled before stays recorded. GODEBUG=memprofilerate
// overrides both.
func SetMemoryProfiling(on bool) {
	if strings.Contains(os.Getenv("GODEBUG"), "memprofilerate=") {
		return
	}
	rate := 0
	if on {
		rate = memoryProfileRate
	}
	runtime.MemProfileRate = rate
}
