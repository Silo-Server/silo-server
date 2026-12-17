package proxy

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/Silo-Server/silo-server/internal/noderouting"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/streamtoken"
)

// On a token route the session goes to the tracker with the delivery proof
// the token carries (an Ed25519 playback token's dprf claim), so a key-only
// proxy's report proves a token-route session as it proves a /stream/v3 one.
// A token without one (HS256) reports none.
func TestTokenRouteSessionCarriesTheTokensDeliveryProof(t *testing.T) {
	path := filepath.Join(t.TempDir(), "movie.mp4")
	if err := os.WriteFile(path, []byte(socketProxyMedia), 0o600); err != nil {
		t.Fatal(err)
	}
	direct := func(session, proof string) streamtoken.Claims {
		claims := proxyRouted(streamtoken.Claims{
			SessionID: session, MediaPath: path, PlayMethod: string(playback.PlayDirect), UserID: 7, MediaFileID: 42,
		}, noderouting.WorkloadDirectPlay, noderouting.ExecutionNone)
		claims.DeliveryProof = proof
		return claims
	}
	srv, tracker := newMemoryProxy(memoryTokens{
		"proved":   direct("proved-session", "core-delivery-proof"),
		"unproved": direct("unproved-session", ""),
	})
	for _, token := range []string{"proved", "unproved"} {
		if got := serveMemoryProxy(srv, http.MethodGet, "/stream/direct/"+token, nil); got.Code != http.StatusOK {
			t.Fatalf("direct play %s = %d %s", token, got.Code, got.Body.String())
		}
	}
	tracker.mu.Lock()
	defer tracker.mu.Unlock()
	proofs := map[string]string{}
	for _, info := range tracker.held {
		proofs[info.SessionID] = info.DeliveryProof
	}
	if len(proofs) != 2 || proofs["proved-session"] != "core-delivery-proof" || proofs["unproved-session"] != "" {
		t.Fatalf("tracked delivery proofs %v, want the token's own for proved-session and none for unproved-session", proofs)
	}
}
