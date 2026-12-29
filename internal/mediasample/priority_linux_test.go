//go:build linux

package mediasample

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/Silo-Server/silo-server/internal/procgroup"
)

// requirePriorityLowering skips the test when this environment does not allow
// lowering a thread's priority, for example under a seccomp profile that
// blocks ioprio_set.
func requirePriorityLowering(t *testing.T) {
	t.Helper()
	var err error
	procgroup.OnDiscardedThread(func() { err = lowerThreadPriority() })
	if err != nil {
		t.Skipf("cannot lower thread priority here: %v", err)
	}
}

// readNice reads the nice value from a /proc stat file.
func readNice(path string) (int, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	nice, ok := parseStatNice(string(data))
	if !ok {
		return 0, fmt.Errorf("no nice value in %s: %q", path, data)
	}
	return nice, nil
}

// statNice reads the nice value (field 19) from a /proc stat file.
func statNice(t *testing.T, path string) int {
	t.Helper()
	nice, err := readNice(path)
	if err != nil {
		t.Fatal(err)
	}
	return nice
}

// parseStatNice extracts the nice value from a /proc stat line. The command
// name, field 2, is parenthesized and may hold spaces, so fields are counted
// from the closing parenthesis; nice is the 17th after it.
func parseStatNice(stat string) (int, bool) {
	fields := strings.Fields(stat[strings.LastIndexByte(stat, ')')+1:])
	if len(fields) < 17 {
		return 0, false
	}
	nice, err := strconv.Atoi(fields[16])
	return nice, err == nil
}

// ioPriority returns the I/O priority of the thread or process id; zero means
// the calling thread.
func ioPriority(t *testing.T, id int) int {
	t.Helper()
	prio, _, errno := unix.Syscall(unix.SYS_IOPRIO_GET, ioprioWhoProcess, uintptr(id), 0)
	if errno != 0 {
		t.Fatalf("ioprio_get(%d): %v", id, errno)
	}
	return int(prio)
}

// startSleep starts a short-lived child through the runner's start path and
// returns it running. The child is killed when the test ends.
func startSleep(t *testing.T, background bool) *exec.Cmd {
	t.Helper()
	cmd := exec.Command("sleep", "30")
	if err := startCommand(cmd, background); err != nil {
		t.Fatalf("starting sleep: %v", err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	return cmd
}

func TestBackgroundPriorityAppliesToChildOnly(t *testing.T) {
	requirePriorityLowering(t)
	// Pin the test goroutine so its own thread's priority can be read before
	// and after.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	selfStat := fmt.Sprintf("/proc/self/task/%d/stat", unix.Gettid())
	selfNice := statNice(t, selfStat)
	selfIO := ioPriority(t, 0)
	if selfNice == backgroundNice {
		t.Skipf("the test already runs at nice %d", backgroundNice)
	}

	// Each start locks and discards a thread of its own.
	for range 5 {
		child := startSleep(t, true)
		pid := child.Process.Pid
		if nice := statNice(t, fmt.Sprintf("/proc/%d/stat", pid)); nice != backgroundNice {
			t.Fatalf("background child nice %d, want %d", nice, backgroundNice)
		}
		if prio := ioPriority(t, pid); prio != backgroundIOPrio {
			t.Fatalf("background child I/O priority %#x, want %#x (idle)", prio, backgroundIOPrio)
		}
	}

	if nice := statNice(t, selfStat); nice != selfNice {
		t.Fatalf("calling thread nice changed from %d to %d", selfNice, nice)
	}
	if prio := ioPriority(t, 0); prio != selfIO {
		t.Fatalf("calling thread I/O priority changed from %#x to %#x", selfIO, prio)
	}

	// The threads that forked the children exit with their goroutines,
	// leaving no thread of this process, main thread included, at the
	// lowered priority.
	deadline := time.Now().Add(5 * time.Second)
	for {
		lowered := loweredThreads(t)
		if len(lowered) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("threads %v still run at nice %d", lowered, backgroundNice)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// loweredThreads lists this process's threads running at background nice.
func loweredThreads(t *testing.T) []string {
	t.Helper()
	tasks, err := filepath.Glob("/proc/self/task/*/stat")
	if err != nil {
		t.Fatal(err)
	}
	var lowered []string
	for _, stat := range tasks {
		data, err := os.ReadFile(stat)
		if err != nil {
			continue // the thread exited
		}
		if nice, ok := parseStatNice(string(data)); ok && nice == backgroundNice {
			lowered = append(lowered, filepath.Base(filepath.Dir(stat)))
		}
	}
	return lowered
}
