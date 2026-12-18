package processmetrics

import (
	"bytes"
	"os"
	"strconv"
	"strings"
	"syscall"
)

var readSelfPeakRSSKiB = selfPeakRSSKiB

func captureStartWatermark() StartWatermark {
	hwmKiB, ok := readSelfPeakRSSKiB()
	return StartWatermark{
		captured:  true,
		hwmKiB:    hwmKiB,
		available: ok,
	}
}

func maximumRSSWithStart(state *os.ProcessState, start StartWatermark) (float64, bool) {
	usage, ok := state.SysUsage().(*syscall.Rusage)
	if !ok {
		return 0, false
	}
	return filterLinuxMaxRSSKiB(int64(usage.Maxrss), start) //nolint:unconvert // syscall.Rusage.Maxrss is int32 on 32-bit Linux (arm/386)
}

func filterLinuxMaxRSSKiB(maxRSSKiB int64, start StartWatermark) (float64, bool) {
	if maxRSSKiB <= 0 {
		return 0, false
	}
	// On Linux, os/exec spawns children with clone(CLONE_VFORK|CLONE_VM), so
	// exec_mmap folds the replaced parent address space's VmHWM into the
	// child's signal->maxrss. wait4's ru_maxrss therefore reports the largest
	// of the replaced exec image's VmHWM, the child's own peak, and any reaped
	// descendant's peak. Omit values at or below the parent's VmHWM rather
	// than recording Silo's memory as the child's peak.
	if !start.available || maxRSSKiB <= start.hwmKiB {
		return 0, false
	}
	// Linux wait4 reports ru_maxrss in KiB.
	return float64(maxRSSKiB) * 1024, true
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
