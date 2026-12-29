//go:build !linux

package nodemetrics

import "os/exec"

func runNVIDIAChild(cmd *exec.Cmd) error {
	return cmd.Run()
}
