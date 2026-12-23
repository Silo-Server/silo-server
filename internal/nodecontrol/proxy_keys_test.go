package nodecontrol

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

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

// A proxy's document carries the public stream token keys, and a server
// that holds none answers 503 so the proxy keeps the document it has; a
// transcode node's document never carries them.
func TestProxyConfigPublishesOnlyPublicKeysAndPreservesExplicitZero(t *testing.T) {
	f := newControlFixture(t)
	proxyKey := f.addKeyedProxy(3, "edge-3")
	nodeKey := f.addNode(7, "gpu-7")
	var published streamtoken.KeySet
	f.server.opts.StreamTokenKeys = func() streamtoken.KeySet { return published }

	if got := f.serve(3, proxyKey, http.MethodGet, PathConfig, nil, nil); got.Code != http.StatusServiceUnavailable {
		t.Fatalf("a proxy document without keys: %d %s, want 503", got.Code, got.Body.String())
	}
	nodeBefore, _ := f.config(7, nodeKey)

	first := newEdKeys(t, "st1-0123456789abcdef0123456789abcdef")
	published = first.set
	before, _ := f.config(3, proxyKey)
	section, err := json.Marshal(before.Proxy)
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"trusted_proxies":"","download":{"server_bandwidth_bps":0,"user_bandwidth_bps":0},"stream_token_keys":`; !strings.HasPrefix(string(section), want) {
		t.Fatalf("proxy section = %s, want it to start %s", section, want)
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

// A document read by a proxy refuses a private key in the key set.
func TestProxyConfigRefusesAPrivateKey(t *testing.T) {
	var read ProxyConfig
	withPrivate := `{"trusted_proxies":"","download":{"server_bandwidth_bps":0,"user_bandwidth_bps":0},` +
		`"stream_token_keys":{"keys":[{"kty":"OKP","crv":"Ed25519","kid":"k","x":"` + strings.Repeat("A", 43) + `","d":"` + strings.Repeat("A", 43) + `"}]}}`
	if err := json.Unmarshal([]byte(withPrivate), &read); err == nil {
		t.Fatal("a key set with a private key was read")
	}
}
