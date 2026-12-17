package proxy

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/streamtoken"
)

// advertisesEd25519 reads the served capability report.
func advertisesEd25519(t *testing.T, server *Server, secret string) bool {
	t.Helper()
	return slices.Contains(fetchProxyCapabilities(t, server, secret).TransportFeatures, playback.TransportFeatureStreamTokenEd25519V1)
}

// The core mints a proxy's tokens in the format the proxy's stored report
// names. So a proxy advertises stream_token_ed25519_v1 only once the Ed25519
// verifier is installed, the core has published a key, and the proxy knows
// its row: a database or shadow proxy, which verifies with the shared secret,
// never does, and neither does a replaced verifier. The health hash moves
// when the keys arrive, so the core refetches the report without waiting for
// the next scheduled snapshot.
func TestProxyAdvertisesEd25519TokensOnlyWithTheVerifierAndKeys(t *testing.T) {
	const secret = "capability-secret"
	public, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	database := newCapabilityProxyServer(t, secret)
	database.nodeRowID = func() (int, bool) { return 11, true }
	if advertisesEd25519(t, database, secret) || database.VerifiesEd25519Tokens() {
		t.Fatal("a proxy that verifies with the shared secret advertises Ed25519 tokens")
	}

	server := newCapabilityProxyServer(t, secret)
	var keys atomic.Pointer[streamtoken.KeySet]
	keySet := func() streamtoken.KeySet {
		if set := keys.Load(); set != nil {
			return *set
		}
		return nil
	}
	rowKnown := atomic.Bool{}
	server.nodeRowID = func() (int, bool) { return 11, rowKnown.Load() }
	server.SetEd25519TokenVerifier(streamtoken.NewProxyVerifier(keySet, server.currentNodeRowID, func() string { return "node-key" }), keySet)

	rowKnown.Store(true)
	if advertisesEd25519(t, server, secret) {
		t.Fatal("advertised before the core published a key")
	}
	server.refreshCapabilitySnapshot(context.Background())
	withoutKeys := decodeProxyHealth(t, server).CapabilitiesHash

	keys.Store(&streamtoken.KeySet{{ID: "st1-0123456789abcdef0123456789abcdef", Key: public}})
	// What the configuration follower calls when the proxy section changes.
	server.RefreshCapabilitySnapshot(context.Background())
	if got := decodeProxyHealth(t, server).CapabilitiesHash; got == "" || got == withoutKeys {
		t.Fatalf("health hash %q did not move when the keys arrived (was %q)", got, withoutKeys)
	}
	if !advertisesEd25519(t, server, secret) || !server.VerifiesEd25519Tokens() {
		t.Fatal("not advertised with the verifier installed, a key and a known row")
	}

	rowKnown.Store(false)
	if advertisesEd25519(t, server, secret) {
		t.Fatal("advertised by a proxy that does not know which row its tokens must name")
	}
	rowKnown.Store(true)

	// Any other verifier takes the advertisement with it.
	server.SetTokenVerifier(streamtoken.NewHMAC(func() string { return secret }))
	if advertisesEd25519(t, server, secret) {
		t.Fatal("still advertised after the Ed25519 verifier was replaced")
	}
}

// Health names the control plane, and never the node control protocol
// version: that field is how the macOS installer and the health sweep
// recognize a transcode node, so a proxy that works from its key and speaks
// that protocol must not carry it. The signed /status adds the state.
func TestProxyHealthNamesTheControlPlaneAndNoNodeControlVersion(t *testing.T) {
	const secret = "capability-secret"
	for _, tc := range []struct {
		name   string
		status func() ControlStatus
		want   string
	}{
		{name: "nothing wired"},
		{name: "database", status: func() ControlStatus { return ControlStatus{Control: ControlDatabase} }, want: "database"},
		{name: "shadow", status: func() ControlStatus { return ControlStatus{Control: ControlShadow, Shadow: &ShadowStatus{NodeID: 11}} }, want: "shadow"},
		{name: "core", status: func() ControlStatus {
			return ControlStatus{Control: ControlCore, Core: &CoreStatus{NodeID: 11, Relays: "unavailable"}}
		}, want: "core"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := newCapabilityProxyServer(t, secret)
			if tc.status != nil {
				server.SetControlStatus(tc.status)
			}
			recorder := httptest.NewRecorder()
			server.Handler().ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/v1/health", nil))
			var health map[string]json.RawMessage
			if err := json.Unmarshal(recorder.Body.Bytes(), &health); err != nil {
				t.Fatal(err)
			}
			if _, present := health["node_control_version"]; present {
				t.Fatalf("proxy health carries node_control_version: %s", recorder.Body.String())
			}
			control, present := health["control"]
			if present != (tc.want != "") || (present && string(control) != `"`+tc.want+`"`) {
				t.Fatalf("health control = %s (present %v), want %q", control, present, tc.want)
			}
			for _, private := range []string{"core", "shadow"} {
				if _, leaked := health[private]; leaked {
					t.Fatalf("unsigned health carries the %s state: %s", private, recorder.Body.String())
				}
			}

			var status statusResponse
			body := serveProxy(t, server, http.MethodGet, "/status", secret).Body.Bytes()
			if err := json.Unmarshal(body, &status); err != nil {
				t.Fatal(err)
			}
			if status.Control != tc.want || (status.Core != nil) != (tc.want == ControlCore) || (status.Shadow != nil) != (tc.want == ControlShadow) {
				t.Fatalf("status = %s, want control %q with its own state only", body, tc.want)
			}
		})
	}
}
