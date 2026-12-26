package processmetrics

import (
	"os"
	"syscall"

	"github.com/prometheus/procfs"
)

func maximumRSS(state *os.ProcessState) (float64, bool) {
	usage, ok := state.SysUsage().(*syscall.Rusage)
	if !ok || usage.Maxrss < 0 {
		return 0, false
	}
	// Linux wait4 reports ru_maxrss in KiB.
	peak := uint64(usage.Maxrss) * 1024
	// The child's ru_maxrss starts at Silo's own peak: os/exec shares Silo's
	// address space until execve, which carries that peak over. Only a value
	// above it is the child's. Silo's peak never falls, so reading it here can
	// miss a child's peak that Silo has since passed. The kernel's counts are
	// approximate and either source can lag, so the value must be above both.
	var own syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &own); err != nil || usage.Maxrss <= own.Maxrss {
		return 0, false
	}
	self, err := procfs.Self()
	if err != nil {
		return 0, false
	}
	status, err := self.NewStatus()
	if err != nil || peak <= status.VmHWM {
		return 0, false
	}
	return float64(peak), true
}
