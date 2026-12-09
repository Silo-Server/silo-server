package handlers

import (
	"net"
	"testing"
)

// closedLoopbackURL returns a loopback URL with nothing listening on it.
func closedLoopbackURL(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := listener.Addr().String()
	_ = listener.Close()
	return "http://" + addr + "/poster.jpg"
}
