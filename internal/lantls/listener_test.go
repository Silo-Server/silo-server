package lantls

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// serve runs an http.Server on a sniffing listener and returns its address.
func serve(t *testing.T, identity *Identity, sniffTimeout time.Duration, handler http.Handler) (string, *http.Server, *Listener) {
	return serveWithProtocols(t, identity, sniffTimeout, handler, nil, 0)
}

func serveWithProtocols(t *testing.T, identity *Identity, sniffTimeout time.Duration, handler http.Handler, protos *http.Protocols, writeTimeout time.Duration) (string, *http.Server, *Listener) {
	t.Helper()
	inner, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	srv := &http.Server{
		Handler:           handler,
		Protocols:         protos,
		ReadHeaderTimeout: 5 * time.Second,
		WriteTimeout:      writeTimeout,
	}
	listener := NewListener(inner, identity.Config(), sniffTimeout)
	go func() { _ = srv.Serve(listener) }()
	t.Cleanup(func() { _ = srv.Close() })
	return inner.Addr().String(), srv, listener
}

// pendingCount is how many accepted connections are still being classified.
func (l *Listener) pendingCount() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.pending)
}

// waitFor polls cond until it holds or five seconds pass.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// pinnedClient trusts only a certificate whose key matches pin, the way the
// apps do. It offers h2 first so TLS requests exercise HTTP/2 negotiation over
// the sniffing listener.
func pinnedClient(pin string) *http.Client {
	return pinnedClientWithProtos(pin, []string{alpnH2, alpnHTTP1})
}

func pinnedClientWithProtos(pin string, nextProtos []string) *http.Client {
	var protos http.Protocols
	protos.SetHTTP1(true)
	for _, p := range nextProtos {
		if p == alpnH2 {
			protos.SetHTTP2(true)
		}
	}
	return &http.Client{
		Timeout: 5 * time.Second,
		Transport: &http.Transport{
			Protocols: &protos,
			TLSClientConfig: &tls.Config{
				NextProtos:         nextProtos,
				InsecureSkipVerify: true, // VerifyPeerCertificate pins the key instead.
				VerifyPeerCertificate: func(raw [][]byte, _ [][]*x509.Certificate) error {
					if len(raw) == 0 {
						return errors.New("no certificate")
					}
					leaf, err := x509.ParseCertificate(raw[0])
					if err != nil {
						return err
					}
					if Pin(leaf) != pin {
						return errors.New("pin mismatch")
					}
					return nil
				},
			},
		},
	}
}

func schemeHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS != nil {
			_, _ = fmt.Fprintf(w, "tls %s", r.TLS.NegotiatedProtocol)
			return
		}
		_, _ = io.WriteString(w, "plain")
	})
}

func get(t *testing.T, client *http.Client, url string) string {
	t.Helper()
	resp, err := client.Get(url)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read %s: %v", url, err)
	}
	return string(body)
}

func newIdentity(t *testing.T) *Identity {
	t.Helper()
	identity, err := New(testMasterKey)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return identity
}

func TestListenerServesPlainAndTLSOnOnePort(t *testing.T) {
	identity := newIdentity(t)
	addr, _, _ := serve(t, identity, 0, schemeHandler())

	if got := get(t, &http.Client{Timeout: 5 * time.Second}, "http://"+addr+"/"); got != "plain" {
		t.Fatalf("plain request saw %q", got)
	}
	h2Client := pinnedClient(identity.Pin())
	resp, err := h2Client.Get("https://" + addr + "/")
	if err != nil {
		t.Fatalf("TLS h2 GET: %v", err)
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatalf("read TLS h2 body: %v", err)
	}
	if resp.ProtoMajor != 2 || string(body) != "tls "+alpnH2 {
		t.Fatalf("TLS h2 request: proto=%s body=%q; want HTTP/2.0 and %q", resp.Proto, body, "tls "+alpnH2)
	}
	h1Client := pinnedClientWithProtos(identity.Pin(), []string{alpnHTTP1})
	if got := get(t, h1Client, "https://"+addr+"/"); got != "tls "+alpnHTTP1 {
		t.Fatalf("TLS HTTP/1.1 fallback saw %q", got)
	}
}

func TestListenerRejectsAnotherKey(t *testing.T) {
	addr, _, _ := serve(t, newIdentity(t), 0, schemeHandler())
	other, err := New([]byte(strings.Repeat("o", 48)))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	resp, err := pinnedClient(other.Pin()).Get("https://" + addr + "/")
	if err == nil {
		_ = resp.Body.Close()
		t.Fatal("a client pinned to another deployment's key connected")
	}
}

func TestSilentConnectionDoesNotHoldUpOthers(t *testing.T) {
	identity := newIdentity(t)
	addr, _, listener := serve(t, identity, 300*time.Millisecond, schemeHandler())

	silent, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = silent.Close() }()
	waitFor(t, "the silent connection to be accepted", func() bool { return listener.pendingCount() == 1 })

	// Served while the silent connection is still being classified.
	if got := get(t, &http.Client{Timeout: 5 * time.Second}, "http://"+addr+"/"); got != "plain" {
		t.Fatalf("plain request saw %q", got)
	}
	if listener.pendingCount() != 1 {
		t.Fatal("the silent connection was classified before the sniff window passed")
	}

	// Once the sniff window passes, the silent connection is plain HTTP and
	// its late request is still served.
	waitFor(t, "the silent connection to be handed on", func() bool { return listener.pendingCount() == 0 })
	if _, err := io.WriteString(silent, "GET / HTTP/1.1\r\nHost: x\r\nConnection: close\r\n\r\n"); err != nil {
		t.Fatalf("write late request: %v", err)
	}
	_ = silent.SetReadDeadline(time.Now().Add(5 * time.Second))
	resp, err := http.ReadResponse(bufio.NewReader(silent), nil)
	if err != nil {
		t.Fatalf("late request: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if string(body) != "plain" {
		t.Fatalf("late request saw %q", body)
	}
}

func TestCloseDropsConnectionsStillBeingClassified(t *testing.T) {
	identity := newIdentity(t)
	addr, srv, listener := serve(t, identity, time.Minute, schemeHandler())

	pending, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = pending.Close() }()
	waitFor(t, "the connection to be accepted", func() bool { return listener.pendingCount() == 1 })

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		t.Fatalf("shutdown: %v", err)
	}
	_ = pending.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, err = pending.Read(make([]byte, 1))
	var ne net.Error
	switch {
	case err == nil:
		t.Fatal("a connection still being classified survived shutdown")
	case errors.As(err, &ne) && ne.Timeout():
		t.Fatal("a connection still being classified was left open after shutdown")
	}
}

func TestHijackWorksOnBothKinds(t *testing.T) {
	identity := newIdentity(t)
	addr, _, _ := serve(t, identity, 0, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		conn, rw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		defer func() { _ = conn.Close() }()
		_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: echo\r\nConnection: Upgrade\r\n\r\n")
		_ = rw.Flush()
		line, _ := rw.ReadString('\n')
		_, _ = rw.WriteString("echo " + line)
		_ = rw.Flush()
	}))

	upgrade := func(conn net.Conn) {
		t.Helper()
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		_, _ = io.WriteString(conn, "GET / HTTP/1.1\r\nHost: x\r\nUpgrade: echo\r\nConnection: Upgrade\r\n\r\n")
		reader := bufio.NewReader(conn)
		resp, err := http.ReadResponse(reader, nil)
		if err != nil {
			t.Fatalf("upgrade: %v", err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusSwitchingProtocols {
			t.Fatalf("upgrade status = %d", resp.StatusCode)
		}
		_, _ = io.WriteString(conn, "hello\n")
		line, err := reader.ReadString('\n')
		if err != nil || line != "echo hello\n" {
			t.Fatalf("echo = %q, %v", line, err)
		}
	}

	plain, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = plain.Close() }()
	upgrade(plain)

	// HTTP/1.1 Upgrade (including RFC 6455 WebSocket) negotiates http/1.1 ALPN
	// over TLS.
	tlsCfg := pinnedClientWithProtos(identity.Pin(), []string{alpnHTTP1}).Transport.(*http.Transport).TLSClientConfig
	secure, err := tls.Dial("tcp", addr, tlsCfg)
	if err != nil {
		t.Fatalf("tls dial: %v", err)
	}
	defer func() { _ = secure.Close() }()
	upgrade(secure)
}

func TestListenerServesH2H2CAndWebSocketOnOnePort(t *testing.T) {
	identity := newIdentity(t)
	var protos http.Protocols
	protos.SetHTTP1(true)
	protos.SetHTTP2(true)
	protos.SetUnencryptedHTTP2(true)

	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	mux := http.NewServeMux()
	mux.Handle("/proto", schemeHandler())
	mux.HandleFunc("/ws", func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		mt, msg, err := conn.ReadMessage()
		if err != nil {
			return
		}
		_ = conn.WriteMessage(mt, append([]byte("echo:"), msg...))
	})

	addr, _, _ := serveWithProtocols(t, identity, 0, mux, &protos, 0)

	// 1. TLS HTTP/2 (h2 via ALPN)
	resp, err := pinnedClient(identity.Pin()).Get("https://" + addr + "/proto")
	if err != nil {
		t.Fatalf("h2 GET: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.ProtoMajor != 2 || string(body) != "tls h2" {
		t.Fatalf("h2: proto=%s body=%q, want HTTP/2.0 and %q", resp.Proto, body, "tls h2")
	}

	// 2. Plaintext HTTP/2 prior knowledge (h2c)
	var h2cProtos http.Protocols
	h2cProtos.SetUnencryptedHTTP2(true)
	h2cClient := &http.Client{
		Timeout:   5 * time.Second,
		Transport: &http.Transport{Protocols: &h2cProtos},
	}
	resp, err = h2cClient.Get("http://" + addr + "/proto")
	if err != nil {
		t.Fatalf("h2c GET: %v", err)
	}
	body, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.ProtoMajor != 2 || string(body) != "plain" {
		t.Fatalf("h2c: proto=%s body=%q, want HTTP/2.0 and %q", resp.Proto, body, "plain")
	}

	// 3. Plaintext HTTP/1.1
	resp, err = (&http.Client{Timeout: 5 * time.Second}).Get("http://" + addr + "/proto")
	if err != nil {
		t.Fatalf("http/1.1 GET: %v", err)
	}
	body, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.ProtoMajor != 1 || string(body) != "plain" {
		t.Fatalf("http/1.1: proto=%s body=%q, want HTTP/1.1 and %q", resp.Proto, body, "plain")
	}

	// 4. WebSocket upgrades over both plain ws:// and LAN TLS wss://
	wsRoundTrip := func(name, url string, tlsCfg *tls.Config) {
		t.Helper()
		dialer := websocket.Dialer{HandshakeTimeout: 5 * time.Second, TLSClientConfig: tlsCfg}
		conn, wsResp, err := dialer.Dial(url, nil)
		if err != nil {
			t.Fatalf("%s dial: %v", name, err)
		}
		if wsResp != nil && wsResp.Body != nil {
			_ = wsResp.Body.Close()
		}
		defer func() { _ = conn.Close() }()
		if err := conn.WriteMessage(websocket.TextMessage, []byte("ping")); err != nil {
			t.Fatalf("%s write: %v", name, err)
		}
		_, got, err := conn.ReadMessage()
		if err != nil || string(got) != "echo:ping" {
			t.Fatalf("%s read = %q, %v; want echo:ping", name, got, err)
		}
	}
	wsRoundTrip("plain ws", "ws://"+addr+"/ws", nil)
	wsTLSCfg := pinnedClientWithProtos(identity.Pin(), []string{alpnHTTP1}).Transport.(*http.Transport).TLSClientConfig
	wsRoundTrip("tls wss", "wss://"+addr+"/ws", wsTLSCfg)
}

func TestListenerHTTP2ResponseControllerDeadlines(t *testing.T) {
	identity := newIdentity(t)
	var protos http.Protocols
	protos.SetHTTP1(true)
	protos.SetHTTP2(true)
	protos.SetUnencryptedHTTP2(true)

	// Server WriteTimeout is intentionally shorter than the streamed response
	// so the request only succeeds if ResponseController.SetWriteDeadline
	// extends the HTTP/2 stream deadline on each chunk.
	const serverWriteTimeout = 100 * time.Millisecond
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rc := http.NewResponseController(w)
		w.WriteHeader(http.StatusOK)
		for i := range 4 {
			if err := rc.SetWriteDeadline(time.Now().Add(500 * time.Millisecond)); err != nil {
				t.Errorf("SetWriteDeadline failed: %v", err)
				return
			}
			_, _ = fmt.Fprintf(w, "chunk-%d\n", i)
			if err := rc.Flush(); err != nil {
				return
			}
			if i < 3 {
				timer := time.NewTimer(50 * time.Millisecond)
				select {
				case <-timer.C:
				case <-r.Context().Done():
					timer.Stop()
					return
				}
			}
		}
	})

	addr, _, _ := serveWithProtocols(t, identity, 0, handler, &protos, serverWriteTimeout)

	var h2cProtos http.Protocols
	h2cProtos.SetUnencryptedHTTP2(true)
	clients := []struct {
		name   string
		url    string
		client *http.Client
	}{
		{"h2", "https://" + addr + "/", pinnedClient(identity.Pin())},
		{"h2c", "http://" + addr + "/", &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{Protocols: &h2cProtos}}},
	}
	const want = "chunk-0\nchunk-1\nchunk-2\nchunk-3\n"
	for _, tc := range clients {
		resp, err := tc.client.Get(tc.url)
		if err != nil {
			t.Fatalf("%s GET: %v", tc.name, err)
		}
		body, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil {
			t.Fatalf("%s read: %v", tc.name, err)
		}
		if resp.ProtoMajor != 2 || string(body) != want {
			t.Fatalf("%s: proto=%s body=%q, want HTTP/2.0 and %q", tc.name, resp.Proto, body, want)
		}
	}
}

// The HTTP server finds sendfile and half-close on the connection's type.
var _ interface {
	io.ReaderFrom
	CloseWrite() error
} = (*replayConn)(nil)

func TestReplayConnHalfCloses(t *testing.T) {
	inner, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer func() { _ = inner.Close() }()
	client, err := net.Dial("tcp", inner.Addr().String())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = client.Close() }()
	accepted, err := inner.Accept()
	if err != nil {
		t.Fatalf("accept: %v", err)
	}
	server := &replayConn{Conn: accepted}
	defer func() { _ = server.Close() }()

	if err := server.CloseWrite(); err != nil {
		t.Fatalf("CloseWrite: %v", err)
	}
	_ = client.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := client.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		t.Fatalf("client read after the half-close = %v, want EOF", err)
	}
	// Only the write side closed: the server still reads what the client sends.
	if _, err := io.WriteString(client, "x"); err != nil {
		t.Fatalf("client write: %v", err)
	}
	_ = server.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := server.Read(make([]byte, 1)); err != nil {
		t.Fatalf("server read after its half-close: %v", err)
	}
}
