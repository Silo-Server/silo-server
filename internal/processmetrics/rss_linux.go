package processmetrics

import (
	"bytes"
	"os"
	"strconv"
	"strings"
	"syscall"
)

func maximumRSS(state *os.ProcessState) (float64, bool) {
	usage, ok := state.SysUsage().(*syscall.Rusage)
	if !ok || usage.Maxrss <= 0 {
		return 0, false
	}
	// On Linux, os/exec spawns children with clone(CLONE_VFORK|CLONE_VM), so
	// exec_mmap folds the parent's VmHWM into the child's signal->maxrss.
	// wait4's ru_maxrss therefore reports max(parent VmHWM, child peak).
	// Omit values at or below Silo's own VmHWM rather than recording Silo's
	// memory as the child's peak.
	parentHWMKiB, ok := selfPeakRSSKiB()
	if !ok || usage.Maxrss <= parentHWMKiB {
		return 0, false
	}
	// Linux wait4 reports ru_maxrss in KiB.
	return float64(usage.Maxrss) * 1024, true
}

func selfPeakRSSKiB() (int64, bool) {
	data, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return 0, false
	}
	return parseProcStatusVmHWMKiB(data)
}

func parseProcStatusVmHWMKiB(data []byte) (int64, bool) {
	for _, line := range bytes.Split(data, []byte{'\n'}) {
		if !bytes.HasPrefix(line, []byte("VmHWM:")) {
			continue
		}
		fields := strings.Fields(string(line[len("VmHWM:"):]))
		if len(fields) < 1 {
			return 0, false
		}
		if len(fields) >= 2 && !strings.EqualFold(fields[1], "kB") {
			return 0, false
		}
		v, err := strconv.ParseInt(fields[0], 10, 64)
		if err != nil || v <= 0 {
			return 0, false
		}
		return v, true
	}
	return 0, false
}
