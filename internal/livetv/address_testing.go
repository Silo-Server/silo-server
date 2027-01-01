package livetv

import (
	"net"
	"net/netip"
	"sync"
	"testing"
)

// testServers are the loopback addresses, with their ports, that a test
// named with AllowTestServer. Always empty outside a test binary.
var testServers sync.Map // "ip:port" -> struct{}

// AllowTestServer lets every GuardedClient reach one loopback address and
// port, the listener of a test's own server, until the function it returns
// is called. Everything else about the rule stays as it is: another port of
// the loopback address, and every other refused address, is still refused,
// so a test that goes through it tests the guarded path.
//
// It is for tests only and panics anywhere else: testing.Testing reports
// whether the program is a test binary, which a server build never is. Use
// livetvtest.GuardedClient, which calls this and undoes it when the test
// ends; TestOnlyTestsAllowATestServer fails when anything but that package
// and this one's tests names this function.
func AllowTestServer(listener net.Addr) (remove func()) {
	if !testing.Testing() {
		panic("livetv: AllowTestServer called outside a test")
	}
	addr, err := netip.ParseAddrPort(listener.String())
	if err != nil || !addr.Addr().Unmap().IsLoopback() {
		panic("livetv: AllowTestServer takes the loopback address of a test server")
	}
	key := netip.AddrPortFrom(addr.Addr().Unmap(), addr.Port()).String()
	testServers.Store(key, struct{}{})
	return func() { testServers.Delete(key) }
}

// testServerAllowed reports whether addr and port are a test's own server.
func testServerAllowed(addr netip.Addr, port string) bool {
	if !testing.Testing() || !addr.Unmap().IsLoopback() {
		return false
	}
	_, ok := testServers.Load(net.JoinHostPort(addr.Unmap().String(), port))
	return ok
}
