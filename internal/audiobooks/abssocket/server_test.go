package abssocket

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/Silo-Server/silo-server/internal/audiobooks/abs"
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
