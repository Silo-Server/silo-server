//go:build !linux

package pluginhost

import (
	"os/exec"

	"github.com/hashicorp/go-plugin"
)

func pinPluginThread(_ *exec.Cmd) func() { return func() {} }

func startPlugin(_ *exec.Cmd, client *plugin.Client) (plugin.ClientProtocol, func(), error) {
	protocol, err := client.Client()
	return protocol, client.Kill, err
}
