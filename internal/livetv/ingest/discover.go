package ingest

import (
	"context"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"net"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

// Discovery finds tuners on the server's own network: it broadcasts the
// tuner discovery request on UDP port 65001 and asks every device that
// answers for its discovery document. A device's address is the one its
// answer came from, never one the answer names, and a device is held to it
// from then on (Tuner), so an answer cannot point the server at another
// host.
type Discovery struct {
	// Tuner reads each device's discovery document.
	Tuner *Tuner
	// Wait is how long answers are collected.
	Wait time.Duration

	// targets lists where the request is sent; tests replace it.
	targets func() []*net.UDPAddr
	// httpPort is the port the devices serve their documents on; tests
	// replace it.
	httpPort int
	// deviceTimeout bounds reading one device's document.
	deviceTimeout time.Duration
}

var _ livetv.Discoverer = (*Discovery)(nil)

// discoveryPort is the tuners' discovery port.
const discoveryPort = 65001

// The discovery protocol's packet types and tags.
const (
	packetDiscoverRequest = 0x0002
	packetDiscoverReply   = 0x0003
	tagDeviceType         = 0x01
	tagDeviceID           = 0x02
	tagTunerCount         = 0x10
	deviceTypeTuner       = 0x00000001
	deviceTypeWildcard    = 0xFFFFFFFF
	deviceIDWildcard      = 0xFFFFFFFF
	maxDiscoveryReplies   = 64
)

func NewDiscovery(tuner *Tuner) *Discovery {
	return &Discovery{Tuner: tuner, Wait: 2 * time.Second, targets: broadcastTargets, httpPort: 80, deviceTimeout: 5 * time.Second}
}

// broadcastTargets is the limited broadcast address and the broadcast
// address of every IPv4 network of the server's interfaces.
func broadcastTargets() []*net.UDPAddr {
	out := []*net.UDPAddr{{IP: net.IPv4bcast, Port: discoveryPort}}
	ifaces, err := net.Interfaces()
	if err != nil {
		return out
	}
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagBroadcast == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, _ := iface.Addrs()
		for _, a := range addrs {
			prefix, err := netip.ParsePrefix(a.String())
			if err != nil || !prefix.Addr().Unmap().Is4() || prefix.Bits() < 1 || prefix.Bits() > 30 {
				continue
			}
			ip := prefix.Addr().Unmap().As4()
			host := uint32(1)<<(32-uint(prefix.Bits())) - 1
			bcast := binary.BigEndian.Uint32(ip[:]) | host
			out = append(out, &net.UDPAddr{IP: binary.BigEndian.AppendUint32(nil, bcast), Port: discoveryPort})
		}
	}
	return out
}

// discoverRequest is the request for every tuner, of any id.
func discoverRequest() []byte {
	payload := []byte{tagDeviceType, 4, 0, 0, 0, 0, tagDeviceID, 4, 0, 0, 0, 0}
	binary.BigEndian.PutUint32(payload[2:6], deviceTypeWildcard)
	binary.BigEndian.PutUint32(payload[8:12], deviceIDWildcard)
	return framePacket(packetDiscoverRequest, payload)
}

// framePacket adds the type, the length and the checksum.
func framePacket(kind uint16, payload []byte) []byte {
	pkt := make([]byte, 4, 4+len(payload)+4)
	binary.BigEndian.PutUint16(pkt[0:2], kind)
	binary.BigEndian.PutUint16(pkt[2:4], uint16(len(payload))) //nolint:gosec // G115: payloads here are a few bytes
	pkt = append(pkt, payload...)
	return binary.LittleEndian.AppendUint32(pkt, crc32.ChecksumIEEE(pkt))
}

// discoveryReply is what a device's answer says of itself.
type discoveryReply struct {
	deviceType uint32
	deviceID   string
	tuners     int
}

// parseDiscoveryReply checks an answer's frame and checksum and reads its
// tags. Tags it does not know, among them every address the answer names,
// are skipped.
func parseDiscoveryReply(pkt []byte) (discoveryReply, bool) {
	if len(pkt) < 8 || binary.BigEndian.Uint16(pkt[0:2]) != packetDiscoverReply {
		return discoveryReply{}, false
	}
	n := int(binary.BigEndian.Uint16(pkt[2:4]))
	if 4+n+4 != len(pkt) || crc32.ChecksumIEEE(pkt[:4+n]) != binary.LittleEndian.Uint32(pkt[4+n:]) {
		return discoveryReply{}, false
	}
	var r discoveryReply
	rest := pkt[4 : 4+n]
	for len(rest) > 0 {
		if len(rest) < 2 {
			return discoveryReply{}, false
		}
		tag, length := rest[0], int(rest[1])
		rest = rest[2:]
		if length&0x80 != 0 {
			if len(rest) == 0 {
				return discoveryReply{}, false
			}
			length = length&0x7F | int(rest[0])<<7
			rest = rest[1:]
		}
		if length > len(rest) {
			return discoveryReply{}, false
		}
		value := rest[:length]
		rest = rest[length:]
		switch {
		case tag == tagDeviceType && length == 4:
			r.deviceType = binary.BigEndian.Uint32(value)
		case tag == tagDeviceID && length == 4:
			r.deviceID = fmt.Sprintf("%08X", binary.BigEndian.Uint32(value))
		case tag == tagTunerCount && length == 1:
			r.tuners = int(value[0])
		}
	}
	return r, r.deviceType == deviceTypeTuner && r.deviceID != ""
}

// Discover broadcasts the request, collects answers for Wait, and reads the
// discovery document of every device that answered, from the address the
// answer came from.
func (d *Discovery) Discover(ctx context.Context) ([]livetv.DiscoveredTuner, error) {
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{})
	if err != nil {
		return nil, livetv.ErrUpstreamUnavailable
	}
	defer func() { _ = conn.Close() }()
	request := discoverRequest()
	for _, target := range d.targets() {
		_, _ = conn.WriteToUDP(request, target)
	}
	deadline := time.Now().Add(d.Wait)
	if dl, ok := ctx.Deadline(); ok && dl.Before(deadline) {
		deadline = dl
	}
	_ = conn.SetReadDeadline(deadline)
	stop := context.AfterFunc(ctx, func() { _ = conn.SetReadDeadline(time.Now()) })
	defer stop()

	answers := map[netip.Addr]discoveryReply{}
	buf := make([]byte, 2048)
	for len(answers) < maxDiscoveryReplies {
		n, from, err := conn.ReadFromUDPAddrPort(buf)
		if err != nil {
			break
		}
		if reply, ok := parseDiscoveryReply(buf[:n]); ok {
			answers[from.Addr().Unmap()] = reply
		}
	}
	// Each device's document is read with a bound of its own, a few at a
	// time, so a device that answers and then never serves costs seconds.
	var (
		mu    sync.Mutex
		wg    sync.WaitGroup
		found = make([]livetv.DiscoveredTuner, 0, len(answers))
		slots = make(chan struct{}, discoveryReaders)
	)
	for addr, reply := range answers {
		wg.Go(func() {
			slots <- struct{}{}
			defer func() { <-slots }()
			if tuner, ok := d.readDevice(ctx, addr, reply); ok {
				mu.Lock()
				found = append(found, tuner)
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	slices.SortFunc(found, func(a, b livetv.DiscoveredTuner) int {
		switch {
		case a.DeviceID < b.DeviceID:
			return -1
		case a.DeviceID > b.DeviceID:
			return 1
		}
		return 0
	})
	return found, nil
}

// discoveryReaders is how many devices' documents discovery reads at once.
const discoveryReaders = 8

// readDevice reads the discovery document of a device that answered from
// addr, within deviceTimeout. A device that serves none is not a tuner the
// server can use.
func (d *Discovery) readDevice(ctx context.Context, addr netip.Addr, reply discoveryReply) (livetv.DiscoveredTuner, bool) {
	ctx, cancel := context.WithTimeout(ctx, d.deviceTimeout)
	defer cancel()
	base := &url.URL{Scheme: "http", Host: net.JoinHostPort(addr.String(), strconv.Itoa(d.httpPort))}
	tuner := livetv.DiscoveredTuner{DeviceID: reply.deviceID, TunerCount: reply.tuners, BaseURL: livetv.NewSecret(base.String())}
	// A broadcast response is not an administrator-configured endpoint.
	c := makeClients(livetv.AddressPolicy{AllowPrivate: true, DeviceHost: base.Hostname()}, d.deviceTimeout)
	defer c.closeIdle()
	device, err := d.Tuner.discover(ctx, c.document, base)
	if err != nil {
		return livetv.DiscoveredTuner{}, false
	}
	if device.DeviceID != "" {
		tuner.DeviceID = device.DeviceID
	}
	tuner.Model = device.ModelNumber
	if device.TunerCount > 0 {
		tuner.TunerCount = device.TunerCount
	}
	return tuner, true
}
