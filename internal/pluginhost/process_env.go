package pluginhost

import (
	"context"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
)

// processEnvNames are the server environment variables a plugin process
// receives. Everything else, including DATABASE_URL, SECRET_KEY and
// REDIS_URL, stays with the server; a plugin takes its settings from its
// config. The list covers locating executables, temp and home directories,
// time zone and locale, CA certificates, and the outbound proxy.
var processEnvNames = map[string]bool{
	"PATH":          true,
	"HOME":          true,
	"TMPDIR":        true,
	"TZ":            true,
	"LANG":          true,
	"SSL_CERT_FILE": true,
	"SSL_CERT_DIR":  true,
	"HTTP_PROXY":    true,
	"HTTPS_PROXY":   true,
	"NO_PROXY":      true,
	"http_proxy":    true,
	"https_proxy":   true,
	"no_proxy":      true,
}

// pluginMaxProcs caps how many CPUs a plugin's Go runtime schedules on. The
// server's GOMAXPROCS never reaches the child, so without a cap a plugin on a
// host whose CPU quota is unlimited sizes itself to every host CPU: on a
// 224-CPU host each idle plugin ran 68 to 158 threads. Most plugin work waits
// on the network or in syscalls, which the cap does not limit; four leaves room
// for plugins that also compute. A CPU-heavy plugin can opt out with
// runtime.SetDefaultGOMAXPROCS, as the plugin SDK documents.
const pluginMaxProcs = 4

// ProcessEnv returns the environment for a plugin process: the allowlisted
// subset of the server's own. Callers starting a plugin binary set it as the
// command's Env, so the child never sees the rest.
func ProcessEnv() []string {
	// Never nil: a nil exec.Cmd.Env inherits the whole environment.
	env := []string{}
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		if processEnvNames[name] || strings.HasPrefix(name, "LC_") {
			env = append(env, kv)
		}
	}
	return env
}

// withPluginMaxProcs adds a GOMAXPROCS of pluginMaxProcs, or the server's own
// value when that is lower, to a plugin process environment. A network access
// provider does not get it: proxied client traffic, streams included, runs
// through its process.
func withPluginMaxProcs(env []string) []string {
	procs := min(pluginMaxProcs, runtime.GOMAXPROCS(0))
	return append(env, "GOMAXPROCS="+strconv.Itoa(procs))
}

// ManifestOutput runs the short-lived manifest probe with the same
// environment and parent lifetime as a hosted plugin.
func ManifestOutput(ctx context.Context, binary string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, binary, "manifest")
	cmd.Env = ProcessEnv()
	unpin := pinPluginThread(cmd)
	defer unpin()
	return cmd.Output()
}
