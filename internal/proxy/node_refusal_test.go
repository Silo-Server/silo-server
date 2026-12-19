package proxy

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/Silo-Server/silo-server/internal/nodeauth"
)

// keylessKeyring has no key for any transcode node.
type keylessKeyring struct{}

func (keylessKeyring) KeyFor(nodeauth.Target, string) (string, error) {
	return "", nodeauth.ErrNoNodeKey
}

// A node this proxy cannot sign for is unavailable to it: 502, not 500, and
// no move is asked for, even for a store-backed transport whose move the
// proxy follows. A credential that signs for no node would otherwise restart
// a healthy transcode on every hop.
func TestRelayDoesNotMoveOffANodeItCannotSignFor(t *testing.T) {
	var hits atomic.Int32
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(node.Close)
	relays := &memoryRelays{
		prepared: PreparedRelay{NodeURL: node.URL, Keys: keylessKeyring{}},
		moved:    &PreparedRelay{NodeURL: "http://other-node.invalid", Keys: keylessKeyring{}},
	}
	srv, _ := newMemoryProxy(memoryTokens{"hls-token": storeBackedTranscode(node.URL)})
	srv.SetRelayAuthority(relays)

	got := serveMemoryProxy(srv, http.MethodGet, "/stream/transcode/hls-token/segment/seg_00019.ts", nil)
	if got.Code != http.StatusBadGateway || hits.Load() != 0 {
		t.Fatalf("keyless node = %d %q (hits %d), want 502 without reaching it", got.Code, got.Body.String(), hits.Load())
	}
	if len(relays.dead) != 0 {
		t.Fatalf("the authority was asked to move off %v, want no move for a signing failure", relays.dead)
	}
}

// A transport whose token carries its whole recipe is not followed when its
// node does not answer: a native client replans and gets a new token.
func TestRelayDoesNotFollowATokenCarriedRecipe(t *testing.T) {
	dead := deadNodeURL(t)
	relays := &memoryRelays{
		prepared: PreparedRelay{NodeURL: dead, Keys: newPermitKeys("dead-node")},
		moved:    &PreparedRelay{NodeURL: "http://other-node.invalid", Keys: newPermitKeys("node-b")},
	}
	native := storeBackedTranscode(dead)
	native.SegmentDuration, native.TargetCodec = 6, "h264"
	srv, _ := newMemoryProxy(memoryTokens{"native-token": native})
	srv.SetRelayAuthority(relays)

	got := serveMemoryProxy(srv, http.MethodGet, "/stream/transcode/native-token/segment/seg_00019.ts", nil)
	if got.Code != http.StatusBadGateway || len(relays.dead) != 0 {
		t.Fatalf("native transport on a dead node = %d, moves asked %v; want 502 and none", got.Code, relays.dead)
	}
}
