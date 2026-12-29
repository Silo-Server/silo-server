package tunerfixture

import (
	"context"
	"encoding/binary"
	"net"
	"testing"
	"time"
)

// TestDiscoveryAnswers sends the request the server broadcasts (every
// tuner, any id) and one for another device, and reads the answer: the
// device's type, id and tuner count, to the wildcard request only.
func TestDiscoveryAnswers(t *testing.T) {
	conn, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan error, 1)
	// No logger: the default one is used.
	go func() { served <- ServeDiscovery(ctx, conn, "1F1C0001", 3, nil) }()
	defer func() {
		cancel()
		if err := <-served; err != nil {
			t.Error(err)
		}
	}()

	client, err := net.DialUDP("udp4", nil, conn.LocalAddr().(*net.UDPAddr))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = client.Close() }()
	request := func(id uint32) []byte {
		payload := []byte{tagDeviceType, 4, 0, 0, 0, 0, tagDeviceID, 4, 0, 0, 0, 0}
		binary.BigEndian.PutUint32(payload[2:6], wildcard)
		binary.BigEndian.PutUint32(payload[8:12], id)
		return frame(packetDiscoverRequest, payload)
	}
	_, _ = client.Write(request(0x12345678))
	_, _ = client.Write(request(wildcard))
	_ = client.SetReadDeadline(time.Now().Add(5 * time.Second))
	buf := make([]byte, 512)
	n, err := client.Read(buf)
	if err != nil {
		t.Fatal(err)
	}
	reply, ok := tags(buf[:n], packetDiscoverReply)
	if !ok || binary.BigEndian.Uint32(reply[tagDeviceType]) != deviceTypeTuner ||
		binary.BigEndian.Uint32(reply[tagDeviceID]) != 0x1F1C0001 || reply[tagTunerCount][0] != 3 {
		t.Fatalf("answer: %x", buf[:n])
	}
	// The request for another device got no answer.
	_ = client.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
	if _, err := client.Read(buf); err == nil {
		t.Error("answered a request for another device")
	}
}
