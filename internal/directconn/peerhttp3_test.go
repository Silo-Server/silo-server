package directconn

import (
	"context"
	"crypto/rand"
	"errors"
	"net/http"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"

	"github.com/darthShadow/shunpike/coordination/protocol"
	coordserver "github.com/darthShadow/shunpike/coordination/server"
	"github.com/darthShadow/shunpike/engine"
	"github.com/darthShadow/shunpike/engine/peerhttp3"

	"github.com/Silo-Server/silo-server/internal/lantls"
	"github.com/Silo-Server/silo-server/internal/netaccess"
)

func newPeerHTTP3TestEngine(t *testing.T) *engine.Engine {
	t.Helper()
	var seed [32]byte
	if _, err := rand.Read(seed[:]); err != nil {
		t.Fatal(err)
	}
	e, err := engine.New(t.Context(), engine.Config{PrivateKey: engine.NodePrivateFromBytes(seed), StaticNetwork: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := e.Close(); err != nil {
			t.Error(err)
		}
	})
	return e
}

func peerHTTP3TestPeer(e *engine.Engine) engine.Peer {
	return engine.Peer{NodeKey: e.PublicKey(), DiscoKey: e.DiscoKey(), Endpoints: []netip.AddrPort{netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), e.LocalPort())}, Expires: time.Now().Add(time.Minute)}
}

func peerHTTP3TestTransport(t *testing.T, client, server *engine.Engine, pin string) *peerhttp3.Transport {
	t.Helper()
	tr := &peerhttp3.Transport{Engine: client, Policy: peerhttp3.DefaultClientPolicy(), Resolve: func(host string) (protocol.NodeKey, string, bool) {
		return server.PublicKey(), pin, host == "peer.invalid"
	}}
	t.Cleanup(func() {
		if err := tr.Close(); err != nil {
			t.Error(err)
		}
	})
	return tr
}

// pairPeerHTTP3TestEngines makes the two engines peers and waits until both hold a
// direct endpoint for the other. It returns a context that ends after 20 s,
// which bounds discovery and the request together; a loaded CI runner can
// spend several seconds on the QUIC handshake alone.
func pairPeerHTTP3TestEngines(t *testing.T, server, client *engine.Engine) context.Context {
	t.Helper()
	if err := server.SetPeers([]engine.Peer{peerHTTP3TestPeer(client)}); err != nil {
		t.Fatal(err)
	}
	if err := client.SetPeers([]engine.Peer{peerHTTP3TestPeer(server)}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	t.Cleanup(cancel)
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	for !server.Path(client.PublicKey()).Endpoint.IsValid() || !client.Path(server.PublicKey()).Endpoint.IsValid() {
		select {
		case <-ctx.Done():
			t.Fatal("direct discovery: ", ctx.Err())
		case <-tick.C:
		}
	}
	return ctx
}

// peerHTTP3Get sends a GET for path to the paired server. Just after discovery the
// engine can briefly lose the confirmed direct path it just reported, and the
// server answers 421 until the path settles, so a 421 is retried until ctx
// ends.
func peerHTTP3Get(t *testing.T, ctx context.Context, tr *peerhttp3.Transport, path string) *http.Response {
	t.Helper()
	for {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://peer.invalid"+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		res, err := tr.RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		if res.StatusCode != http.StatusMisdirectedRequest {
			return res
		}
		if err := res.Body.Close(); err != nil {
			t.Fatal(err)
		}
		select {
		case <-ctx.Done():
			t.Fatal("direct path stayed unavailable: ", ctx.Err())
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func TestPeerHTTP3RequestReachesHandler(t *testing.T) {
	server, client := newPeerHTTP3TestEngine(t), newPeerHTTP3TestEngine(t)
	ctx := pairPeerHTTP3TestEngines(t, server, client)
	identity, err := lantls.New([]byte("01234567890123456789012345678901"))
	if err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path != "/probe" {
			t.Errorf("path = %q, want /probe", r.URL.Path)
		}
		path := netaccess.PathFromContext(r.Context())
		if path.Direct == nil || path.Direct.PeerKey != client.PublicKey().String() {
			t.Errorf("direct path = %+v, want client peer %s", path.Direct, client.PublicKey())
		}
		want := netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), client.LocalPort()).String()
		if r.RemoteAddr != want {
			t.Errorf("RemoteAddr = %q, want %q", r.RemoteAddr, want)
		}
		w.WriteHeader(http.StatusNoContent)
	})
	lookup := func(_ context.Context, k protocol.NodeKey) (coordserver.PeerEntry, bool) {
		return coordserver.PeerEntry{NodeKey: k, Ref: deviceRef(1, "client"), Policy: []byte(`{"connection_path":"automatic"}`)}, k == client.PublicKey()
	}
	srv := newHTTP3Server(server, identity.HTTP3Config(), peerhttp3.DefaultServerPolicy(), lookup, nil, nil, handler)
	done := make(chan error, 1)
	go func() { done <- srv.Serve(server.PacketConn()) }()
	t.Cleanup(func() {
		if err := srv.Close(); err != nil {
			t.Error(err)
		}
		if err := <-done; err != nil && !errors.Is(err, http.ErrServerClosed) {
			t.Error(err)
		}
	})
	res := peerHTTP3Get(t, ctx, peerHTTP3TestTransport(t, client, server, identity.Pin()), "/probe")
	if err := res.Body.Close(); err != nil {
		t.Fatal(err)
	}
	if res.StatusCode != http.StatusNoContent || calls.Load() != 1 {
		t.Fatalf("status=%d handler calls=%d, want 204/1", res.StatusCode, calls.Load())
	}
	assertPeerHTTP3NonPeerRefused(t, server, identity.Pin(), &calls)
}

func assertPeerHTTP3NonPeerRefused(t *testing.T, server *engine.Engine, pin string, calls *atomic.Int32) {
	t.Helper()
	stranger := newPeerHTTP3TestEngine(t)
	if err := stranger.SetPeers([]engine.Peer{peerHTTP3TestPeer(server)}); err != nil {
		t.Fatal(err)
	}
	if server.IsPeer(stranger.PublicKey()) {
		t.Fatal("server unexpectedly holds stranger")
	}
	denied := peerHTTP3TestTransport(t, stranger, server, pin)
	deniedCtx, stop := context.WithTimeout(t.Context(), time.Second)
	defer stop()
	req, err := http.NewRequestWithContext(deniedCtx, http.MethodGet, "https://peer.invalid/probe", nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := denied.RoundTrip(req)
	if res != nil {
		if closeErr := res.Body.Close(); closeErr != nil {
			t.Error(closeErr)
		}
		t.Errorf("non-peer received response: %d", res.StatusCode)
	}
	if err == nil {
		t.Error("non-peer request succeeded")
	}
	if calls.Load() != 1 {
		t.Errorf("non-peer reached handler: calls=%d, want 1", calls.Load())
	}
}
