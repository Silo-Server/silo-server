package lantls

import (
	"bufio"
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
)

// serve runs an http.Server on a sniffing listener and returns its address.
func serve(t *testing.T, identity *Identity, sniffTimeout time.Duration, handler http.Handler) (string, *http.Server, *Listener) {
	t.Helper()
	inner, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	srv := &http.Server{Handler: handler, ReadHeaderTimeout: 5 * time.Second}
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
// apps do. It offers h2 first, so a server that negotiated HTTP/2 over a
// connection http.Server cannot speak it on would show up as a failure.
func pinnedClient(pin string) *http.Client {
	return &http.Client{
		Timeout: 5 * time.Second,
		Transport: &http.Transport{TLSClientConfig: &tls.Config{
			NextProtos:         []string{"h2", alpnHTTP1},
			InsecureSkipVerify: true, //nolint:gosec // VerifyPeerCertificate pins the key instead.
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
		}},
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
	if got := get(t, pinnedClient(identity.Pin()), "https://"+addr+"/"); got != "tls "+alpnHTTP1 {
		t.Fatalf("TLS request saw %q", got)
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

// The HTTP server finds sendfile and half-close on the connection's type.
var _ interface {
	io.ReaderFrom
	CloseWrite() error
} = (*replayConn)(nil)
