package auth

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/nodepool"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/streamtoken"
)

const (
	tokenTestSecret = "shared-secret-for-hs256-stream-tokens"
	tokenTestPath   = "/media/movies/Film (2001)/Film.mkv"
)

var ed25519Report = json.RawMessage(`{"transport_features":["progressive_remux_relay_v1","` + playback.TransportFeatureStreamTokenEd25519V1 + `"]}`)

// The mixed fleet every test mints for.
var (
	// keyedProxyA and keyedProxyB work from their own node key and say so.
	keyedProxyA = &nodepool.Node{ID: 7, Type: nodepool.NodeTypeProxy, URL: "http://proxy-a:8090", Capabilities: ed25519Report}
	keyedProxyB = &nodepool.Node{ID: 8, Type: nodepool.NodeTypeProxy, URL: "http://proxy-b:8090", Capabilities: ed25519Report}
	// shadowProxy holds a key but still verifies with the shared secret.
	shadowProxy = &nodepool.Node{ID: 9, Type: nodepool.NodeTypeProxy, URL: "http://proxy-c:8090",
		Capabilities: json.RawMessage(`{"transport_features":["progressive_remux_relay_v1"]}`)}
	// databaseProxy has no key; its report claims the feature all the same.
	databaseProxy = &nodepool.Node{ID: 10, Type: nodepool.NodeTypeProxy, URL: "http://proxy-d:8090", Capabilities: ed25519Report}
	// transcodeNode holds a key and is not a proxy.
	transcodeNode = &nodepool.Node{ID: 11, Type: nodepool.NodeTypeTranscode, URL: "http://node:8091", Capabilities: ed25519Report}
)

var tokenTestNodeKeys = map[int]string{7: "snk1_7_proxy-a-node-key", 8: "snk1_8_proxy-b-node-key", 9: "snk1_9_proxy-c-node-key"}

func tokenTestProxyKey(id int) (string, error) {
	if key := tokenTestNodeKeys[id]; key != "" {
		return key, nil
	}
	return "", nodepool.ErrNoNodeKey
}

// newTestStreamTokens returns a service that holds a fresh key set.
func newTestStreamTokens(t testing.TB) (*StreamTokens, *StreamSigningKeys) {
	t.Helper()
	tokens := NewStreamTokens(func() string { return tokenTestSecret }, tokenTestProxyKey)
	keys, err := newStreamSigningKeys(nil, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := tokens.SetKeys(keys); err != nil {
		t.Fatal(err)
	}
	return tokens, keys
}

func proxyPlaybackClaims(proxyID int) streamtoken.Claims {
	return streamtoken.Claims{
		SessionID: "session-1", MediaPath: tokenTestPath, PlayMethod: "direct", UserID: 3,
		RoutingWorkload: "direct_play", RoutingExecution: "none", RoutingEgress: "proxy", RoutingEgressNodeID: proxyID,
	}
}

// tokenParts decodes a token's header and payload without verifying it.
func tokenParts(t testing.TB, token string) (header, payload map[string]any) {
	t.Helper()
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		t.Fatalf("token has %d segments", len(parts))
	}
	for i, out := range []*map[string]any{&header, &payload} {
		raw, err := base64.RawURLEncoding.DecodeString(parts[i])
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(raw, out); err != nil {
			t.Fatal(err)
		}
	}
	return header, payload
}

// proxyVerifier is the verifier proxy id runs with the service's public keys
// and nodeKey as its own node key.
func proxyVerifier(tokens *StreamTokens, id int, nodeKey string) *streamtoken.ProxyVerifier {
	return streamtoken.NewProxyVerifier(tokens.PublicKeys, func() (int, bool) { return id, true }, func() string { return nodeKey })
}

// The format follows the proxy the token is for, by its row: Ed25519 only
// for a proxy that advertises it and has a node key, HS256 for everything
// else.
func TestMixedFleetMintsBySelectedProxyIdentity(t *testing.T) {
	tokens, keys := newTestStreamTokens(t)
	signingKID, _, _ := keys.Signing()
	stale := *keyedProxyA
	stale.AdvertisedCapabilitiesHash, stale.CapabilitiesHash = new("upgraded"), new("stored")
	cases := []struct {
		name string
		node *nodepool.Node
		alg  string
	}{
		{"keyed proxy that advertises it", keyedProxyA, "EdDSA"},
		{"a second keyed proxy", keyedProxyB, "EdDSA"},
		{"keyed proxy that does not advertise it", shadowProxy, "HS256"},
		{"advertising proxy without a key", databaseProxy, "HS256"},
		{"proxy whose stored report is out of date", &stale, "HS256"},
		{"transcode node", transcodeNode, "HS256"},
		{"this server", nil, "HS256"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			id := 0
			if tc.node != nil {
				id = tc.node.ID
			}
			if got := tokens.MintsEd25519For(tc.node); got != (tc.alg == "EdDSA") {
				t.Fatalf("MintsEd25519For = %v", got)
			}
			token, err := tokens.SignForProxy(tc.node, proxyPlaybackClaims(id), time.Hour)
			if err != nil {
				t.Fatal(err)
			}
			header, payload := tokenParts(t, token)
			if header["alg"] != tc.alg {
				t.Fatalf("alg = %v, want %s", header["alg"], tc.alg)
			}
			if _, inClear := payload["path"]; inClear {
				t.Fatal("the media path is in the clear")
			}
			claims, err := tokens.Verify(token)
			if err != nil || claims.MediaPath != tokenTestPath {
				t.Fatalf("the core does not verify its own token: %v", err)
			}
			if tc.alg == "HS256" {
				if _, has := header["kid"]; has || payload["spath"] == nil || payload["spath2"] != nil || payload["dprf"] != nil {
					t.Fatalf("an HS256 token carries Ed25519 parts: %v %v", header, payload)
				}
				if hs, err := streamtoken.Verify(token, tokenTestSecret); err != nil || hs.MediaPath != tokenTestPath {
					t.Fatalf("a shared-secret proxy does not verify it: %v", err)
				}
				return
			}
			if header["kid"] != signingKID || payload["spath2"] == nil || payload["spath"] != nil || int(payload["renid"].(float64)) != id {
				t.Fatalf("Ed25519 token header %v payload %v, want kid %s, spath2 and renid %d", header, payload, signingKID, id)
			}
			if _, err := streamtoken.Verify(token, tokenTestSecret); err == nil {
				t.Fatal("the shared secret verifies an Ed25519 token")
			}
			own, err := proxyVerifier(tokens, id, tokenTestNodeKeys[id]).Verify(token)
			if err != nil || own.MediaPath != tokenTestPath {
				t.Fatalf("the proxy it names does not verify it: %v", err)
			}
		})
	}
}

// A token for proxy A is of no use at proxy B: B refuses the binding, and B's
// node key does not open the path even where the binding is not checked.
func TestEd25519TokenForOneProxyFailsAtAnother(t *testing.T) {
	tokens, _ := newTestStreamTokens(t)
	token, err := tokens.SignForProxy(keyedProxyA, proxyPlaybackClaims(keyedProxyA.ID), time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := proxyVerifier(tokens, keyedProxyB.ID, tokenTestNodeKeys[keyedProxyB.ID]).Verify(token); !errors.Is(err, streamtoken.ErrProxyBinding) {
		t.Fatalf("proxy B = %v, want ErrProxyBinding", err)
	}
	// B answering to A's id still holds only B's key.
	if _, err := proxyVerifier(tokens, keyedProxyA.ID, tokenTestNodeKeys[keyedProxyB.ID]).Verify(token); err == nil {
		t.Fatal("proxy B's node key opened a path sealed for proxy A")
	}
	// A core that holds B's key under A's id, as after A's key was replaced.
	replaced := NewStreamTokens(func() string { return tokenTestSecret }, func(int) (string, error) { return tokenTestNodeKeys[keyedProxyB.ID], nil })
	replaced.keys.Store(tokens.keys.Load())
	if _, err := replaced.Verify(token); err == nil {
		t.Fatal("the core opened a path sealed with a node key it no longer holds")
	}
}

// A proxy that only verifies Ed25519 never gets an HS256 token because this
// server could not sign: the mint fails.
func TestEd25519MintNeverFallsBackToHS256(t *testing.T) {
	claims := proxyPlaybackClaims(keyedProxyA.ID)
	none := NewStreamTokens(func() string { return tokenTestSecret }, tokenTestProxyKey)
	if token, err := none.SignForProxy(keyedProxyA, claims, time.Hour); !errors.Is(err, streamtoken.ErrNoSigningKey) || token != "" {
		t.Fatalf("without keys = %q, %v, want ErrNoSigningKey", token, err)
	}
	if token, err := none.SignForProxy(shadowProxy, proxyPlaybackClaims(shadowProxy.ID), time.Hour); err != nil || token == "" {
		t.Fatalf("an HS256 proxy needs no keys: %v", err)
	}

	tokens := NewStreamTokens(func() string { return tokenTestSecret }, tokenTestProxyKey)
	read := time.Now()
	tokens.now = func() time.Time { return read }
	if err := tokens.SetKeys(mustSigningKeys(t)); err != nil {
		t.Fatal(err)
	}
	tokens.now = func() time.Time { return read.Add(StreamSigningIssuanceGrace + time.Second) }
	if token, err := tokens.SignForProxy(keyedProxyA, claims, time.Hour); !errors.Is(err, ErrStreamSigningKeysStale) || token != "" {
		t.Fatalf("with keys read too long ago = %q, %v, want ErrStreamSigningKeysStale", token, err)
	}
	tokens.now = func() time.Time { return read.Add(StreamSigningIssuanceGrace) }
	if _, err := tokens.SignForProxy(keyedProxyA, claims, time.Hour); err != nil {
		t.Fatalf("inside the grace: %v", err)
	}

	// Claims without a session or method cannot be an Ed25519 token.
	bare := claims
	bare.SessionID = ""
	if token, err := tokens.SignForProxy(keyedProxyA, bare, time.Hour); err == nil || token != "" {
		t.Fatalf("a token without a session = %q, %v", token, err)
	}
	// A proxy whose key the registry lost between the check and the seal.
	flaky := NewStreamTokens(func() string { return tokenTestSecret }, tokenTestProxyKey)
	calls := 0
	flaky.proxyKey = func(id int) (string, error) {
		if calls++; calls > 1 {
			return "", nodepool.ErrNoNodeKey
		}
		return tokenTestProxyKey(id)
	}
	if err := flaky.SetKeys(mustSigningKeys(t)); err != nil {
		t.Fatal(err)
	}
	if token, err := flaky.SignForProxy(keyedProxyA, claims, time.Hour); !errors.Is(err, streamtoken.ErrNoProxyKey) || token != "" {
		t.Fatalf("a key lost before the seal = %q, %v, want ErrNoProxyKey", token, err)
	}
}

func mustSigningKeys(t testing.TB) *StreamSigningKeys {
	t.Helper()
	keys, err := newStreamSigningKeys(nil, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return keys
}

// Download and probe tokens name their proxy in pxnid. For a proxy that
// verifies Ed25519 the token names it in renid too, the claim that format
// reads; claims that name another proxy are refused.
func TestEd25519ProbeAndDownloadBindCorrectProxy(t *testing.T) {
	tokens, _ := newTestStreamTokens(t)
	download := func(id int) streamtoken.Claims {
		return streamtoken.Claims{SessionID: "download-1", MediaPath: tokenTestPath, PlayMethod: streamtoken.PlayMethodDownload, UserID: 3, ProxyNodeID: id}
	}
	probe := func(id int) streamtoken.Claims {
		return streamtoken.Claims{SessionID: "probe-1", PlayMethod: streamtoken.PlayMethodBandwidthProbe, UserID: 3, ProbeDevice: "tv", ProxyNodeID: id}
	}
	for name, mint := range map[string]func(int) streamtoken.Claims{"download": download, "probe": probe} {
		t.Run(name, func(t *testing.T) {
			token, err := tokens.SignForProxy(keyedProxyA, mint(keyedProxyA.ID), 2*time.Minute)
			if err != nil {
				t.Fatal(err)
			}
			header, payload := tokenParts(t, token)
			if header["alg"] != "EdDSA" || int(payload["renid"].(float64)) != keyedProxyA.ID || int(payload["pxnid"].(float64)) != keyedProxyA.ID {
				t.Fatalf("header %v payload %v, want EdDSA bound to proxy %d in renid and pxnid", header, payload, keyedProxyA.ID)
			}
			if payload["dprf"] != nil {
				t.Fatal("a token that is not a playback session carries a delivery proof")
			}
			claims, err := proxyVerifier(tokens, keyedProxyA.ID, tokenTestNodeKeys[keyedProxyA.ID]).Verify(token)
			if err != nil || claims.ProxyNodeID != keyedProxyA.ID || claims.SessionID == "" {
				t.Fatalf("proxy A: %v", err)
			}
			if _, err := proxyVerifier(tokens, keyedProxyB.ID, tokenTestNodeKeys[keyedProxyB.ID]).Verify(token); err == nil {
				t.Fatal("proxy B verifies a token bound to proxy A")
			}
			// The planner's pick and the claims disagree.
			if token, err := tokens.SignForProxy(keyedProxyA, mint(keyedProxyB.ID), time.Minute); !errors.Is(err, ErrStreamTokenBinding) || token != "" {
				t.Fatalf("pxnid for another proxy = %q, %v, want ErrStreamTokenBinding", token, err)
			}
			wrong := mint(keyedProxyA.ID)
			wrong.RoutingEgressNodeID = keyedProxyB.ID
			if token, err := tokens.SignForProxy(keyedProxyA, wrong, time.Minute); !errors.Is(err, ErrStreamTokenBinding) || token != "" {
				t.Fatalf("renid for another proxy = %q, %v, want ErrStreamTokenBinding", token, err)
			}
			// The shared-secret token is what it was: pxnid and no renid.
			legacy, err := tokens.SignForProxy(shadowProxy, mint(shadowProxy.ID), time.Minute)
			if err != nil {
				t.Fatal(err)
			}
			header, payload = tokenParts(t, legacy)
			if header["alg"] != "HS256" || payload["renid"] != nil || int(payload["pxnid"].(float64)) != shadowProxy.ID {
				t.Fatalf("legacy header %v payload %v, want HS256 with pxnid alone", header, payload)
			}
		})
	}
}

// Every server accepts a token signed with the key a rotation replaced until
// that key's overlap ends, and a key published ahead of its activation.
func TestStreamTokensVerifyAcrossARotation(t *testing.T) {
	ctx := context.Background()
	store := &secretStore{}
	if _, err := EnsureStreamSigningKeys(ctx, store, time.Now().Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	signer := NewStreamTokens(func() string { return tokenTestSecret }, tokenTestProxyKey)
	lagging := NewStreamTokens(func() string { return tokenTestSecret }, tokenTestProxyKey)
	for _, service := range []*StreamTokens{signer, lagging} {
		if err := service.Refresh(ctx, store); err != nil {
			t.Fatal(err)
		}
	}
	claims := proxyPlaybackClaims(keyedProxyA.ID)
	before, err := signer.SignForProxy(keyedProxyA, claims, time.Hour)
	if err != nil {
		t.Fatal(err)
	}

	// Published: a server that read the set accepts tokens under the new key
	// before any server signs with it.
	if _, _, err := BeginStreamSigningRotation(ctx, store, time.Now().Add(-StreamSigningPublishLead)); err != nil {
		t.Fatal(err)
	}
	if err := lagging.Refresh(ctx, store); err != nil {
		t.Fatal(err)
	}
	if _, changed, err := AdvanceStreamSigningKeys(ctx, store, time.Now()); err != nil || !changed {
		t.Fatalf("activation: changed=%v err=%v", changed, err)
	}
	if err := signer.Refresh(ctx, store); err != nil {
		t.Fatal(err)
	}
	after, err := signer.SignForProxy(keyedProxyA, claims, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	oldHeader, _ := tokenParts(t, before)
	newHeader, _ := tokenParts(t, after)
	if oldHeader["kid"] == newHeader["kid"] {
		t.Fatal("the rotation did not change the signing key")
	}
	for name, service := range map[string]*StreamTokens{"the server that rotated": signer, "a server that only saw the key published": lagging} {
		for which, token := range map[string]string{"old": before, "new": after} {
			if _, err := service.Verify(token); err != nil {
				t.Errorf("%s refuses the %s key's token: %v", name, which, err)
			}
		}
	}
	if len(signer.PublicKeys()) != 2 || signer.PublicKeys()[0].NotAfter.IsZero() {
		t.Fatalf("public keys after the rotation = %+v, want the replaced key with a not_after and the new one", signer.PublicKeys())
	}

	// A deployment whose keys were removed mints none and verifies none.
	if err := signer.SetKeys(nil); err != nil {
		t.Fatal(err)
	}
	if signer.PublicKeys() != nil {
		t.Fatal("public keys remain after the set was removed")
	}
	if _, err := signer.Verify(after); err == nil {
		t.Fatal("a token verifies without any key")
	}
}

// A playback token for a keyed proxy carries the core's delivery proof for
// that proxy and session.
func TestEd25519PlaybackTokenCarriesADeliveryProof(t *testing.T) {
	tokens, _ := newTestStreamTokens(t)
	token, err := tokens.SignForProxy(keyedProxyA, proxyPlaybackClaims(keyedProxyA.ID), time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	claims, err := tokens.Verify(token)
	if err != nil || claims.DeliveryProof == "" {
		t.Fatalf("delivery proof = %q, %v", claims.DeliveryProof, err)
	}
	if err := tokens.VerifyDeliveryProof(claims.DeliveryProof, keyedProxyA.ID, claims.SessionID); err != nil {
		t.Fatalf("the proof does not verify for its proxy and session: %v", err)
	}
	if err := tokens.VerifyDeliveryProof(claims.DeliveryProof, keyedProxyB.ID, claims.SessionID); !errors.Is(err, streamtoken.ErrDeliveryProof) {
		t.Fatalf("another proxy = %v, want ErrDeliveryProof", err)
	}
	if err := tokens.VerifyDeliveryProof(claims.DeliveryProof, keyedProxyA.ID, "session-2"); !errors.Is(err, streamtoken.ErrDeliveryProof) {
		t.Fatalf("another session = %v, want ErrDeliveryProof", err)
	}
	tokens.now = func() time.Time { return time.Now().Add(time.Hour + time.Minute) }
	if err := tokens.VerifyDeliveryProof(claims.DeliveryProof, keyedProxyA.ID, claims.SessionID); !errors.Is(err, streamtoken.ErrDeliveryProof) {
		t.Fatalf("after the token's lifetime = %v, want ErrDeliveryProof", err)
	}
}

// The package helpers keep a caller without the service on the shared secret.
func TestStreamTokenHelpersWithoutTheService(t *testing.T) {
	token, err := SignStreamTokenFor(nil, tokenTestSecret, keyedProxyA, proxyPlaybackClaims(keyedProxyA.ID), time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if header, _ := tokenParts(t, token); header["alg"] != "HS256" {
		t.Fatalf("alg = %v, want HS256", header["alg"])
	}
	if claims, err := VerifyStreamToken(nil, tokenTestSecret, token); err != nil || claims.MediaPath != tokenTestPath {
		t.Fatalf("verify: %v", err)
	}
	var none *StreamTokens
	if _, err := none.Verify(token); err == nil {
		t.Fatal("a nil service verified a token")
	}
	if none.MintsEd25519For(keyedProxyA) || none.PublicKeys() != nil {
		t.Fatal("a nil service claims keys")
	}
}
