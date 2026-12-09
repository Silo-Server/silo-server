package abssocket

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/Silo-Server/silo-server/internal/audiobooks/abs"
	"github.com/Silo-Server/silo-server/internal/events"
)

// fakeBackend signs in the principals it knows by token and builds payloads
// that name their recipient, so a test can tell whose payload a socket got.
type fakeBackend struct {
	mu         sync.Mutex
	principals map[string]abs.SocketPrincipal
}

func (b *fakeBackend) AuthenticateSocket(_ context.Context, token string) (abs.SocketPrincipal, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if p, ok := b.principals[token]; ok {
		return p, nil
	}
	return abs.SocketPrincipal{}, &abs.SocketAuthError{Message: "Invalid token"}
}

// RecheckSocket returns the principal of the same profile as the backend
// knows it now, and refuses one it no longer knows.
func (b *fakeBackend) RecheckSocket(_ context.Context, p abs.SocketPrincipal) (abs.SocketPrincipal, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, q := range b.principals {
		if q.UserID == p.UserID && q.ProfileID == p.ProfileID {
			return q, nil
		}
	}
	return abs.SocketPrincipal{}, &abs.SocketAuthError{Message: "Invalid token"}
}

func (b *fakeBackend) SocketPayload(_ context.Context, p abs.SocketPrincipal, m abs.SocketMessage) (any, bool) {
	return map[string]any{"event": m.Event, "for": p.Username, "contentIds": m.ContentIDs}, true
}

func principal(userID, profileID, name string, admin bool) abs.SocketPrincipal {
	userType := "user"
	if admin {
		userType = "admin"
	}
	return abs.SocketPrincipal{
		UserID: userID, ProfileID: profileID, Username: name, Admin: admin, Libraries: []string{"3"},
		Public: abs.SocketPublicUser{ID: userID, Username: name, Type: userType},
	}
}

func newBackend() *fakeBackend {
	return &fakeBackend{principals: map[string]abs.SocketPrincipal{
		"parent-token": principal("7", "parent", "Parent", false),
		"kid-token":    principal("7", "kid", "Kid", false),
		"admin-token":  principal("1", "owner", "Owner", true),
	}}
}

// serve mounts srv on a test HTTP server and closes both when the test ends.
func serve(t *testing.T, srv *Server) string {
	t.Helper()
	mux := http.NewServeMux()
	mux.Handle("/socket.io/", srv.Handler())
	ts := httptest.NewServer(mux)
	// Cleanups run last first: the socket server ends its long polls before
	// the HTTP server waits for them.
	t.Cleanup(ts.Close)
	t.Cleanup(srv.Close)
	return ts.URL
}

// ---------------------------------------------------------------------------
// Engine.IO v4 long-polling client, as the probe and the official app's
// socket.io-client speak it.
// ---------------------------------------------------------------------------

type sockEvent struct {
	name string
	args []json.RawMessage
}

type testSocket struct {
	t      *testing.T
	url    string
	events chan sockEvent
	// closed is closed once the server ends the socket's transport.
	closed chan struct{}
}

// openSession runs the Engine.IO handshake and returns the polling URL of the
// new session.
func openSession(t *testing.T, base string) string {
	t.Helper()
	body := httpDo(t, http.MethodGet, base+"/socket.io/?EIO=4&transport=polling", "")
	var open struct {
		SID string `json:"sid"`
	}
	if !strings.HasPrefix(body, "0") || json.Unmarshal([]byte(body[1:]), &open) != nil {
		t.Fatalf("engine.io handshake = %q", body)
	}
	return base + "/socket.io/?EIO=4&transport=polling&sid=" + open.SID
}

func dial(t *testing.T, base string) *testSocket {
	t.Helper()
	s := &testSocket{t: t, url: openSession(t, base), events: make(chan sockEvent, 64), closed: make(chan struct{})}
	httpDo(t, http.MethodPost, s.url, "40")
	if ack := httpDo(t, http.MethodGet, s.url, ""); !strings.HasPrefix(ack, "40") {
		t.Fatalf("namespace connect = %q", ack)
	}
	go s.poll()
	return s
}

func httpDo(t *testing.T, method, url, body string) string {
	t.Helper()
	req, err := http.NewRequest(method, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "text/plain;charset=UTF-8")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	defer func() { _ = resp.Body.Close() }()
	out, _ := io.ReadAll(resp.Body)
	return string(out)
}

func (s *testSocket) poll() {
	defer close(s.closed)
	for {
		resp, err := http.Get(s.url)
		if err != nil {
			return
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return
		}
		for _, packet := range strings.Split(string(body), "\x1e") {
			switch {
			case packet == "1":
				return
			case packet == "2":
				go s.pong()
			case packet == "41":
				// The server ended the namespace but left the transport open: the
				// client closes it. Recorded in order with the events.
				s.events <- sockEvent{name: "41"}
			case strings.HasPrefix(packet, "42"):
				var arr []json.RawMessage
				if json.Unmarshal([]byte(packet[2:]), &arr) != nil || len(arr) == 0 {
					continue
				}
				var name string
				_ = json.Unmarshal(arr[0], &name)
				s.events <- sockEvent{name: name, args: arr[1:]}
			}
		}
	}
}

// pong answers the server's engine.io ping.
func (s *testSocket) pong() {
	resp, err := http.Post(s.url, "text/plain", strings.NewReader("3"))
	if err == nil {
		_ = resp.Body.Close()
	}
}

func toProfile(userID, profileID string) abs.SocketAudience {
	return abs.SocketAudience{Kind: abs.SocketToPrincipal, UserID: userID, ProfileID: profileID}
}

// ---------------------------------------------------------------------------
// Tests
// ---------------------------------------------------------------------------

// Once MaxUnauthenticated sockets are open without a sign-in, the next
// connection is refused with a CONNECT_ERROR packet that names the cap.
func TestUnauthenticatedCapRefuses(t *testing.T) {
	const limit = 3
	// A long deadline keeps the accepted sockets unauthenticated and open.
	base := serve(t, New(newBackend(), Options{MaxUnauthenticated: limit, AuthDeadline: time.Minute}))
	connect := func() string {
		url := openSession(t, base)
		httpDo(t, http.MethodPost, url, "40")
		return httpDo(t, http.MethodGet, url, "")
	}
	accepted := 0
	for range limit {
		if strings.HasPrefix(connect(), "40") {
			accepted++
		}
	}
	over := connect()
	if accepted != limit || !strings.HasPrefix(over, "44") || !strings.Contains(over, "too many unauthenticated connections") {
		t.Fatalf("unauthenticated cap %d: accepted %d of the first %d connections and the next answered %q; want %d accepted, then a CONNECT_ERROR naming the cap", limit, accepted, limit, over, limit)
	}
}

// The official Audiobookshelf app opens the WebSocket from a web view whose
// Origin is not the server's host (capacitor://localhost on iOS), and the real
// Audiobookshelf server accepts every origin. The upgrade must complete and a
// valid token must receive init.
func TestWebSocketUpgradeAcceptsOtherOrigins(t *testing.T) {
	const origin = "capacitor://localhost"
	base := serve(t, New(newBackend(), Options{}))
	wsURL := "ws" + strings.TrimPrefix(base, "http") + "/socket.io/?EIO=4&transport=websocket"
	dialer := websocket.Dialer{HandshakeTimeout: 5 * time.Second}
	conn, resp, err := dialer.DialContext(t.Context(), wsURL, http.Header{"Origin": {origin}})
	if err != nil {
		status := 0
		if resp != nil {
			status = resp.StatusCode
			_ = resp.Body.Close()
		}
		t.Fatalf("WebSocket upgrade with Origin %s answered status %d (%v); want 101 Switching Protocols", origin, status, err)
	}
	defer func() { _ = conn.Close() }()
	defer func() { _ = resp.Body.Close() }()

	// readPacket returns the next Engine.IO packet, answering the server's
	// pings.
	readPacket := func() string {
		t.Helper()
		for {
			_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
			_, data, err := conn.ReadMessage()
			if err != nil {
				t.Fatalf("WebSocket with Origin %s: read: %v", origin, err)
			}
			if string(data) != "2" {
				return string(data)
			}
			if err := conn.WriteMessage(websocket.TextMessage, []byte("3")); err != nil {
				t.Fatalf("WebSocket with Origin %s: pong: %v", origin, err)
			}
		}
	}
	write := func(packet string) {
		t.Helper()
		if err := conn.WriteMessage(websocket.TextMessage, []byte(packet)); err != nil {
			t.Fatalf("WebSocket with Origin %s: write %q: %v", origin, packet, err)
		}
	}
	if open := readPacket(); !strings.HasPrefix(open, "0") {
		t.Fatalf("WebSocket with Origin %s: first packet = %q; want an Engine.IO open packet", origin, open)
	}
	write("40")
	if ack := readPacket(); !strings.HasPrefix(ack, "40") {
		t.Fatalf("WebSocket with Origin %s: namespace connect = %q; want a CONNECT packet", origin, ack)
	}
	write(`42["auth","parent-token"]`)
	if got := readPacket(); !strings.HasPrefix(got, `42["init",`) {
		t.Fatalf("WebSocket with Origin %s: after auth got %q; want an init event", origin, got)
	}
}

// A web view on another origin preflights the polling transport. The answer
// grants every origin but only the listed methods and headers: it must not
// echo back a forwarding header such as X-Forwarded-For, which the native API
// refuses in its own preflight.
func TestPollingPreflightGrantsOnlyListedHeaders(t *testing.T) {
	base := serve(t, New(newBackend(), Options{}))
	req, err := http.NewRequestWithContext(t.Context(), http.MethodOptions, base+"/socket.io/?EIO=4&transport=polling", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Origin", "capacitor://localhost")
	req.Header.Set("Access-Control-Request-Method", http.MethodPost)
	req.Header.Set("Access-Control-Request-Headers", "content-type, x-forwarded-for")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("preflight: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Errorf("preflight status = %d; want 204", resp.StatusCode)
	}
	for header, want := range map[string]string{
		"Access-Control-Allow-Origin":  "*",
		"Access-Control-Allow-Methods": "GET,POST",
		"Access-Control-Allow-Headers": "Content-Type,Authorization",
	} {
		if got := resp.Header.Get(header); got != want {
			t.Errorf("preflight %s = %q; want %q", header, got, want)
		}
	}
}

// Native changes become the ABS events a client would get for them.
func TestNativeEventsTranslate(t *testing.T) {
	started := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	raw := func(v any) json.RawMessage {
		data, _ := json.Marshal(v)
		return data
	}
	for _, tc := range []struct {
		name string
		env  events.Envelope
		want *abs.SocketMessage
	}{
		{
			name: "progress change",
			env: events.Envelope{Channel: events.ChannelUserState, Event: "user_state.changed", UserID: 7, ProfileID: "kid",
				Data: raw(map[string]any{"profile_id": "kid", "content_id": "b1", "change": "progress"})},
			want: &abs.SocketMessage{Event: "user_updated", To: toProfile("7", "kid"), ContentIDs: []string{"b1"}},
		},
		{
			// Its ABS handler sent the user_updated already.
			name: "progress change made through the ABS API",
			env: events.Envelope{Channel: events.ChannelUserState, Event: "user_state.changed", UserID: 7, ProfileID: "kid",
				Origin: events.OriginAudiobookshelf,
				Data:   raw(map[string]any{"profile_id": "kid", "content_id": "b1", "change": "progress"})},
		},
		{
			name: "favorite change",
			env: events.Envelope{Channel: events.ChannelUserState, Event: "user_state.changed", UserID: 7, ProfileID: "kid",
				Data: raw(map[string]any{"profile_id": "kid", "content_id": "b1", "change": "favorite"})},
		},
		{
			name: "item metadata",
			env: events.Envelope{Channel: events.ChannelCatalog, Event: "catalog.item.changed",
				Data: raw(map[string]any{"library_id": "3", "content_id": "b1", "change": "metadata_updated"})},
			want: &abs.SocketMessage{Event: "item_updated", To: abs.SocketAudience{Kind: abs.SocketToLibrary, LibraryID: "3"}, ContentIDs: []string{"b1"}},
		},
		{
			name: "library-wide metadata",
			env: events.Envelope{Channel: events.ChannelCatalog, Event: "catalog.item.changed",
				Data: raw(map[string]any{"library_id": "3", "change": "metadata_updated"})},
		},
		{
			name: "scan that added items",
			env: events.Envelope{Channel: events.ChannelScans, Event: "scan.completed",
				Data: raw(events.ScanRun{LibraryID: 3, StartedAt: &started, Result: &events.ScanRunResult{New: 4}})},
			want: &abs.SocketMessage{Event: "items_added", To: abs.SocketAudience{Kind: abs.SocketToLibrary, LibraryID: "3"}, Since: &started, Limit: 4},
		},
		{
			name: "scan that added nothing",
			env: events.Envelope{Channel: events.ChannelScans, Event: "scan.completed",
				Data: raw(events.ScanRun{LibraryID: 3, StartedAt: &started, Result: &events.ScanRunResult{Updated: 4}})},
		},
	} {
		got, ok := translate(tc.env)
		if (tc.want == nil) != !ok {
			t.Errorf("%s: translated = %v; want %v", tc.name, ok, tc.want != nil)
			continue
		}
		if tc.want != nil {
			gotJSON, _ := json.Marshal(got)
			wantJSON, _ := json.Marshal(tc.want)
			if string(gotJSON) != string(wantJSON) {
				t.Errorf("%s: message = %s; want %s", tc.name, gotJSON, wantJSON)
			}
		}
	}
}

func TestCloseIdempotent(t *testing.T) {
	srv := New(newBackend(), Options{AuthorityInterval: time.Hour})
	srv.Close()
	srv.Close()
}

type rxCountingConn struct {
	net.Conn
	rx *atomic.Int64
}

func (c *rxCountingConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n > 0 {
		c.rx.Add(int64(n))
	}
	return n, err
}

func TestWebSocketNegotiatesPerMessageDeflate(t *testing.T) {
	srv := New(newBackend(), Options{AuthorityInterval: time.Hour})
	base := serve(t, srv)
	wsURL := "ws" + strings.TrimPrefix(base, "http") + "/socket.io/?EIO=4&transport=websocket"

	var rx atomic.Int64
	dialer := websocket.Dialer{
		HandshakeTimeout:  5 * time.Second,
		EnableCompression: true,
		NetDialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			c, err := (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, network, addr)
			if err != nil {
				return nil, err
			}
			return &rxCountingConn{Conn: c, rx: &rx}, nil
		},
	}
	conn, resp, err := dialer.DialContext(t.Context(), wsURL, nil)
	if err != nil {
		t.Fatalf("ws dial: %v", err)
	}
	defer func() { _ = conn.Close() }()
	defer func() { _ = resp.Body.Close() }()

	if ext := resp.Header.Get("Sec-WebSocket-Extensions"); !strings.Contains(ext, "permessage-deflate") {
		t.Fatalf("Sec-WebSocket-Extensions = %q, want permessage-deflate", ext)
	}

	readPacket := func() (string, int64) {
		t.Helper()
		for {
			_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
			before := rx.Load()
			_, data, err := conn.ReadMessage()
			if err != nil {
				t.Fatalf("read packet: %v", err)
			}
			if string(data) == "2" {
				if err := conn.WriteMessage(websocket.TextMessage, []byte("3")); err != nil {
					t.Fatalf("write pong: %v", err)
				}
				continue
			}
			return string(data), rx.Load() - before
		}
	}

	if open, _ := readPacket(); !strings.HasPrefix(open, "0") {
		t.Fatalf("first packet = %q, want Engine.IO open", open)
	}
	if err := conn.WriteMessage(websocket.TextMessage, []byte("40")); err != nil {
		t.Fatalf("write connect: %v", err)
	}
	if ack, _ := readPacket(); !strings.HasPrefix(ack, "40") {
		t.Fatalf("connect ack = %q, want 40", ack)
	}
	if err := conn.WriteMessage(websocket.TextMessage, []byte(`42["auth","parent-token"]`)); err != nil {
		t.Fatalf("write auth: %v", err)
	}
	// Drain init and admin user_online notification.
	for gotInit := false; !gotInit; {
		pkt, _ := readPacket()
		if strings.HasPrefix(pkt, `42["init",`) {
			gotInit = true
		}
	}

	// Publish a realistic multi-kilobyte item_updated event and confirm it
	// compresses substantially on the wire.
	largeItem := map[string]any{
		"id":          "ab-item-001",
		"libraryId":   "3",
		"title":       "The Count of Monte Cristo",
		"description": strings.Repeat("A classic audiobook chapter metadata description with repeated structured fields. ", 40),
		"chapters": []map[string]any{
			{"id": 0, "start": 0, "end": 1800, "title": "Chapter 1: Marseilles — The Arrival"},
			{"id": 1, "start": 1800, "end": 3600, "title": "Chapter 2: Father and Son"},
			{"id": 2, "start": 3600, "end": 5400, "title": "Chapter 3: The Catalans"},
			{"id": 3, "start": 5400, "end": 7200, "title": "Chapter 4: Conspiracy"},
		},
	}
	rawData, _ := json.Marshal(largeItem)
	srv.PublishSocket(t.Context(), abs.SocketMessage{
		Event: "item_updated",
		To:    abs.SocketAudience{Kind: abs.SocketToAll},
		Data:  rawData,
	})

	for {
		pkt, wireBytes := readPacket()
		if !strings.HasPrefix(pkt, `42["item_updated",`) {
			continue
		}
		rawLen := int64(len(pkt))
		if rawLen < 2000 {
			t.Fatalf("raw item_updated length = %d, want >= 2000", rawLen)
		}
		if wireBytes >= rawLen/2 {
			t.Fatalf("compressed item_updated wire bytes = %d vs raw %d; expected >50%% reduction", wireBytes, rawLen)
		}
		break
	}
}
