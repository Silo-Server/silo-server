package tunerfixture

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/crc32"
	"log/slog"
	"net"
)

// DiscoveryPort is the UDP port tuners answer discovery on.
const DiscoveryPort = 65001

// The discovery protocol's packet types and tags.
const (
	packetDiscoverRequest = 0x0002
	packetDiscoverReply   = 0x0003
	tagDeviceType         = 0x01
	tagDeviceID           = 0x02
	tagTunerCount         = 0x10
	deviceTypeTuner       = 0x00000001
	wildcard              = 0xFFFFFFFF
)

// frame adds a packet's type, length and checksum.
func frame(kind uint16, payload []byte) []byte {
	pkt := make([]byte, 4, 4+len(payload)+4)
	binary.BigEndian.PutUint16(pkt[0:2], kind)
	binary.BigEndian.PutUint16(pkt[2:4], uint16(len(payload))) //nolint:gosec // G115: payloads here are a few bytes
	pkt = append(pkt, payload...)
	return binary.LittleEndian.AppendUint32(pkt, crc32.ChecksumIEEE(pkt))
}

// tags reads a packet of the given type: its frame, checksum and tags.
func tags(pkt []byte, kind uint16) (map[byte][]byte, bool) {
	if len(pkt) < 8 || binary.BigEndian.Uint16(pkt[0:2]) != kind {
		return nil, false
	}
	n := int(binary.BigEndian.Uint16(pkt[2:4]))
	if 4+n+4 != len(pkt) || crc32.ChecksumIEEE(pkt[:4+n]) != binary.LittleEndian.Uint32(pkt[4+n:]) {
		return nil, false
	}
	out := map[byte][]byte{}
	for rest := pkt[4 : 4+n]; len(rest) > 0; {
		if len(rest) < 2 || int(rest[1]) > len(rest)-2 || rest[1]&0x80 != 0 {
			return nil, false
		}
		out[rest[0]] = rest[2 : 2+int(rest[1])]
		rest = rest[2+int(rest[1]):]
	}
	return out, true
}

// discoveryReply answers a request when it asks for a tuner, or for any
// device, with this id or any.
func discoveryReply(req []byte, deviceID uint32, tuners int) ([]byte, bool) {
	t, ok := tags(req, packetDiscoverRequest)
	if !ok {
		return nil, false
	}
	if v, ok := t[tagDeviceType]; ok && (len(v) != 4 || binary.BigEndian.Uint32(v) != deviceTypeTuner && binary.BigEndian.Uint32(v) != wildcard) {
		return nil, false
	}
	if v, ok := t[tagDeviceID]; ok && (len(v) != 4 || binary.BigEndian.Uint32(v) != deviceID && binary.BigEndian.Uint32(v) != wildcard) {
		return nil, false
	}
	payload := []byte{tagDeviceType, 4, 0, 0, 0, 0, tagDeviceID, 4, 0, 0, 0, 0, tagTunerCount, 1, byte(min(max(tuners, 0), 255))}
	binary.BigEndian.PutUint32(payload[2:6], deviceTypeTuner)
	binary.BigEndian.PutUint32(payload[8:12], deviceID)
	return frame(packetDiscoverReply, payload), true
}

// ServeDiscovery answers discovery requests on conn until ctx ends; a nil
// log is the default logger. The
// server reads the discovery document from port 80 of the address the
// answer came from, so a fixture found this way serves HTTP on port 80.
func ServeDiscovery(ctx context.Context, conn net.PacketConn, deviceID string, tuners int, log *slog.Logger) error {
	raw, err := hex.DecodeString(deviceID)
	if err != nil || len(raw) != 4 {
		return fmt.Errorf("device id %q: want eight hexadecimal digits", deviceID)
	}
	id := binary.BigEndian.Uint32(raw)
	if log == nil {
		log = slog.Default()
	}
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	buf := make([]byte, 2048)
	for {
		n, from, err := conn.ReadFrom(buf)
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return nil
			}
			return err
		}
		reply, ok := discoveryReply(buf[:n], id, tuners)
		if !ok {
			continue
		}
		if _, err := conn.WriteTo(reply, from); err != nil {
			log.WarnContext(ctx, "discovery answer not sent", "err", err)
			continue
		}
		log.InfoContext(ctx, "answered a discovery request", "from", from.String())
	}
}
