package directconn

import (
	"cmp"
	"context"
	"net/netip"
	"slices"
	"time"
)

// Peer is one enrolled device that has a direct path to the API host now.
type Peer struct {
	UserID   int
	DeviceID string
	// Endpoint is the device's observed UDP address.
	Endpoint netip.AddrPort
	// LocalPort is the API engine's UDP port.
	LocalPort uint16
	// Since is when the device's path last became direct.
	Since time.Time
}

// Peers lists the devices whose path to the running engine is direct, ordered by
// user and device, and reports whether this process runs the engine with its
// coordination service attached. The collection is bounded by the peer cache.
// While the engine is off or no coordination service is attached it returns no
// devices and false. A process without them has no devices to list, whatever
// other processes hold, so its empty list says nothing about the others.
//
// The list is built from one engine: each path read re-reads the engine, so a
// list built while the engine stopped or was replaced may not be that engine's
// view, and Peers then returns no devices and false. A true result with no
// devices means no device has a direct path to that engine now; right after the
// engine starts, devices appear as they reconnect.
func (s *Service) Peers(context.Context) ([]Peer, bool) {
	l := s.lifecycle
	l.mu.Lock()
	e, c := l.current, l.coord
	l.mu.Unlock()
	if e == nil || c == nil {
		return nil, false
	}
	var peers []Peer
	for _, entry := range c.directory.Devices() {
		userID, ok := accountNumber(entry.Ref)
		if !ok {
			continue
		}
		record, direct := s.devicePath(entry.NodeKey)
		if !direct || !record.endpoint.IsValid() {
			continue
		}
		peers = append(peers, Peer{UserID: userID, DeviceID: string(entry.Ref.Device), Endpoint: record.endpoint, LocalPort: e.LocalPort(), Since: record.since})
	}
	l.mu.Lock()
	same := l.current == e && l.coord == c
	l.mu.Unlock()
	if !same {
		return nil, false
	}
	slices.SortFunc(peers, func(a, b Peer) int {
		return cmp.Or(cmp.Compare(a.UserID, b.UserID), cmp.Compare(a.DeviceID, b.DeviceID))
	})
	return peers, true
}
