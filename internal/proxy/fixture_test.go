package proxy

import (
	"context"
	"net"
	"testing"

	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/nodeauth"
	"github.com/Silo-Server/silo-server/internal/nodeauth/nodeauthtest"
	"github.com/Silo-Server/silo-server/internal/streamtoken"
)

// The serving tests run a proxy whose every credential is one string, so a
// test signs a token, an admin request and a node's view of a relay with the
// value it built the proxy from. The token format is HS256 under that
// string: streamtoken.HMAC stands in for the Ed25519 verifier a proxy runs
// (streamtoken.NewProxyVerifier), which internal/proxy/corebackend and
// internal/nodee2e cover.

// unboundRuntime is a configuration whose proxy has not learned its row; a
// test that needs one sets Server.nodeRowID.
type unboundRuntime struct{ cfg config.Config }

func (u *unboundRuntime) Config() *config.Config            { return &u.cfg }
func (u *unboundRuntime) NodeRowID() (int, bool)            { return 0, false }
func (u *unboundRuntime) ForceReload(context.Context) error { return nil }

func testRuntime() *unboundRuntime { return &unboundRuntime{} }

// tokenNodeRelays relays to the node a token or grant names, signed with
// keys, and moves nothing. On a grant route it hands the node the grant's
// relay proof as its token, so a test sees the proof arrive.
type tokenNodeRelays struct{ keys nodeauth.Keyring }

func (a tokenNodeRelays) Prepare(_ context.Context, target RelayTarget) (PreparedRelay, error) {
	return PreparedRelay{NodeURL: target.TokenNode, ForwardToken: target.RelayProof, Keys: a.keys}, nil
}

func (tokenNodeRelays) Moved(context.Context, RelayTarget, string) (PreparedRelay, bool) {
	return PreparedRelay{}, false
}

// newSecretProxy is a proxy over runtime whose stream tokens and probe
// receipts are HS256 under secret, and whose admin routes and relays are
// signed with it.
func newSecretProxy(runtime RuntimeConfig, tracker SessionTracker, secret string) *Server {
	srv := NewServer(runtime, tracker)
	tokens := streamtoken.NewHMAC(func() string { return secret })
	srv.SetTokenVerifier(tokens)
	srv.SetReceiptSigner(receiptSignerFunc(tokens.Sign))
	srv.SetOwnNodeKey(secret)
	srv.SetRelayAuthority(tokenNodeRelays{keys: nodeauthtest.NodeKey(secret)})
	return srv
}

// deadNodeURL returns the URL of a listener that has been closed, so a dial
// to it is refused the way a killed node's port is.
func deadNodeURL(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	url := "http://" + listener.Addr().String()
	_ = listener.Close()
	return url
}
