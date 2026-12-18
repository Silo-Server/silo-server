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
	"github.com/Silo-Server/silo-server/internal/streamtoken"
)

const (
	tokenTestSecret = "shared-secret-for-hs256-stream-tokens"
	tokenTestPath   = "/media/movies/Film (2001)/Film.mkv"
)

// The nodes every test mints for.
var (
	// keyedProxyA and keyedProxyB hold a node key each.
	keyedProxyA = &nodepool.Node{ID: 7, Type: nodepool.NodeTypeProxy, URL: "http://proxy-a:8090"}
	keyedProxyB = &nodepool.Node{ID: 8, Type: nodepool.NodeTypeProxy, URL: "http://proxy-b:8090"}
	// keylessProxy has not been issued a key.
	keylessProxy = &nodepool.Node{ID: 10, Type: nodepool.NodeTypeProxy, URL: "http://proxy-d:8090"}
)

var tokenTestNodeKeys = map[int]string{7: "snk1_7_proxy-a-node-key", 8: "snk1_8_proxy-b-node-key"}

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

// The format follows where the token is presented: Ed25519 for every proxy,
// HS256 for media this server serves itself. A proxy that has no key gets no
// token at all.
func TestTokenFormatFollowsWhoServesTheMedia(t *testing.T) {
	tokens, keys := newTestStreamTokens(t)
	signingKID, _, _ := keys.Signing()
	for _, proxy := range []*nodepool.Node{keyedProxyA, keyedProxyB} {
		token, err := tokens.SignForProxy(proxy, proxyPlaybackClaims(proxy.ID), time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		header, payload := tokenParts(t, token)
		if _, inClear := payload["path"]; inClear {
			t.Fatal("the media path is in the clear")
		}
		if header["alg"] != "EdDSA" || header["kid"] != signingKID || payload["spath2"] == nil || payload["spath"] != nil || int(payload["renid"].(float64)) != proxy.ID {
			t.Fatalf("proxy %d: header %v payload %v, want EdDSA with kid %s, spath2 and renid", proxy.ID, header, payload, signingKID)
		}
		if claims, err := tokens.Verify(token); err != nil || claims.MediaPath != tokenTestPath {
			t.Fatalf("the core does not verify its own token: %v", err)
		}
		if _, err := streamtoken.Verify(token, tokenTestSecret); err == nil {
			t.Fatal("the shared secret verifies an Ed25519 token")
		}
		own, err := proxyVerifier(tokens, proxy.ID, tokenTestNodeKeys[proxy.ID]).Verify(token)
		if err != nil || own.MediaPath != tokenTestPath {
			t.Fatalf("the proxy it names does not verify it: %v", err)
		}
	}

	local, err := tokens.SignForProxy(nil, proxyPlaybackClaims(0), time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	header, payload := tokenParts(t, local)
	if _, has := header["kid"]; has || header["alg"] != "HS256" || payload["spath"] == nil || payload["spath2"] != nil {
		t.Fatalf("this server's own token: header %v payload %v, want HS256 with spath", header, payload)
	}
	if claims, err := tokens.Verify(local); err != nil || claims.MediaPath != tokenTestPath {
		t.Fatalf("the core does not verify its own HS256 token: %v", err)
	}
	if _, err := proxyVerifier(tokens, keyedProxyA.ID, tokenTestNodeKeys[keyedProxyA.ID]).Verify(local); err == nil {
		t.Fatal("a proxy verifies an HS256 token")
	}

	if token, err := tokens.SignForProxy(keylessProxy, proxyPlaybackClaims(keylessProxy.ID), time.Hour); !errors.Is(err, streamtoken.ErrNoProxyKey) || token != "" {
		t.Fatalf("a proxy without a key = %q, %v, want ErrNoProxyKey and no token", token, err)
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
	if token, err := none.SignForProxy(nil, proxyPlaybackClaims(0), time.Hour); err != nil || token == "" {
		t.Fatalf("this server's own token needs no signing keys: %v", err)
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
}

func mustSigningKeys(t testing.TB) *StreamSigningKeys {
	t.Helper()
	keys, err := newStreamSigningKeys(nil, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return keys
}

// Download and probe tokens name their proxy in pxnid, and in renid too, the
// claim the Ed25519 format reads; claims that name another proxy are
// refused.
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
	if none.PublicKeys() != nil {
		t.Fatal("a nil service claims keys")
	}
	if token, err := none.SignForProxy(keyedProxyA, proxyPlaybackClaims(keyedProxyA.ID), time.Hour); err == nil || token != "" {
		t.Fatalf("a nil service minted %q for a proxy", token)
	}
}
