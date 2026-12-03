package abssocket

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/audiobooks/abs"
)

type racingRecheckBackend struct {
	mu           sync.Mutex
	principals   map[string]abs.SocketPrincipal
	recheckStart chan struct{}
	recheckGo    chan struct{}
	recheckOnce  sync.Once
}

func (b *racingRecheckBackend) AuthenticateSocket(_ context.Context, token string) (abs.SocketPrincipal, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if p, ok := b.principals[token]; ok {
		return p, nil
	}
	return abs.SocketPrincipal{}, &abs.SocketAuthError{Message: "Invalid token"}
}

func (b *racingRecheckBackend) RecheckSocket(_ context.Context, p abs.SocketPrincipal) (abs.SocketPrincipal, error) {
	if p.Username == "Old" {
		b.recheckOnce.Do(func() {
			close(b.recheckStart)
			<-b.recheckGo
		})
		return abs.SocketPrincipal{}, &abs.SocketAuthError{Message: "Invalid token"}
	}
	return p, nil
}

func (*racingRecheckBackend) SocketPayload(context.Context, abs.SocketPrincipal, abs.SocketMessage) (any, bool) {
	return nil, false
}

// A stale RecheckSocket refusal for a principal the socket already replaced via
// a fresh "auth" event must not emit auth_failed or disconnect the socket.
func TestRecheckStaleRefusalDoesNotDisconnectReauthedSocket(t *testing.T) {
	b := &racingRecheckBackend{
		principals: map[string]abs.SocketPrincipal{
			"old-tok": principal("7", "old", "Old", false),
			"new-tok": principal("7", "new", "New", false),
		},
		recheckStart: make(chan struct{}),
		recheckGo:    make(chan struct{}),
	}
	srv := New(b, Options{AuthorityInterval: time.Hour})
	sock := dial(t, serve(t, srv))

	sock.emit("auth", "old-tok")
	sock.expect("init")

	done := make(chan struct{})
	go func() {
		defer close(done)
		srv.recheckSockets()
	}()

	select {
	case <-b.recheckStart:
	case <-time.After(5 * time.Second):
		t.Fatal("RecheckSocket did not start")
	}

	// Re-authenticate the same socket with a fresh valid token while the old
	// recheck is in flight.
	sock.emit("auth", "new-tok")
	init := decode(t, sock.expect("init"))
	if init["username"] != "New" {
		t.Fatalf("re-auth init = %v, want username=New", init)
	}

	close(b.recheckGo)
	<-done

	// Socket must remain connected and answer ping (no stale auth_failed).
	sock.emit("ping")
	sock.expect("pong")
}

func TestCloseIdempotent(t *testing.T) {
	srv := New(newBackend(), Options{AuthorityInterval: time.Hour})
	srv.Close()
	srv.Close()
}

// TestRecheckClosingBlocksLateAuthenticate guards S9: once authority recheck
// claims a disconnect under s.mu, a concurrent authenticate must not install a
// new principal on the closing client.
func TestRecheckClosingBlocksLateAuthenticate(t *testing.T) {
	b := newBackend()
	srv := New(b, Options{AuthorityInterval: time.Hour})
	sock := dial(t, serve(t, srv))
	sock.emit("auth", "parent-token")
	sock.expect("init")

	srv.mu.Lock()
	var (
		c        *client
		expected *abs.SocketPrincipal
	)
	for _, cl := range srv.clients {
		c = cl
		expected = cl.principal
	}
	srv.mu.Unlock()
	if c == nil || expected == nil {
		t.Fatal("expected authenticated client")
	}
	if !srv.claimDisconnect(c.sock.Id(), expected) {
		t.Fatal("claimDisconnect = false, want true")
	}
	// Late authenticate on the closing socket must not replace principal.
	srv.authenticate(c.sock, "admin-token")
	srv.mu.Lock()
	got := c.principal
	srv.mu.Unlock()
	if got != expected {
		t.Fatalf("principal replaced on closing socket: got %+v, want unchanged %+v", got, expected)
	}
}
