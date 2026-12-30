package fspath

import (
	"os"
	"os/exec"
	"slices"
	"strings"
)

// openCLWaitEnv makes Intel's OpenCL runtime sleep in the kernel once it has
// waited 50 microseconds for the GPU. By default the runtime polls, on Arc as
// well as on integrated graphics (its hardware tables leave the kernel wait
// off for both). On integrated graphics that holds a CPU core at 100% while a
// tone map runs and finishes no frame sooner. These are the runtime's debug
// settings, which it reads only with NEOReadDebugKeys set. A runtime without
// them, and every other vendor's, ignores the variables.
var openCLWaitEnv = []string{
	"NEOReadDebugKeys=1",
	"OverrideEnableKmdNotify=1",
	"OverrideKmdNotifyDelayMicroseconds=50",
}

// sleepOnOpenCLWait adds openCLWaitEnv to an FFmpeg launch that opens an OpenCL
// device. An operator who already sets NEOReadDebugKeys keeps their own
// settings.
func sleepOnOpenCLWait(cmd *exec.Cmd) {
	if !slices.ContainsFunc(cmd.Args, func(arg string) bool { return strings.HasPrefix(arg, "opencl=") }) {
		return
	}
	env := cmd.Env
	if env == nil {
		env = os.Environ()
	}
	if slices.ContainsFunc(env, func(kv string) bool { return strings.HasPrefix(kv, "NEOReadDebugKeys=") }) {
		return
	}
	cmd.Env = append(slices.Clone(env), openCLWaitEnv...)
}
