package wsconn

import (
	"bytes"
	"compress/flate"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// With permessage-deflate negotiated, a compressed message round-trips, and
// a message small enough on the wire to pass gorilla's read limit but larger
// once inflated is refused with a 1009 close instead of being buffered.
func TestReadMessageBoundsInflatedSize(t *testing.T) {
	const limit = 16 << 10
	bomb := make([]byte, 1<<20)
	var wire bytes.Buffer
	fw, _ := flate.NewWriter(&wire, 1) // gorilla's default compression level
	_, _ = fw.Write(bomb)
	_ = fw.Flush()
	if wire.Len() >= limit {
		t.Fatalf("test message compresses to %d bytes, not under the %d-byte wire limit", wire.Len(), limit)
	}

	serverErr := make(chan error, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := (&websocket.Upgrader{EnableCompression: true}).Upgrade(w, r, nil)
		if err != nil {
			serverErr <- err
			return
		}
		defer func() { _ = conn.Close() }()
		conn.SetReadLimit(limit)
		for {
			messageType, data, err := ReadMessage(conn, limit)
			if err != nil {
				serverErr <- err
				return
			}
			if err := conn.WriteMessage(messageType, data); err != nil {
				serverErr <- err
				return
			}
		}
	}))
	t.Cleanup(server.Close)

	client, resp, err := (&websocket.Dialer{EnableCompression: true}).Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	_ = resp.Body.Close()
	if ext := resp.Header.Get("Sec-WebSocket-Extensions"); !strings.Contains(ext, "permessage-deflate") {
		t.Fatalf("permessage-deflate not negotiated: %q", ext)
	}
	// A safety net for a broken server, not a wait: every read below is
	// answered at once.
	_ = client.SetReadDeadline(time.Now().Add(10 * time.Second))

	report := bytes.Repeat([]byte(`{"type":"state_report","position_ms":125000},`), 200)
	if err := client.WriteMessage(websocket.TextMessage, report); err != nil {
		t.Fatalf("write: %v", err)
	}
	if _, echo, err := client.ReadMessage(); err != nil || !bytes.Equal(echo, report) {
		t.Fatalf("compressed round trip: %d bytes, %v", len(echo), err)
	}

	if err := client.WriteMessage(websocket.BinaryMessage, bomb); err != nil {
		t.Fatalf("write: %v", err)
	}
	_, _, err = client.ReadMessage()
	if closeErr := (*websocket.CloseError)(nil); !errors.As(err, &closeErr) || closeErr.Code != websocket.CloseMessageTooBig {
		t.Fatalf("inflated message: client read %v, want a 1009 close", err)
	}
	if err := <-serverErr; !errors.Is(err, websocket.ErrReadLimit) {
		t.Fatalf("server read error = %v, want websocket.ErrReadLimit", err)
	}
}

type countingConn struct {
	net.Conn
	rx *atomic.Int64
}

func (c *countingConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n > 0 {
		c.rx.Add(int64(n))
	}
	return n, err
}

func measureWriteJSONFrames(t *testing.T, useOptimized bool, snapshot, heartbeat any) (snapWire, hbWire int64) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := (&websocket.Upgrader{EnableCompression: true}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		write := func(v any) error {
			if useOptimized {
				return WriteJSON(conn, v)
			}
			return conn.WriteJSON(v)
		}
		if useOptimized {
			ConfigureCompression(conn)
		}
		// Wait for a client trigger before each frame so the client's
		// buffered reader never coalesces adjacent frames into one Read.
		for _, msg := range []any{snapshot, heartbeat, snapshot} {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
			if err := write(msg); err != nil {
				return
			}
		}
	}))
	t.Cleanup(server.Close)

	var rx atomic.Int64
	dialer := websocket.Dialer{
		EnableCompression: true,
		NetDialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			c, err := (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, network, addr)
			if err != nil {
				return nil, err
			}
			return &countingConn{Conn: c, rx: &rx}, nil
		},
	}
	client, resp, err := dialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	_ = resp.Body.Close()
	_ = client.SetReadDeadline(time.Now().Add(5 * time.Second))

	requestFrame := func() ([]byte, int64) {
		t.Helper()
		rx0 := rx.Load()
		if err := client.WriteMessage(websocket.TextMessage, []byte("next")); err != nil {
			t.Fatalf("write trigger: %v", err)
		}
		_, payload, err := client.ReadMessage()
		if err != nil {
			t.Fatalf("read frame: %v", err)
		}
		return payload, rx.Load() - rx0
	}

	rawSnap, snapWire := requestFrame()
	rawHB, hbWire := requestFrame()
	rawSnap2, snap2Wire := requestFrame()

	var gotHB map[string]any
	if err := json.Unmarshal(rawHB, &gotHB); err != nil || gotHB["type"] != "sync_tick" {
		t.Fatalf("decoded heartbeat = %v (%v), want sync_tick", gotHB, err)
	}
	if !bytes.Equal(bytes.TrimSpace(rawSnap), bytes.TrimSpace(rawSnap2)) {
		t.Fatal("second snapshot payload differed from first")
	}
	if useOptimized {
		// Tiny heartbeat (< CompressionMinBytes) must be sent uncompressed:
		// exact payload length + 2-byte unmasked server WS frame header.
		if wantHB := int64(len(rawHB) + 2); hbWire != wantHB {
			t.Fatalf("small frame wire bytes = %d, want uncompressed %d (raw=%d)", hbWire, wantHB, len(rawHB))
		}
		// Compression must re-enable after a small frame.
		if snap2Wire != snapWire {
			t.Fatalf("second snapshot wire bytes = %d, want %d (compression must re-enable)", snap2Wire, snapWire)
		}
	}
	return snapWire, hbWire
}

func TestWriteJSONSkipsSmallFramesAndUsesDefaultCompression(t *testing.T) {
	type snapItem struct {
		ID         string `json:"id"`
		Title      string `json:"title"`
		State      string `json:"state"`
		PositionMs int64  `json:"position_ms"`
		DeviceName string `json:"device_name"`
	}
	items := make([]snapItem, 120)
	for i := range items {
		items[i] = snapItem{
			ID:         "sess-" + strconv.Itoa(1000+i),
			Title:      "Watch Session Title " + strconv.Itoa(i+1),
			State:      "playing",
			PositionMs: int64(i * 15000),
			DeviceName: "Apple TV 4K Living Room",
		}
	}
	snapshot := map[string]any{"type": "snapshot", "sessions": items}
	heartbeat := map[string]any{"type": "sync_tick", "seq": 1, "position_ms": 1845000, "state": "playing"}

	baseSnap, baseHB := measureWriteJSONFrames(t, false, snapshot, heartbeat)
	optSnap, optHB := measureWriteJSONFrames(t, true, snapshot, heartbeat)
	if optSnap >= baseSnap {
		t.Fatalf("level-6 snapshot wire bytes = %d, want < level-1 baseline %d", optSnap, baseSnap)
	}
	if optHB >= baseHB {
		t.Fatalf("uncompressed small frame wire bytes = %d, want < deflated baseline %d", optHB, baseHB)
	}
}
