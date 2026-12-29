//go:build linux

package tcpcongestion

import (
	"io"
	"net"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/netadmin"
)

func TestListenKeepsServingWhenKernelRefuses(t *testing.T) {
	if netadmin.Current().Helper == netadmin.HelperRunning {
		t.Skip("requires no NET_ADMIN helper to exercise an unprivileged kernel refusal")
	}
	ln, result, err := listen(t.Context(), "tcp", "127.0.0.1:0", "api", "silo_none", Options{Congestion: true, Limits: Limits{State: "ok"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { closeForTest(t, ln) })
	if result.State != "fallback" {
		t.Errorf("State = %q, want fallback", result.State)
	}
	if result.Reason != "module_not_loaded" && result.Reason != "module_missing" {
		t.Errorf("Reason = %q, want module_not_loaded or module_missing", result.Reason)
	}
	dialAndAccept(t, ln)
}

func dialAndAccept(t *testing.T, ln net.Listener) *net.TCPConn {
	t.Helper()
	dialer := net.Dialer{Timeout: 5 * time.Second}
	client, err := dialer.DialContext(t.Context(), "tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { closeForTest(t, client) })
	// Bound Accept even if a listener wrapper stops forwarding connections.
	timer := time.AfterFunc(5*time.Second, func() { closeForTest(t, ln) })
	defer timer.Stop()
	accepted, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { closeForTest(t, accepted) })
	conn, ok := accepted.(*net.TCPConn)
	if !ok {
		t.Fatalf("accepted connection has type %T, want *net.TCPConn", accepted)
	}
	return conn
}

func closeForTest(t *testing.T, closer io.Closer) {
	t.Helper()
	if err := closer.Close(); err != nil {
		t.Errorf("close %T: %v", closer, err)
	}
}
