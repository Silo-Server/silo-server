package pluginhost

import (
	"os/exec"
	"runtime"
	"syscall"

	"github.com/hashicorp/go-plugin"
)

// Linux sends Pdeathsig when the thread that started the child exits.
// Keep that thread alive until the caller has reaped the child.
func pinPluginThread(cmd *exec.Cmd) func() {
	runtime.LockOSThread()
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	return runtime.UnlockOSThread
}

// A slow handshake must not block other installations, so each running
// plugin gets its own thread.
func startPlugin(cmd *exec.Cmd, client *plugin.Client) (plugin.ClientProtocol, func(), error) {
	ready, done := make(chan struct{}), make(chan struct{})
	var protocol plugin.ClientProtocol
	var err error
	go func() {
		unpin := pinPluginThread(cmd)
		defer unpin()
		protocol, err = client.Client()
		close(ready)
		<-done
	}()
	<-ready
	stop := func() {
		client.Kill()
		close(done)
	}
	return protocol, stop, err
}
