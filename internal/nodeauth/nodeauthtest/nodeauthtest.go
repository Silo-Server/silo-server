// Package nodeauthtest checks worker request signatures in tests.
package nodeauthtest

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/nodeauth"
)

// Signed reports whether r carries a valid core-to-worker signature for key
// (a proxy's or a transcode node's own key). Unlike
// nodeauth.Verify it refuses the legacy bearer, so a sender that goes back to
// sending the key fails the test. It reads and restores r.Body.
func Signed(r *http.Request, key string) bool {
	return strings.HasPrefix(r.Header.Get("Authorization"), nodeauth.Scheme+" ") &&
		nodeauth.VerifySigned(r, key) == nil
}

// proxyKey is a Keyring that signs for every proxy with one key and refuses
// a transcode target.
type proxyKey string

// KeyFor returns the key for a proxy target.
func (s proxyKey) KeyFor(target nodeauth.Target, _ string) (string, error) {
	if target != nodeauth.TargetProxy {
		return "", nodeauth.ErrUnknownNode
	}
	return string(s), nil
}

// NodeKey is a Keyring that signs for every transcode node with one key and
// refuses a proxy target, so a sender that names the wrong kind of worker
// fails the test.
type NodeKey string

// KeyFor returns the key for a transcode target.
func (k NodeKey) KeyFor(target nodeauth.Target, _ string) (string, error) {
	if target != nodeauth.TargetTranscode {
		return "", nodeauth.ErrUnknownNode
	}
	return string(k), nil
}

// Keys is a Keyring with one key per target kind, for code that calls both
// proxies and transcode nodes.
type Keys struct {
	Proxy, Transcode string
}

// SameKey is a Keyring that signs for proxies and transcode nodes alike with
// key, for tests of code that calls both and is not about which key it uses.
func SameKey(key string) Keys {
	return Keys{Proxy: key, Transcode: key}
}

// KeyFor returns the key for target's kind.
func (k Keys) KeyFor(target nodeauth.Target, _ string) (string, error) {
	switch target {
	case nodeauth.TargetProxy:
		return k.Proxy, nil
	case nodeauth.TargetTranscode:
		return k.Transcode, nil
	}
	return "", nodeauth.ErrUnknownNode
}

// Sign signs a request for a worker handler under test with key (a proxy's
// or a transcode node's own key; both use one construction). Set the URL and body first: the signature covers
// them.
func Sign(t testing.TB, r *http.Request, key string) {
	t.Helper()
	if err := nodeauth.SignWith(r, nodeauth.TargetProxy, "", proxyKey(key)); err != nil {
		t.Fatalf("sign worker request: %v", err)
	}
}

// SignFromNode signs a request to a core handler under test as transcode node
// nodeID with its key. Set the URL and body first: the signature covers them.
func SignFromNode(t testing.TB, r *http.Request, nodeID int, key string) {
	t.Helper()
	if err := nodeauth.SignToCore(r, "", nodeID, key); err != nil {
		t.Fatalf("sign node request: %v", err)
	}
}

// RelayProxyKey is the proxy key RelayKeyring wraps its signing keys under.
// It is only ever used inside that helper.
const RelayProxyKey = "relay-proxy-key-for-tests"

// MintRelay mints permit for the transcode node that holds nodeKey and
// returns the encoded permit and its signing key. A zero Exp is the full
// lifetime from now, a zero ProxyID is 1.
func MintRelay(t testing.TB, nodeKey string, permit nodeauth.RelayPermit) (string, []byte) {
	t.Helper()
	if permit.Exp == 0 {
		permit.Exp = nodeauth.RelayPermitExpiry(time.Now())
	}
	if permit.ProxyID == 0 {
		permit.ProxyID = 1
	}
	encoded, key, err := nodeauth.MintRelayPermit(nodeKey, permit)
	if err != nil {
		t.Fatalf("mint relay permit: %v", err)
	}
	return encoded, key
}

// SignRelay signs a request to a transcode node handler under test with a
// fresh relay permit minted with nodeKey, as a proxy holding that permit
// would. Set the URL, the body, and the stream token and generation headers
// first: the signature covers them. The request's path is signed as the
// node's own, whatever host it names.
func SignRelay(t testing.TB, r *http.Request, nodeKey string, permit nodeauth.RelayPermit) {
	t.Helper()
	const node = "http://relay-node.test"
	signer := RelayKeyring(t, nodeKey, node, permit)
	addressed := *r.URL
	addressed.Scheme, addressed.Host = "http", "relay-node.test"
	original := r.URL
	r.URL = &addressed
	err := signer.SignRequest(r, nodeauth.TargetTranscode, node)
	r.URL = original
	if err != nil {
		t.Fatalf("sign relayed request: %v", err)
	}
}

// RelayKeyring is the Keyring a key-only proxy relays with: a
// nodeauth.PermitSigner over a fresh permit for the transcode node at nodeURL
// that holds nodeKey. It goes through the same wrapping a core answer does.
func RelayKeyring(t testing.TB, nodeKey, nodeURL string, permit nodeauth.RelayPermit) *nodeauth.PermitSigner {
	t.Helper()
	if permit.ProxyID == 0 {
		permit.ProxyID = 1
	}
	encoded, key := MintRelay(t, nodeKey, permit)
	wrapped, err := nodeauth.WrapRelayKey(RelayProxyKey, encoded, key)
	if err != nil {
		t.Fatalf("wrap relay key: %v", err)
	}
	signer, err := nodeauth.NewPermitSigner(RelayProxyKey, permit.ProxyID, nodeauth.RelayCredential{
		NodeURL: nodeURL, Permit: encoded, WrappedKey: wrapped,
	})
	if err != nil {
		t.Fatalf("open relay credential: %v", err)
	}
	return signer
}
