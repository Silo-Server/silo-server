package nodemetrics

import (
	"os/exec"
	"runtime"
	"syscall"
)

// Linux ties the parent-death signal to the launching thread. Keep that
// thread alive until Wait reaps the child, just as pluginhost does.
func runNVIDIAChild(cmd *exec.Cmd) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	return cmd.Run()
}
