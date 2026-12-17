package nodecontrol

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/noderouting"
	"github.com/Silo-Server/silo-server/internal/streamtoken"
)

// edKeys is an Ed25519 stream token key with the public set a core publishes
// for it.
type edKeys struct {
	kid     string
	private ed25519.PrivateKey
	set     streamtoken.KeySet
}

func newEdKeys(t *testing.T, kid string) edKeys {
	t.Helper()
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return edKeys{kid: kid, private: private, set: streamtoken.KeySet{{ID: kid, Key: public}}}
}

// A proxy's document carries the public stream token keys once the
// deployment has some and nothing before that, so a proxy that works from the
// database keeps its revision until then; a transcode node's document never
// carries them.
func TestProxyConfigPublishesOnlyPublicKeysAndPreservesExplicitZero(t *testing.T) {
	f := newControlFixture(t)
	proxyKey := f.addKeyedProxy(3, "edge-3")
	nodeKey := f.addNode(7, "gpu-7")
	var published streamtoken.KeySet
	f.server.opts.StreamTokenKeys = func() streamtoken.KeySet { return published }

	before, _ := f.config(3, proxyKey)
	nodeBefore, _ := f.config(7, nodeKey)
	section, err := json.Marshal(before.Proxy)
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"trusted_proxies":"","download":{"server_bandwidth_bps":0,"user_bandwidth_bps":0}}`; string(section) != want {
		t.Fatalf("proxy section without keys = %s, want the section as it was before keys existed: %s", section, want)
	}

	keys := newEdKeys(t, "st1-00112233445566778899aabbccddeeff")
	retiring := newEdKeys(t, "st1-ffeeddccbbaa99887766554433221100")
	retiring.set[0].NotAfter = time.Unix(1_900_000_000, 0).UTC()
	published = append(retiring.set, keys.set...)

	after, etag := f.config(3, proxyKey)
	if after.Revision == before.Revision || etag != `"`+after.Revision+`"` || newNodeConfig(after.NodeConfigBody).Revision != after.Revision {
		t.Fatalf("revision %q (was %q), ETag %q: the keys did not move it, or it is not the hash of the body", after.Revision, before.Revision, etag)
	}
	got := after.Proxy.TokenKeys()
	if len(got) != 2 || got[0].ID != retiring.kid || !got[0].NotAfter.Equal(retiring.set[0].NotAfter) ||
		got[1].ID != keys.kid || !got[1].Key.Equal(keys.set[0].Key) || !got[1].NotAfter.IsZero() {
		t.Fatalf("document keys = %+v, want the published set", got)
	}
	body := f.serve(3, proxyKey, http.MethodGet, PathConfig, nil, nil).Body.Bytes()
	if !bytes.Contains(body, []byte(`"stream_token_keys":{"keys":[{"kty":"OKP","crv":"Ed25519","kid":"`+retiring.kid+`"`)) {
		t.Fatalf("the document does not carry the JWK set form: %s", body)
	}
	for _, private := range []ed25519.PrivateKey{keys.private, retiring.private} {
		seed := base64.RawURLEncoding.EncodeToString(private.Seed())
		if bytes.Contains(body, []byte(seed)) || bytes.Contains(body, []byte(`"d"`)) {
			t.Fatal("the document carries a private key")
		}
	}
	if nodeAfter, _ := f.config(7, nodeKey); nodeAfter.Revision != nodeBefore.Revision || nodeAfter.Proxy != nil {
		t.Fatalf("a transcode node's revision moved from %q to %q with the stream token keys", nodeBefore.Revision, nodeAfter.Revision)
	}

	// A set that cannot be encoded is no document: its revision would be the
	// hash of nothing.
	published = streamtoken.KeySet{{ID: keys.kid, Key: keys.set[0].Key[:16]}}
	if got := f.serve(3, proxyKey, http.MethodGet, PathConfig, nil, nil); got.Code != http.StatusServiceUnavailable {
		t.Fatalf("a malformed key set: %d %s, want 503", got.Code, got.Body.String())
	}

}

// The grant cache time and the sync interval: a document that does not carry
// one gives the default, and an explicit zero survives the wire.
func TestProxyConfigCacheAndSyncDefaults(t *testing.T) {
	f := newControlFixture(t)
	before, _ := f.config(3, f.addKeyedProxy(3, "edge-3"))
	var absent *ProxyConfig
	if absent.GrantCacheMS() != 2000 || absent.SyncMS() != 1000 || before.Proxy.GrantCacheMS() != 2000 || before.Proxy.SyncMS() != 1000 || absent.TokenKeys() != nil {
		t.Fatal("a document without the settings does not give the defaults")
	}
	strict, err := json.Marshal(ProxyConfig{GrantCacheMillis: new(0), SyncMillis: new(250)})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(strict, []byte(`"grant_cache_ms":0`)) || !bytes.Contains(strict, []byte(`"sync_ms":250`)) {
		t.Fatalf("an explicit zero was dropped: %s", strict)
	}
	var read ProxyConfig
	if err := json.Unmarshal(strict, &read); err != nil || read.GrantCacheMS() != 0 || read.SyncMS() != 250 {
		t.Fatalf("read back %d and %d (%v), want 0 and 250", read.GrantCacheMS(), read.SyncMS(), err)
	}
	if nonsense := (&ProxyConfig{GrantCacheMillis: new(-1), SyncMillis: new(0)}); nonsense.GrantCacheMS() != 2000 || nonsense.SyncMS() != 1000 {
		t.Fatal("a negative cache time or a zero sync interval is not read as the default")
	}
}

// A document read by a proxy refuses a private key in the key set.
func TestProxyConfigRefusesAPrivateKey(t *testing.T) {
	var read ProxyConfig
	withPrivate := `{"trusted_proxies":"","download":{"server_bandwidth_bps":0,"user_bandwidth_bps":0},` +
		`"stream_token_keys":{"keys":[{"kty":"OKP","crv":"Ed25519","kid":"k","x":"` + strings.Repeat("A", 43) + `","d":"` + strings.Repeat("A", 43) + `"}]}}`
	if err := json.Unmarshal([]byte(withPrivate), &read); err == nil {
		t.Fatal("a key set with a private key was read")
	}
}

// The generated schema shows the key set as the JWK object it is on the wire.
func TestStreamTokenKeysSchemaIsTheJWKSet(t *testing.T) {
	schema := StreamTokenKeys{}.Schema(nil)
	keys := schema.Properties["keys"]
	if schema.Type != "object" || keys == nil || keys.Type != "array" || keys.Items == nil {
		t.Fatalf("schema = %+v, want an object with a keys array", schema)
	}
	for _, member := range []string{"kty", "crv", "kid", "x", "not_after"} {
		if keys.Items.Properties[member] == nil {
			t.Errorf("schema has no %s", member)
		}
	}
	if keys.Items.Properties["d"] != nil {
		t.Error("schema names a private member")
	}
}

// A proxy that verifies Ed25519 tokens relays the client's token to the
// transcode node, and the node asks the core to resolve it: resolve verifies
// both formats, and opens an Ed25519 token's media path with the key of the
// proxy the token names.
func TestResolveVerifiesBothTokenFormats(t *testing.T) {
	const proxyID, otherProxyID = 20, 21
	proxyKeys := map[int]string{proxyID: "snk1_20_proxy-node-key"}
	keys := newEdKeys(t, "st1-00112233445566778899aabbccddeeff")
	proxyKey := func(id int) (string, error) {
		if key := proxyKeys[id]; key != "" {
			return key, nil
		}
		return "", errors.New("no such proxy")
	}
	signer, err := streamtoken.NewEd25519Signer(keys.kid, keys.private, func(id int) (string, error) {
		if id == otherProxyID {
			return "snk1_21_a-key-the-core-does-not-hold", nil
		}
		return proxyKey(id)
	})
	if err != nil {
		t.Fatal(err)
	}
	proxied := func(transportID string, egressProxy int) streamtoken.Claims {
		card := nativeCard("viewer-"+transportID, transportID)
		card.RoutingExecution, card.RoutingEgress, card.RoutingEgressNodeID = string(noderouting.ExecutionTranscode), string(noderouting.EgressProxy), egressProxy
		return card.ToClaims()
	}
	ed := func(claims streamtoken.Claims, with *streamtoken.Ed25519Signer) string {
		token, err := with.Sign(claims, time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		return token
	}
	forger := newEdKeys(t, keys.kid)
	forged, err := streamtoken.NewEd25519Signer(forger.kid, forger.private, proxyKey)
	if err != nil {
		t.Fatal(err)
	}

	core := newResolveCore(t, twoNodes, nil)
	edToken := ed(proxied("ed-1", proxyID), signer)

	// A core without the Ed25519 verifier resolves nothing from one.
	_, status, reason := core.resolve(nodeA, ResolvePurposeHLS, "ed-1", edToken)
	wantRefusal(t, status, reason, http.StatusNotFound, ResolveNotFound)

	core.server.opts.StreamTokens = streamtoken.NewCoreVerifier(
		streamtoken.NewHMAC(func() string { return resolveSecret }), func() streamtoken.KeySet { return keys.set }, proxyKey)

	resolution, status, reason := core.resolve(nodeA, ResolvePurposeHLS, "ed-1", edToken)
	if status != http.StatusOK || resolution.Recipe.InputPath != "/media/movie.mkv" || resolution.Recipe.RoutingEgressNodeID != proxyID || resolution.PlaybackSessionID != "viewer-ed-1" {
		t.Fatalf("Ed25519 token: %d %q %+v, want the recipe with its media path opened", status, reason, resolution)
	}
	resolution, status, reason = core.resolve(nodeA, ResolvePurposeHLS, "hs-1", signClaims(t, proxied("hs-1", proxyID), resolveSecret))
	if status != http.StatusOK || resolution.Recipe.InputPath != "/media/movie.mkv" {
		t.Fatalf("HS256 token: %d %q, want it resolved as before", status, reason)
	}

	for name, test := range map[string]struct {
		transport, token string
		node             int
		status           int
		reason           string
	}{
		// The recipe is still bound to the transcode node that asks.
		"another transcode node":          {"ed-1", edToken, nodeB, http.StatusForbidden, ResolveWrongRoute},
		"another transport":               {"ed-2", edToken, nodeA, http.StatusNotFound, ResolveNotFound},
		"a key outside the set":           {"ed-3", ed(proxied("ed-3", proxyID), forged), nodeA, http.StatusNotFound, ResolveNotFound},
		"a proxy whose key the core lost": {"ed-4", ed(proxied("ed-4", otherProxyID), signer), nodeA, http.StatusNotFound, ResolveNotFound},
		"HS256 with a wrong secret":       {"hs-2", signClaims(t, proxied("hs-2", proxyID), "wrong-secret"), nodeA, http.StatusNotFound, ResolveNotFound},
	} {
		t.Run(name, func(t *testing.T) {
			_, status, reason := core.resolve(test.node, ResolvePurposeHLS, test.transport, test.token)
			wantRefusal(t, status, reason, test.status, test.reason)
		})
	}

	// A denied session is denied in either format.
	core.deny["viewer-ed-5"] = true
	_, status, reason = core.resolve(nodeA, ResolvePurposeHLS, "ed-5", ed(proxied("ed-5", proxyID), signer))
	wantRefusal(t, status, reason, http.StatusGone, ResolveDenied)
}
