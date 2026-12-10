package wsconn

import (
	"bytes"
	"compress/flate"
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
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
	c.rx.Add(int64(n))
	return n, err
}

// TestWriteJSONCompressesFromThreshold counts the bytes each message takes on
// a connection that negotiated permessage-deflate, either side of the 256-byte
// threshold, and checks the payload is compact JSON without a newline.
func TestWriteJSONCompressesFromThreshold(t *testing.T) {
	// A JSON string is its contents plus two quotes.
	atThreshold := strings.Repeat("a", compressionMinBytes-2)
	belowThreshold := strings.Repeat("a", compressionMinBytes-3)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := (&websocket.Upgrader{EnableCompression: true}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		// Wait for a client request before each message so the client reads
		// one message's bytes at a time.
		for _, msg := range []string{atThreshold, belowThreshold, atThreshold} {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
			if err := WriteJSON(conn, msg); err != nil {
				return
			}
		}
	}))
	t.Cleanup(server.Close)

	var rx atomic.Int64
	dialer := websocket.Dialer{
		EnableCompression: true,
		NetDialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			c, err := (&net.Dialer{}).DialContext(ctx, network, addr)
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

	next := func(want string) (wire int64) {
		t.Helper()
		before := rx.Load()
		if err := client.WriteMessage(websocket.TextMessage, []byte("next")); err != nil {
			t.Fatalf("request message: %v", err)
		}
		_, payload, err := client.ReadMessage()
		if err != nil {
			t.Fatalf("read message: %v", err)
		}
		if got := string(payload); got != `"`+want+`"` {
			t.Fatalf("payload = %q, want compact JSON %q", got, `"`+want+`"`)
		}
		return rx.Load() - before
	}

	compressed := next(atThreshold)
	plain := next(belowThreshold)
	compressedAgain := next(atThreshold)

	if compressed >= compressionMinBytes {
		t.Fatalf("%d-byte message took %d wire bytes, want compressed", compressionMinBytes, compressed)
	}
	// An uncompressed server frame of 126 to 65535 bytes is the payload plus a
	// 4-byte header.
	if want := int64(compressionMinBytes - 1 + 4); plain != want {
		t.Fatalf("%d-byte message took %d wire bytes, want uncompressed %d", compressionMinBytes-1, plain, want)
	}
	if compressedAgain != compressed {
		t.Fatalf("message after an uncompressed one took %d wire bytes, want %d (compressed again)", compressedAgain, compressed)
	}
}
