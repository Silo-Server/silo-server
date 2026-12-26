//go:build linux

package hls

import (
	"errors"

	"golang.org/x/sys/unix"
)

// waitUnreaped blocks until the process pid has exited and leaves it
// unreaped, a zombie that still holds its process group's id, so that the
// group can be killed with no risk of reaching a group that reused the id.
// It reports whether it waited so.
func waitUnreaped(pid int) bool {
	var info unix.Siginfo
	for {
		err := unix.Waitid(unix.P_PID, pid, &info, unix.WEXITED|unix.WNOWAIT, nil)
		if !errors.Is(err, unix.EINTR) {
			return err == nil
		}
	}
}
