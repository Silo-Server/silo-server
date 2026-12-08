package abssocket

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/Silo-Server/silo-server/internal/audiobooks/abs"
	"github.com/Silo-Server/silo-server/internal/cache"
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

// set changes or, with nil, revokes the sign-in of token.
func (b *fakeBackend) set(token string, p *abs.SocketPrincipal) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if p == nil {
		delete(b.principals, token)
		return
	}
	b.principals[token] = *p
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

// loopbackBus delivers each published event to every subscriber, standing in
// for Redis between the API servers of a cluster.
type loopbackBus struct {
	mu       sync.Mutex
	handlers []cache.EventHandler
}

func (b *loopbackBus) Publish(_ context.Context, _ string, event cache.Event) error {
	b.mu.Lock()
	handlers := slices.Clone(b.handlers)
	b.mu.Unlock()
	for _, h := range handlers {
		h(event)
	}
	return nil
}

func (b *loopbackBus) Subscribe(_ context.Context, _ string, h cache.EventHandler) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.handlers = append(b.handlers, h)
	return nil
}

func (b *loopbackBus) Close() error { return nil }

func startedHub(t *testing.T, id string, bus cache.EventBus) *events.Hub {
	t.Helper()
	hub := events.NewHub(id, bus)
	if err := hub.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	return hub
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

func (s *testSocket) emit(event string, args ...any) {
	s.t.Helper()
	data, err := json.Marshal(append([]any{event}, args...))
	if err != nil {
		s.t.Fatal(err)
	}
	httpDo(s.t, http.MethodPost, s.url, "42"+string(data))
}

func (s *testSocket) next() sockEvent {
	s.t.Helper()
	select {
	case ev := <-s.events:
		return ev
	case <-time.After(10 * time.Second):
		s.t.Fatal("no socket event within 10s")
		return sockEvent{}
	}
}

// expect reads the next event, which must be name, and returns its first
// argument.
func (s *testSocket) expect(name string) json.RawMessage {
	s.t.Helper()
	ev := s.next()
	if ev.name != name {
		s.t.Fatalf("socket event = %s %s; want %s", ev.name, ev.args, name)
	}
	if len(ev.args) == 0 {
		return nil
	}
	return ev.args[0]
}

// expectSet reads len(names) events in any order and returns them by name.
func (s *testSocket) expectSet(names ...string) map[string]json.RawMessage {
	s.t.Helper()
	got := map[string]json.RawMessage{}
	for range names {
		ev := s.next()
		if !slices.Contains(names, ev.name) {
			s.t.Fatalf("socket event = %s %s; want one of %v", ev.name, ev.args, names)
		}
		if len(ev.args) > 0 {
			got[ev.name] = ev.args[0]
		} else {
			got[ev.name] = nil
		}
	}
	return got
}

func decode(t *testing.T, raw json.RawMessage) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode %s: %v", raw, err)
	}
	return out
}

func message(event string, to abs.SocketAudience, payload any) abs.SocketMessage {
	m := abs.SocketMessage{Event: event, To: to}
	if payload != nil {
		m.Data, _ = json.Marshal(payload)
	}
	return m
}

func toProfile(userID, profileID string) abs.SocketAudience {
	return abs.SocketAudience{Kind: abs.SocketToPrincipal, UserID: userID, ProfileID: profileID}
}

// ---------------------------------------------------------------------------
// Tests
// ---------------------------------------------------------------------------

// A refused token answers auth_failed and leaves the socket open, as
// SocketAuthority does: it still answers ping and can authenticate again.
// Only an administrator may cancel a scan.
func TestAuthFailedKeepsSocketOpen(t *testing.T) {
	canceled := make(chan int, 1)
	srv := New(newBackend(), Options{CancelLibraryScan: func(_ context.Context, id int) error {
		canceled <- id
		return nil
	}})
	sock := dial(t, serve(t, srv))

	sock.emit("auth", "bad-token")
	if got := decode(t, sock.expect("auth_failed")); got["message"] != "Invalid token" {
		t.Fatalf("auth_failed = %v", got)
	}
	sock.emit("ping")
	sock.expect("pong")

	sock.emit("auth", "parent-token")
	init := decode(t, sock.expect("init"))
	if init["userId"] != "7" || init["username"] != "Parent" {
		t.Fatalf("init = %v", init)
	}
	if _, ok := init["usersOnline"]; ok {
		t.Fatalf("init for a user = %v; usersOnline is for administrators", init)
	}

	// Events of one socket run in order, so pong proves cancel_scan ran.
	sock.emit("cancel_scan", "3")
	sock.emit("ping")
	sock.expect("pong")
	select {
	case id := <-canceled:
		t.Fatalf("a user canceled library %d's scan", id)
	default:
	}

	admin := dial(t, serve(t, New(newBackend(), Options{CancelLibraryScan: func(_ context.Context, id int) error {
		canceled <- id
		return nil
	}})))
	admin.emit("auth", "admin-token")
	admin.expectSet("user_online", "init")
	admin.emit("cancel_scan", "3")
	admin.emit("ping")
	admin.expect("pong")
	if id := <-canceled; id != 3 {
		t.Fatalf("canceled library %d; want 3", id)
	}
}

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

// A signed-in socket is checked again: a demoted administrator stops
// receiving administrators' events and may no longer act as one, and a
// revoked sign-in gets auth_failed, then the namespace disconnect, and loses
// its socket.
func TestRecheckFollowsRoleAndRevocation(t *testing.T) {
	canceled := make(chan int, 1)
	b := newBackend()
	// The test runs each recheck itself.
	srv := New(b, Options{AuthorityInterval: time.Hour, CancelLibraryScan: func(_ context.Context, id int) error {
		canceled <- id
		return nil
	}})
	base := serve(t, srv)
	admin, parent := dial(t, base), dial(t, base)
	admin.emit("auth", "admin-token")
	admin.expectSet("user_online", "init")
	parent.emit("auth", "parent-token")
	parent.expect("init")
	admin.expect("user_online")
	ctx := t.Context()

	demoted := principal("1", "owner", "Owner", false)
	b.set("admin-token", &demoted)
	srv.recheckSockets()
	srv.PublishSocket(ctx, message("user_stream_update", abs.SocketAudience{Kind: abs.SocketToAdmins}, map[string]any{"id": "7"}))
	srv.PublishSocket(ctx, message("marker", toProfile("1", "owner"), "owner"))
	admin.expect("marker")
	admin.emit("cancel_scan", "3")
	admin.emit("ping")
	admin.expect("pong")
	select {
	case id := <-canceled:
		t.Fatalf("a demoted administrator canceled library %d's scan", id)
	default:
	}

	b.set("parent-token", nil)
	srv.recheckSockets()
	if got := decode(t, parent.expect("auth_failed")); got["message"] != "Invalid token" {
		t.Fatalf("auth_failed = %v", got)
	}
	// The server ends the namespace with a DISCONNECT packet and leaves the
	// transport for the client to close: a transport the server closes at once
	// can lose that packet, and the client then reconnects.
	parent.expect("41")
}

// holdingBackend holds the first SocketPayload call until release is closed, so
// a test can keep a built event in flight across a recheck. It ignores the
// call's context on purpose: a timed-out build would send nothing and let the
// test pass for the wrong reason.
type holdingBackend struct {
	*fakeBackend
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (b *holdingBackend) SocketPayload(ctx context.Context, p abs.SocketPrincipal, m abs.SocketMessage) (any, bool) {
	b.once.Do(func() { close(b.entered) })
	<-b.release
	return b.fakeBackend.SocketPayload(ctx, p, m)
}

// A namespace disconnect leaves the engine connection open, so the library
// would still write an event emitted after it. A built event whose payload is
// still being computed when the recheck refuses the socket must not reach it:
// the revoked sign-in receives auth_failed, the DISCONNECT, and nothing else.
func TestRevokedSocketGetsNoEventAfterDisconnect(t *testing.T) {
	b := &holdingBackend{fakeBackend: newBackend(), entered: make(chan struct{}), release: make(chan struct{})}
	srv := New(b, Options{AuthorityInterval: time.Hour})
	base := serve(t, srv)
	// Registered after serve's cleanups, so it runs first: a failing test never
	// leaves the build worker blocked when the server closes.
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(b.release) }) }
	t.Cleanup(release)

	admin, parent := dial(t, base), dial(t, base)
	admin.emit("auth", "admin-token")
	admin.expectSet("user_online", "init")
	parent.emit("auth", "parent-token")
	parent.expect("init")
	admin.expect("user_online")

	// Record every event the server emits to the parent's socket from here on.
	var (
		sentMu sync.Mutex
		sent   []string
	)
	srv.mu.Lock()
	for _, c := range srv.clients {
		if c.principal != nil && c.principal.Username == "Parent" {
			c.sock.OnAnyOutgoing(func(args ...any) {
				name, _ := args[0].(string)
				sentMu.Lock()
				defer sentMu.Unlock()
				sent = append(sent, name)
			})
		}
	}
	srv.mu.Unlock()

	// The parent's user_updated is built by the backend: its recipients are
	// chosen, and its payload is held.
	srv.PublishSocket(t.Context(), message("user_updated", toProfile("7", "parent"), nil))
	select {
	case <-b.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("SocketPayload was not called")
	}

	// The recheck refuses the parent and ends its namespace while the payload
	// is still being built.
	b.set("parent-token", nil)
	srv.recheckSockets()
	parent.expect("auth_failed")
	parent.expect("41")
	if got := decode(t, admin.expect("user_offline")); got["id"] != "7" {
		t.Fatalf("user_offline = %v; want the parent's", got)
	}

	// Finish the held build. The worker builds one message at a time, so the
	// admin's event comes after the parent's build is done.
	release()
	srv.PublishSocket(t.Context(), message("user_updated", toProfile("1", "owner"), nil))
	admin.expect("user_updated")

	sentMu.Lock()
	defer sentMu.Unlock()
	if want := []string{"auth_failed"}; !slices.Equal(sent, want) {
		t.Fatalf("events emitted to the revoked socket = %v; want %v: nothing after the disconnect", sent, want)
	}
}

// Two profiles of one account are two ABS users: neither receives the
// other's events, whether the payload is fixed, built per recipient, or
// comes from a native change.
func TestProfilesOfOneAccountAreIsolated(t *testing.T) {
	hub := events.NewHub("node", nil)
	srv := New(newBackend(), Options{Hub: hub})
	base := serve(t, srv)
	parent, kid := dial(t, base), dial(t, base)
	parent.emit("auth", "parent-token")
	parent.expect("init")
	kid.emit("auth", "kid-token")
	kid.expect("init")
	ctx := t.Context()

	// Fixed payload: the parent's progress, then a marker for the kid. The
	// kid's first event must be the marker.
	srv.PublishSocket(ctx, message("user_item_progress_updated", toProfile("7", "parent"), map[string]any{"id": "progress-1"}))
	srv.PublishSocket(ctx, message("marker", toProfile("7", "kid"), "kid"))
	if got := decode(t, parent.expect("user_item_progress_updated")); got["id"] != "progress-1" {
		t.Fatalf("parent progress event = %v", got)
	}
	kid.expect("marker")

	// Built per recipient: each profile gets its own user object.
	srv.PublishSocket(ctx, message("user_updated", toProfile("7", "parent"), nil))
	srv.PublishSocket(ctx, message("user_updated", toProfile("7", "kid"), nil))
	if got := decode(t, parent.expect("user_updated")); got["for"] != "Parent" {
		t.Fatalf("parent user_updated = %v", got)
	}
	if got := decode(t, kid.expect("user_updated")); got["for"] != "Kid" {
		t.Fatalf("kid user_updated = %v; want its own", got)
	}

	// A native progress change of the kid's reaches the kid only.
	if err := hub.PublishJSON(ctx, events.ChannelUserState, "user_state.changed",
		map[string]any{"profile_id": "kid", "content_id": "book-1", "change": "progress"},
		events.PublishOptions{UserID: 7, ProfileID: "kid"}); err != nil {
		t.Fatal(err)
	}
	srv.PublishSocket(ctx, message("marker", toProfile("7", "parent"), "parent"))
	got := decode(t, kid.expect("user_updated"))
	if got["for"] != "Kid" || !slices.Equal(got["contentIds"].([]any), []any{"book-1"}) {
		t.Fatalf("kid user_updated from a native change = %v", got)
	}
	parent.expect("marker")
}

// An event published on one API server reaches sockets on another, and an
// administrator sees the users online on every server.
func TestEventsReachSocketsOnOtherServers(t *testing.T) {
	bus := &loopbackBus{}
	srvA := New(newBackend(), Options{Hub: startedHub(t, "node-a", bus)})
	srvB := New(newBackend(), Options{Hub: startedHub(t, "node-b", bus)})
	baseA, baseB := serve(t, srvA), serve(t, srvB)

	admin := dial(t, baseA)
	admin.emit("auth", "admin-token")
	admin.expectSet("user_online", "init")

	user := dial(t, baseB)
	user.emit("auth", "parent-token")
	user.expect("init")
	if got := decode(t, admin.expect("user_online")); got["id"] != "7" || got["username"] != "Parent" || got["session"] != nil {
		t.Fatalf("user_online on the other server = %v", got)
	}

	// A second admin socket lists both users, each once with its sockets.
	admin2 := dial(t, baseA)
	admin2.emit("auth", "admin-token")
	init := decode(t, admin2.expectSet("user_online", "init")["init"])
	online := map[string]float64{}
	for _, u := range init["usersOnline"].([]any) {
		entry := u.(map[string]any)
		online[entry["username"].(string)] = entry["connections"].(float64)
	}
	if online["Owner"] != 2 || online["Parent"] != 1 || len(online) != 2 {
		t.Fatalf("usersOnline = %v; want Owner with 2 sockets and Parent with 1", init["usersOnline"])
	}
	admin.expect("user_online") // admin2's

	// Published on server A, delivered on server B.
	srvA.PublishSocket(t.Context(), message("user_item_progress_updated", toProfile("7", "parent"), map[string]any{"id": "p"}))
	if got := decode(t, user.expect("user_item_progress_updated")); got["id"] != "p" {
		t.Fatalf("progress across servers = %v", got)
	}
	// Built on the server that holds the socket.
	srvA.PublishSocket(t.Context(), message("user_updated", toProfile("7", "parent"), nil))
	if got := decode(t, user.expect("user_updated")); got["for"] != "Parent" {
		t.Fatalf("user_updated across servers = %v", got)
	}

	httpDo(t, http.MethodPost, user.url, "41")
	if got := decode(t, admin.expect("user_offline")); got["id"] != "7" {
		t.Fatalf("user_offline = %v", got)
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
