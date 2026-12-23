package nodeauth

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const testNodeKey = "snk1_7_bm9kZS1rZXktZm9yLXRlc3RzLW9ubHktMzItYnl0ZXM"

// testKeys is a NodeKeys over a fixed map. reloaded, when set, is the map a
// reload switches to; reloads counts ReloadNodeKey calls.
type testKeys struct {
	keys, reloaded map[int]string
	reloads        *int
}

func testKeyFor(keys map[int]string) testKeys { return testKeys{keys: keys} }

func (k testKeys) NodeKey(id int) (string, error) {
	if key, ok := k.keys[id]; ok {
		return key, nil
	}
	return "", errors.New("unknown node")
}

func (k testKeys) ReloadNodeKey(id int) (string, error) {
	if k.reloads != nil {
		*k.reloads++
	}
	if k.reloaded != nil {
		k.keys = k.reloaded
	}
	return k.NodeKey(id)
}

// nodeSignedServerRequest signs a request as node 7 to a core at coreURL, then
// rebuilds it the way the core receives it.
func nodeSignedServerRequest(t *testing.T, method, coreURL, target string, body []byte, signedAt time.Time) *http.Request {
	t.Helper()
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	client, err := http.NewRequest(method, target, reader)
	if err != nil {
		t.Fatal(err)
	}
	if err := signToCore(client, coreURL, 7, testNodeKey, signedAt); err != nil {
		t.Fatalf("sign: %v", err)
	}
	server := httptest.NewRequest(method, client.URL.RequestURI(), bytes.NewReader(body))
	server.Header.Set("Authorization", client.Header.Get("Authorization"))
	return server
}

// A request captured in one direction must never verify in the other, even
// though both directions use the same input key for a transcode node.
func TestSignatureDirectionsDoNotCrossVerify(t *testing.T) {
	keys := testKeyFor(map[int]string{7: testNodeKey})

	// Core to node, replayed at the core as if the node had sent it.
	coreSigned := signedRequestWithKey(t, testNodeKey)
	params := strings.TrimPrefix(coreSigned.Header.Get("Authorization"), Scheme+" ")
	coreSigned.Header.Set("Authorization", Scheme+" n=7,"+params)
	if _, err := verifyFromNode(coreSigned, keys, testNow); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("core-to-node signature verified as node-to-core: %v", err)
	}

	// Node to core, replayed at the node.
	nodeSigned := nodeSignedServerRequest(t, http.MethodGet, "http://node.test", "http://node.test/status", nil, testNow)
	if err := verifySignedAt(nodeSigned, testNodeKey, testNow); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("node-to-core signature verified as core-to-node: %v", err)
	}
	if err := verifySignedAt(nodeSigned, testNodeKey, testNow); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("node-to-core signature passed VerifySigned: %v", err)
	}
}

func signedRequestWithKey(t *testing.T, key string) *http.Request {
	t.Helper()
	client, err := http.NewRequest(http.MethodGet, "http://node.test/status", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := sign(client, "http://node.test", key, testNow); err != nil {
		t.Fatal(err)
	}
	if err := verifySignedAt(httptestRequestFrom(client), key, testNow); err != nil {
		t.Fatalf("control: core-to-node signature does not verify: %v", err)
	}
	return httptestRequestFrom(client)
}

func httptestRequestFrom(client *http.Request) *http.Request {
	server := httptest.NewRequest(client.Method, client.URL.RequestURI(), nil)
	server.Header.Set("Authorization", client.Header.Get("Authorization"))
	return server
}

func TestVerifyFromNodeRejectsBadRequests(t *testing.T) {
	keys := testKeyFor(map[int]string{7: testNodeKey, 8: "snk1_8_other-node-key"})
	fresh := func() *http.Request {
		return nodeSignedServerRequest(t, http.MethodPost, "http://core.test", "http://core.test/api/internal/nodes/self/report", []byte(`{"seq":1}`), testNow)
	}

	for name, mutate := range map[string]func(*http.Request){
		"unsigned": func(r *http.Request) { r.Header.Del("Authorization") },
		"bearer":   func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+testNodeKey) },
		"no node": func(r *http.Request) {
			r.Header.Set("Authorization", strings.Replace(r.Header.Get("Authorization"), "n=7,", "", 1))
		},
		"unknown node": func(r *http.Request) {
			r.Header.Set("Authorization", strings.Replace(r.Header.Get("Authorization"), "n=7,", "n=9,", 1))
		},
		"another node": func(r *http.Request) {
			r.Header.Set("Authorization", strings.Replace(r.Header.Get("Authorization"), "n=7,", "n=8,", 1))
		},
		"padded node": func(r *http.Request) {
			r.Header.Set("Authorization", strings.Replace(r.Header.Get("Authorization"), "n=7,", "n=07,", 1))
		},
		"other path":    func(r *http.Request) { r.URL.Path = "/api/internal/nodes/self/logs" },
		"added query":   func(r *http.Request) { r.URL.RawQuery = "x=1" },
		"other method":  func(r *http.Request) { r.Method = http.MethodPut },
		"altered body":  func(r *http.Request) { r.Body = io.NopCloser(strings.NewReader(`{"seq":2}`)) },
		"oversize body": func(r *http.Request) { r.ContentLength = maxBodyBytes + 1 },
	} {
		r := fresh()
		mutate(r)
		if id, err := verifyFromNode(r, keys, testNow); !errors.Is(err, ErrUnauthorized) || id != 0 {
			t.Errorf("%s: verifyFromNode = %d, %v; want ErrUnauthorized", name, id, err)
		}
	}

	// The same 30-second window as core-to-node requests.
	for _, offset := range []time.Duration{-31 * time.Second, 31 * time.Second} {
		r := nodeSignedServerRequest(t, http.MethodGet, "http://core.test", "http://core.test/api/internal/nodes/self/config", nil, testNow.Add(offset))
		if _, err := verifyFromNode(r, keys, testNow); !errors.Is(err, ErrUnauthorized) {
			t.Errorf("signed %s from now: %v, want ErrUnauthorized", offset, err)
		}
	}
	for _, offset := range []time.Duration{-30 * time.Second, 30 * time.Second} {
		r := nodeSignedServerRequest(t, http.MethodGet, "http://core.test", "http://core.test/api/internal/nodes/self/config", nil, testNow.Add(offset))
		if _, err := verifyFromNode(r, keys, testNow); err != nil {
			t.Errorf("signed %s from now: %v, want accepted", offset, err)
		}
	}
}

// A node verifying with its own key never accepts that key sent in clear.
func TestVerifySignedRefusesABearer(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/status", nil)
	r.Header.Set("Authorization", "Bearer "+testNodeKey)
	if err := VerifySigned(r, testNodeKey); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("VerifySigned accepted a bearer: %v", err)
	}
	if err := VerifySigned(r, ""); !errors.Is(err, ErrNoSecret) {
		t.Fatalf("VerifySigned without a key = %v, want ErrNoSecret", err)
	}
}

// A known node whose signature fails against the loaded key is checked once
// more after a reload: it may hold a key rotated since the last load.
func TestVerifyFromNodeRetriesOnceAfterAReload(t *testing.T) {
	r := nodeSignedServerRequest(t, http.MethodPost, "http://core.test", "http://core.test/api/internal/nodes/self/report", []byte(`{"seq":1}`), testNow)
	reloads := 0
	keys := testKeys{keys: map[int]string{7: "snk1_7_the-key-before-rotation"}, reloaded: map[int]string{7: testNodeKey}, reloads: &reloads}
	if id, err := verifyFromNode(r, keys, testNow); err != nil || id != 7 {
		t.Fatalf("verifyFromNode with a rotated key = %d, %v; want node 7 after a reload", id, err)
	}
	if reloads != 1 {
		t.Fatalf("reloaded %d times, want 1", reloads)
	}
	if body, _ := io.ReadAll(r.Body); string(body) != `{"seq":1}` {
		t.Fatalf("handler body = %q", body)
	}

	// A wrong key stays wrong after the one reload, and a matching key never
	// reloads.
	reloads = 0
	r = nodeSignedServerRequest(t, http.MethodGet, "http://core.test", "http://core.test/api/internal/nodes/self/config", nil, testNow)
	wrong := testKeys{keys: map[int]string{7: "snk1_7_wrong"}, reloads: &reloads}
	if _, err := verifyFromNode(r, wrong, testNow); !errors.Is(err, ErrUnauthorized) || reloads != 1 {
		t.Fatalf("wrong key: %v after %d reloads; want ErrUnauthorized after 1", err, reloads)
	}
	reloads = 0
	r = nodeSignedServerRequest(t, http.MethodGet, "http://core.test", "http://core.test/api/internal/nodes/self/config", nil, testNow)
	if _, err := verifyFromNode(r, testKeys{keys: map[int]string{7: testNodeKey}, reloads: &reloads}, testNow); err != nil || reloads != 0 {
		t.Fatalf("matching key: %v after %d reloads; want accepted without a reload", err, reloads)
	}
	// An unknown node never reloads: only a known node's key can have rotated.
	r = nodeSignedServerRequest(t, http.MethodGet, "http://core.test", "http://core.test/api/internal/nodes/self/config", nil, testNow)
	if _, err := verifyFromNode(r, testKeys{keys: map[int]string{}, reloads: &reloads}, testNow); !errors.Is(err, ErrUnauthorized) || reloads != 0 {
		t.Fatalf("unknown node: %v after %d reloads", err, reloads)
	}
}

// The node-to-core signature covers the source grant header, so a captured
// request cannot be replayed with another grant, with the grant removed, or
// with a grant added.
func TestNodeToCoreSignatureCoversTheSourceGrant(t *testing.T) {
	keys := testKeyFor(map[int]string{7: testNodeKey})
	signed := func(grant string) *http.Request {
		t.Helper()
		client, err := http.NewRequest(http.MethodGet, "http://core.test/api/internal/nodes/sources/abc", nil)
		if err != nil {
			t.Fatal(err)
		}
		if grant != "" {
			client.Header.Set(SourceGrantHeader, grant)
		}
		if err := signToCore(client, "http://core.test", 7, testNodeKey, testNow); err != nil {
			t.Fatal(err)
		}
		server := httptest.NewRequest(http.MethodGet, client.URL.RequestURI(), nil)
		server.Header = client.Header.Clone()
		return server
	}

	if _, err := verifyFromNode(signed("grant-a"), keys, testNow); err != nil {
		t.Fatalf("control: signed grant does not verify: %v", err)
	}
	for name, mutate := range map[string]func(*http.Request){
		"other grant":   func(r *http.Request) { r.Header.Set(SourceGrantHeader, "grant-b") },
		"grant removed": func(r *http.Request) { r.Header.Del(SourceGrantHeader) },
		"second grant":  func(r *http.Request) { r.Header.Add(SourceGrantHeader, "grant-b") },
	} {
		r := signed("grant-a")
		mutate(r)
		if _, err := verifyFromNode(r, keys, testNow); !errors.Is(err, ErrUnauthorized) {
			t.Errorf("%s: verifyFromNode = %v, want ErrUnauthorized", name, err)
		}
	}
	r := signed("")
	r.Header.Set(SourceGrantHeader, "grant-a")
	if _, err := verifyFromNode(r, keys, testNow); !errors.Is(err, ErrUnauthorized) {
		t.Errorf("grant added: verifyFromNode = %v, want ErrUnauthorized", err)
	}
}
