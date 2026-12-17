package api

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/nodeauth"
	"github.com/Silo-Server/silo-server/internal/nodecontrol"
	"github.com/Silo-Server/silo-server/internal/nodepool"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/proxyauth"
	"github.com/Silo-Server/silo-server/internal/proxyauth/proxyauthtest"
)

// urlKeys is a keyring with one transcode node's key per URL.
type urlKeys map[string]string

func (k urlKeys) KeyFor(target nodeauth.Target, nodeURL string) (string, error) {
	if key := k[nodeURL]; target == nodeauth.TargetTranscode && key != "" {
		return key, nil
	}
	return "", nodeauth.ErrUnknownNode
}

func relayCapabilities(features ...string) json.RawMessage {
	report, _ := json.Marshal(map[string]any{"transport_features": features})
	return report
}

// A server without the credential registry or the transcode pool issues no
// permit: the factory returns the nil interface, and the route answers 501.
func TestProxyRelayAuthorityNeedsTheNodeRegistry(t *testing.T) {
	if authority := (Dependencies{}).proxyRelayAuthority(); authority != nil {
		t.Fatalf("authority = %#v, want the nil interface", authority)
	}
}

// The node a permit is minted for is the one whose key the registry signs
// with at that URL, under the id that key names, and it accepts permits only
// when the capability report this server holds advertises relay_permit_v1:
// from the transcode pool, or from the node's row when the pool does not
// list it.
func TestRelayNodeDirectoryReadsKeyIDAndFeature(t *testing.T) {
	key := func(id int) string {
		generated, err := nodepool.GenerateNodeKey(id)
		if err != nil {
			t.Fatal(err)
		}
		return generated
	}
	keys := urlKeys{
		"http://new:8080": key(4), "http://old:8080": key(5), "http://disabled:8080": key(6),
		"http://legacy:8080": "not-a-node-key",
	}
	permits := relayCapabilities("progressive_remux_relay_v1", playback.TransportFeatureRelayPermitV1)
	directory := relayNodeDirectory{
		keys: keys,
		proxyKey: func(id int) (string, error) {
			if id == 9 {
				return "proxy-key", nil
			}
			return "", nodepool.ErrNoNodeKey
		},
		pooled: func() []*nodepool.Node {
			return []*nodepool.Node{
				{ID: 4, Type: nodepool.NodeTypeTranscode, URL: "http://new:8080", Capabilities: permits},
				{ID: 5, Type: nodepool.NodeTypeTranscode, URL: "http://old:8080", Capabilities: relayCapabilities("progressive_remux_relay_v1")},
			}
		},
		stored: func(_ context.Context, id int) (*nodepool.Node, error) {
			if id == 6 {
				return &nodepool.Node{ID: 6, Type: nodepool.NodeTypeTranscode, Capabilities: permits}, nil
			}
			return nil, nodepool.ErrNodeNotFound
		},
	}
	for nodeURL, want := range map[string]nodecontrol.RelayNode{
		"http://new:8080":      {ID: 4, Key: keys["http://new:8080"], Permits: true},
		"http://old:8080":      {ID: 5, Key: keys["http://old:8080"]},
		"http://disabled:8080": {ID: 6, Key: keys["http://disabled:8080"], Permits: true},
	} {
		got, ok := directory.TranscodeNodeAt(t.Context(), nodeURL)
		if !ok || got != want {
			t.Errorf("node at %s = %+v, %v; want %+v", nodeURL, got, ok, want)
		}
	}
	for _, nodeURL := range []string{"http://unknown:8080", "http://legacy:8080"} {
		if got, ok := directory.TranscodeNodeAt(t.Context(), nodeURL); ok {
			t.Errorf("node at %s = %+v, want none", nodeURL, got)
		}
	}
	if got, err := directory.ProxyKey(9); err != nil || got != "proxy-key" {
		t.Fatalf("proxy key = %q, %v", got, err)
	}
	if _, err := directory.ProxyKey(10); err == nil {
		t.Fatal("a proxy without a key got one")
	}
}

// The relay proof the authorize route mints is the one relay-permits checks,
// with the login it names read from the login sessions.
func TestRelayProofCheckerReadsTheAuthorizeRoutesProofs(t *testing.T) {
	proofs := proxyauth.NewRelayProofs(func() string { return proxyauthtest.Secret })
	proof, err := proofs.Mint(proxyauth.RelayProofClaims{
		ProxyID: proxyauthtest.ProxyID, PlaybackSessionID: proxyauthtest.SessionAllowed, TransportID: "transport-1",
		UserID: proxyauthtest.UserID, LoginSessionID: proxyauthtest.LoginValid, ExpiresAt: time.Now().Add(time.Minute).Unix(),
	})
	if err != nil {
		t.Fatal(err)
	}
	checker := relayProofChecker{proofs: proofs, logins: proxyauthtest.Logins{}}

	grant, err := checker.VerifyRelayProof(proof, proxyauthtest.ProxyID, proxyauthtest.SessionAllowed)
	want := nodecontrol.RelayGrant{TransportID: "transport-1", UserID: proxyauthtest.UserID, LoginSessionID: proxyauthtest.LoginValid}
	if err != nil || grant != want {
		t.Fatalf("grant = %+v, %v; want %+v", grant, err, want)
	}
	if _, err := checker.VerifyRelayProof(proof, proxyauthtest.OtherProxyID, proxyauthtest.SessionAllowed); !errors.Is(err, nodecontrol.ErrRelayProofScope) {
		t.Fatalf("another proxy's use of the proof: %v, want ErrRelayProofScope", err)
	}
	if _, err := checker.VerifyRelayProof(proof+"x", proxyauthtest.ProxyID, proxyauthtest.SessionAllowed); err == nil || errors.Is(err, nodecontrol.ErrRelayProofScope) {
		t.Fatalf("a changed proof: %v, want it not to verify", err)
	}

	for login, wantActive := range map[string]bool{proxyauthtest.LoginValid: true, proxyauthtest.LoginRevoked: false} {
		if active, err := checker.LoginActive(t.Context(), proxyauthtest.UserID, login); err != nil || active != wantActive {
			t.Errorf("login %s active = %v, %v; want %v", login, active, err, wantActive)
		}
	}
	if _, err := checker.LoginActive(t.Context(), proxyauthtest.UserID, proxyauthtest.LoginStoreDown); err == nil {
		t.Fatal("an unreadable login store read as an answer")
	}
}

// A node is down for relay-permits when the pool's last health check marked
// it so, or when this server's own check of it fails now. The check is made
// once per node for a few seconds, however often a proxy reports the node.
func TestRelayNodeDirectoryConfirmsANodeIsDown(t *testing.T) {
	var checks atomic.Int32
	answering := map[string]bool{"http://gpu-up:8080": true}
	health := newRelayNodeHealth(func(_ context.Context, nodeURL string) bool {
		checks.Add(1)
		return answering[nodeURL]
	})
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	health.now = func() time.Time { return now }
	directory := relayNodeDirectory{
		pooled: func() []*nodepool.Node {
			return []*nodepool.Node{{ID: 1, URL: "http://gpu-sick:8080", Healthy: false}, {ID: 2, URL: "http://gpu-up:8080", Healthy: true}}
		},
		health: health,
	}
	ctx := t.Context()
	if !directory.Unreachable(ctx, "http://gpu-sick:8080/") || checks.Load() != 0 {
		t.Fatalf("a node the pool marks unhealthy: not down, or checked again (%d checks)", checks.Load())
	}
	for range 3 {
		if directory.Unreachable(ctx, "http://gpu-up:8080") {
			t.Fatal("a node that answers its health check is down")
		}
		if !directory.Unreachable(ctx, "http://gpu-gone:8080") {
			t.Fatal("a node that does not answer is not down")
		}
	}
	if n := checks.Load(); n != 2 {
		t.Fatalf("%d health checks for six reports about two nodes, want one each", n)
	}
	now = now.Add(relayHealthReuse)
	directory.Unreachable(ctx, "http://gpu-up:8080")
	if n := checks.Load(); n != 3 {
		t.Fatalf("%d health checks after the answer aged out, want a new one", n)
	}
}
