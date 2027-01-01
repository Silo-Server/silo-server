// Package livetvtest lets a test of another package send requests through
// livetv.GuardedClient to its own local server, so that the guarded path
// (the address rule, the pinned connection, the redirect checks and the
// header stripping) is what the test exercises, not a plain client.
package livetvtest

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

// GuardedClient returns livetv.GuardedClient(policy, timeout) and lets
// guarded clients reach servers, and only them, for the rest of the test.
// Every other loopback port and every other refused address stays refused.
func GuardedClient(tb testing.TB, policy livetv.AddressPolicy, timeout time.Duration, servers ...*httptest.Server) *http.Client {
	tb.Helper()
	AllowServers(tb, servers...)
	return livetv.GuardedClient(policy, timeout)
}

// AllowServers lets guarded clients made elsewhere (by the code under test)
// reach servers for the rest of the test.
func AllowServers(tb testing.TB, servers ...*httptest.Server) {
	tb.Helper()
	for _, server := range servers {
		tb.Cleanup(livetv.AllowTestServer(server.Listener.Addr()))
	}
}
