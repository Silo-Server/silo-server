package netguard

import (
	"context"
	"net"
	"sync"
)

// Keep reservations for the process lifetime. A previous Redis master can
// still be serving connections after Sentinel promotes another one.
var localPorts sync.Map // uint16 -> struct{}

func ReserveLocalPort(port uint16) {
	localPorts.LoadOrStore(port, struct{}{})
}

// ReserveLocalAddress accepts a TCP listener or backing service's host:port.
// A listener configured with port zero registers its actual address at bind.
func ReserveLocalAddress(ctx context.Context, address string) {
	_, port, err := net.SplitHostPort(address)
	if err != nil {
		return
	}
	if n, err := net.DefaultResolver.LookupPort(ctx, "tcp", port); err == nil && n > 0 && n <= 65535 {
		ReserveLocalPort(uint16(n))
	}
}

func LocalPortReserved(port uint16) bool {
	_, reserved := localPorts.Load(port)
	return reserved
}
