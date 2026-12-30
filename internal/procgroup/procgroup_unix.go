//go:build unix

package procgroup

import (
	"errors"
	"os"
	"os/exec"
	"runtime"
	"syscall"
)

func sysProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setpgid: true}
}

// Kill kills a started command from CommandContext and every process in its
// group. It returns os.ErrProcessDone when none is left. Call it before Wait
// returns: once the command is reaped its pid, and so its group id, may be
// reused.
func Kill(cmd *exec.Cmd) error {
	err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	if errors.Is(err, syscall.ESRCH) {
		return os.ErrProcessDone
	}
	return err
}

// Renice lowers a started command from CommandContext, and every process and
// thread in its group, to the given nice value. It never raises their
// priority, so a server already running below it keeps its own.
func Renice(cmd *exec.Cmd, nice int) error {
	if own, err := niceValue(); err == nil && own >= nice {
		return nil
	}
	return syscall.Setpriority(syscall.PRIO_PGRP, cmd.Process.Pid, nice)
}

// niceValue returns this process's nice value.
func niceValue() (int, error) {
	prio, err := syscall.Getpriority(syscall.PRIO_PROCESS, 0)
	if runtime.GOOS == "linux" {
		prio = 20 - prio // Linux's system call returns 1 to 40.
	}
	return prio, err
}
