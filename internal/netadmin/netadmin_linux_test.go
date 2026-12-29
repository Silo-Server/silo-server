//go:build linux && cgo

package netadmin

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func TestChildrenStartWithoutNetAdmin(t *testing.T) {
	if os.Getenv("SILO_TEST_NET_ADMIN") != "1" {
		t.Skip("requires SILO_TEST_NET_ADMIN=1 in a Linux container with NET_ADMIN")
	}

	state := Current()
	if !state.HeldAtStart {
		t.Errorf("HeldAtStart = false, want true; Current() = %+v", state)
	}
	if state.Helper != HelperRunning {
		t.Errorf("Helper = %q, want %q; Current() = %+v", state.Helper, HelperRunning, state)
	}
	if state.ChildrenInherit {
		t.Errorf("ChildrenInherit = true, want false; Current() = %+v", state)
	}
	if state.Threads != 1 {
		t.Errorf("Threads = %d, want 1; Current() = %+v", state.Threads, state)
	}

	for _, path := range threadStatusPaths(t) {
		status := readCapabilityStatus(t, path, readStatusFile(t, path))
		fields := []string{"CapInh", "CapPrm", "CapEff", "CapAmb"}
		if status["NoNewPrivs"] != 1 || status["CapEff"]&(1<<unix.CAP_SETPCAP) != 0 {
			fields = append(fields, "CapBnd")
		}
		assertNetAdminAbsent(t, path, status, fields)
	}

	// A root exec can regain permitted capabilities from the bounding set.
	// Read the executed child's status rather than trusting the parent's state.
	output, err := exec.CommandContext(t.Context(), "cat", "/proc/self/status").CombinedOutput()
	if err != nil {
		t.Fatalf("child cat /proc/self/status: %v; output: %s", err, output)
	}
	status := readCapabilityStatus(t, "child cat /proc/self/status", output)
	assertNetAdminAbsent(t, "child cat /proc/self/status", status, []string{"CapEff", "CapPrm"})
}

func threadStatusPaths(t *testing.T) []string {
	t.Helper()
	paths, err := filepath.Glob("/proc/self/task/*/status")
	if err != nil {
		t.Fatalf("enumerate thread status files: %v", err)
	}
	if len(paths) == 0 {
		t.Fatal("no thread status files found in /proc/self/task")
	}
	return paths
}

func readStatusFile(t *testing.T, path string) []byte {
	t.Helper()
	contents, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return contents
}

func readCapabilityStatus(t *testing.T, source string, contents []byte) map[string]uint64 {
	t.Helper()
	status := make(map[string]uint64)
	for _, line := range strings.Split(string(contents), "\n") {
		name, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		base := 16
		switch name {
		case "CapInh", "CapPrm", "CapEff", "CapBnd", "CapAmb":
		case "NoNewPrivs":
			base = 10
		default:
			continue
		}
		parsed, err := strconv.ParseUint(strings.TrimSpace(value), base, 64)
		if err != nil {
			t.Fatalf("%s: parse %s: %v", source, name, err)
		}
		status[name] = parsed
	}
	for _, name := range []string{"CapInh", "CapPrm", "CapEff", "CapBnd", "CapAmb", "NoNewPrivs"} {
		if _, ok := status[name]; !ok {
			t.Fatalf("%s: missing %s; cannot prove capability containment", source, name)
		}
	}
	return status
}

func assertNetAdminAbsent(t *testing.T, source string, status map[string]uint64, fields []string) {
	t.Helper()
	const netAdminBit = uint64(1) << 12
	for _, name := range fields {
		if status[name]&netAdminBit != 0 {
			t.Errorf("%s: %s = %#x, want NET_ADMIN bit 12 clear", source, name, status[name])
		}
	}
}
