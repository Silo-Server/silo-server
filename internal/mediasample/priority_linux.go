//go:build linux

package mediasample

import (
	"errors"
	"fmt"
	"log/slog"
	"os/exec"
	"sync"

	"golang.org/x/sys/unix"

	"github.com/Silo-Server/silo-server/internal/procgroup"
)

// Background runs start at the lowest CPU priority and in the idle I/O class,
// so analysis only uses CPU and disk time that playback leaves free.
const (
	backgroundNice = 19

	// ioprio_set(2) values; golang.org/x/sys/unix does not define them.
	ioprioWhoProcess = 1
	ioprioClassIdle  = 3
	ioprioClassShift = 13
)

// backgroundIOPrio is IOPRIO_PRIO_VALUE(IOPRIO_CLASS_IDLE, 0).
const backgroundIOPrio = ioprioClassIdle << ioprioClassShift

var priorityWarning sync.Once

// startBackground starts cmd with background priority.
//
// Linux keeps nice and I/O priority per thread, and a child forked from a
// thread inherits both, so cmd is forked from a thread that is lowered first
// and then discarded.
//
// If the priority cannot be fully lowered, the child starts with whatever
// part of it took effect and the first failure is logged.
func startBackground(cmd *exec.Cmd) (err error) {
	procgroup.OnDiscardedThread(func() {
		if err := lowerThreadPriority(); err != nil {
			priorityWarning.Do(func() {
				slog.Warn("could not fully lower background media sampling priority", "error", err)
			})
		}
		err = cmd.Start()
	})
	return err
}

// lowerThreadPriority sets the calling thread's nice value and I/O priority.
// It tries both and reports every failure.
func lowerThreadPriority() error {
	var errs []error
	if err := unix.Setpriority(unix.PRIO_PROCESS, 0, backgroundNice); err != nil {
		errs = append(errs, fmt.Errorf("setting nice %d: %w", backgroundNice, err))
	}
	if _, _, errno := unix.Syscall(unix.SYS_IOPRIO_SET, ioprioWhoProcess, 0, backgroundIOPrio); errno != 0 {
		errs = append(errs, fmt.Errorf("setting idle I/O priority: %w", errno))
	}
	return errors.Join(errs...)
}
