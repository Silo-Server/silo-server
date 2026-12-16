package proxy

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Silo-Server/silo-server/internal/nodeauth/nodeauthtest"
	"github.com/Silo-Server/silo-server/internal/nodepool"
)

// ownKeys is a proxy's view of its own node key: loaded is what its registry
// last read, stored what a reload would find.
type ownKeys struct {
	nodeID         int
	loaded, stored string
	reloads        int
}

func (k *ownKeys) LoadedProxyKey(nodeID int) string {
	if nodeID != k.nodeID {
		return ""
	}
	return k.loaded
}

func (k *ownKeys) ReloadProxyKey(nodeID int) string {
	k.reloads++
	if nodeID != k.nodeID {
		return ""
	}
	k.loaded = k.stored
	return k.loaded
}

func testNodeKey(t *testing.T, nodeID int) string {
	t.Helper()
	key, err := nodepool.GenerateNodeKey(nodeID)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

// A proxy that has been issued a key accepts an admin request an API server
// signed with that key, and still one signed with the shared secret: API
// servers do not learn of the key at the same moment. Another node's key is
// refused, and the proxy's own key is never accepted as a bearer.
func TestProxyAdminRoutesAcceptTheProxysOwnKey(t *testing.T) {
	const secret = "proxy-admin-secret"
	own, other := testNodeKey(t, 11), testNodeKey(t, 12)
	server := newCapabilityProxyServer(t, secret)
	server.nodeRowID = func() (int, bool) { return 11, true }
	keys := &ownKeys{nodeID: 11, loaded: own, stored: own}
	server.SetOwnNodeKeys(keys)
	signedWith := func(key string) int {
		r := httptest.NewRequest(http.MethodGet, "/status", nil)
		nodeauthtest.Sign(t, r, key)
		recorder := httptest.NewRecorder()
		server.Handler().ServeHTTP(recorder, r)
		return recorder.Code
	}

	if code := signedWith(own); code != http.StatusOK {
		t.Fatalf("signed with the proxy's own key: %d, want 200", code)
	}
	if code := signedWith(secret); code != http.StatusOK {
		t.Fatalf("signed with the shared secret: %d, want 200", code)
	}
	if keys.reloads != 0 {
		t.Fatalf("a request signed with a key the proxy holds reloaded its keys %d times", keys.reloads)
	}
	if code := signedWith(other); code != http.StatusUnauthorized {
		t.Fatalf("signed with another node's key: %d, want 401", code)
	}
	bearer := httptest.NewRequest(http.MethodGet, "/status", nil)
	bearer.Header.Set("Authorization", "Bearer "+own)
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, bearer)
	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("the proxy's own key as a bearer: %d, want 401", recorder.Code)
	}

	// The key is rotated: the API server that issued the new one signs with
	// it before this proxy's periodic reload. The proxy reloads for that
	// request, and the replaced key stops working.
	rotated := testNodeKey(t, 11)
	keys.stored = rotated
	if code := signedWith(rotated); code != http.StatusOK {
		t.Fatalf("signed with a key issued since the last reload: %d, want 200", code)
	}
	if code := signedWith(own); code != http.StatusUnauthorized {
		t.Fatalf("signed with the replaced key: %d, want 401", code)
	}
}

// A proxy with no key of its own verifies exactly as before proxies took
// keys: the shared secret passes without a key reload, a request with no
// signature is refused without one, and its health answer still says it can
// verify with a key, which is what lets the API issue it one. It says so only
// while it knows which row is its own: a proxy that has not found its row
// cannot look a key up, and the API must not issue it one.
func TestProxyWithoutAKeyVerifiesWithTheSharedSecret(t *testing.T) {
	const secret = "proxy-admin-secret"
	server := newCapabilityProxyServer(t, secret)
	server.nodeRowID = func() (int, bool) { return 11, true }
	keys := &ownKeys{nodeID: 11}
	server.SetOwnNodeKeys(keys)
	serve := func(r *http.Request) *httptest.ResponseRecorder {
		recorder := httptest.NewRecorder()
		server.Handler().ServeHTTP(recorder, r)
		return recorder
	}

	signed := httptest.NewRequest(http.MethodGet, "/status", nil)
	nodeauthtest.Sign(t, signed, secret)
	if code := serve(signed).Code; code != http.StatusOK {
		t.Fatalf("signed with the shared secret: %d, want 200", code)
	}
	if code := serve(httptest.NewRequest(http.MethodGet, "/status", nil)).Code; code != http.StatusUnauthorized {
		t.Fatalf("unsigned request: %d, want 401", code)
	}
	if keys.reloads != 0 {
		t.Fatalf("requests that need no key reloaded the proxy's keys %d times", keys.reloads)
	}

	var health struct {
		NodeKeyAuth bool `json:"node_key_auth"`
	}
	if err := json.Unmarshal(serve(httptest.NewRequest(http.MethodGet, "/api/v1/health", nil)).Body.Bytes(), &health); err != nil || !health.NodeKeyAuth {
		t.Fatalf("health node_key_auth = %v, %v; want true once the proxy can read its own key", health.NodeKeyAuth, err)
	}

	server.nodeRowID = func() (int, bool) { return 0, false }
	health.NodeKeyAuth = false
	if err := json.Unmarshal(serve(httptest.NewRequest(http.MethodGet, "/api/v1/health", nil)).Body.Bytes(), &health); err != nil || health.NodeKeyAuth {
		t.Fatalf("health node_key_auth = %v, %v; want it absent while the proxy does not know its own row", health.NodeKeyAuth, err)
	}
}

// A proxy that holds no shared secret accepts its own key and nothing else.
func TestProxyAdminAuthWithoutASharedSecret(t *testing.T) {
	own := testNodeKey(t, 11)
	auth := adminAuth{
		sharedSecret: func() string { return "" },
		nodeRowID:    func() (int, bool) { return 11, true },
		ownKeys:      &ownKeys{nodeID: 11, loaded: own, stored: own},
	}
	signedWith := func(key string) error {
		r := httptest.NewRequest(http.MethodGet, "/status", nil)
		nodeauthtest.Sign(t, r, key)
		return auth.VerifyAdmin(r)
	}
	if err := signedWith(own); err != nil {
		t.Fatalf("signed with the proxy's own key: %v", err)
	}
	if err := signedWith("a-shared-secret"); err == nil {
		t.Fatal("a proxy without the shared secret accepted a request signed with one")
	}
}

// The proxy's admin routes admit only signed requests, plus the previous
// release's bearer while a deployment upgrades.
func TestProxyAdminRoutesRequireASignature(t *testing.T) {
	const secret = "proxy-admin-secret"
	server := newCapabilityProxyServer(t, secret)
	status := func(r *http.Request) int {
		recorder := httptest.NewRecorder()
		server.Handler().ServeHTTP(recorder, r)
		return recorder.Code
	}

	signed := httptest.NewRequest(http.MethodGet, "/status", nil)
	nodeauthtest.Sign(t, signed, secret)
	if code := status(signed); code != http.StatusOK {
		t.Fatalf("signed request: status %d, want 200", code)
	}
	if code := status(httptest.NewRequest(http.MethodGet, "/status", nil)); code != http.StatusUnauthorized {
		t.Fatalf("unsigned request: status %d, want 401", code)
	}
	wrong := httptest.NewRequest(http.MethodGet, "/status", nil)
	wrong.Header.Set("Authorization", "Bearer not-the-secret")
	if code := status(wrong); code != http.StatusUnauthorized {
		t.Fatalf("wrong bearer: status %d, want 401", code)
	}

	// Remove with the legacy bearer in nodeauth.Verify.
	legacy := httptest.NewRequest(http.MethodGet, "/status", nil)
	legacy.Header.Set("Authorization", "Bearer "+secret)
	if code := status(legacy); code != http.StatusOK {
		t.Fatalf("legacy bearer during the upgrade window: status %d, want 200", code)
	}
}

// Both capability routes run ffmpeg, so they must stay inside the signed admin
// group; the test above only reaches the middleware through /status.
func TestProxyCapabilityRoutesRequireBearer(t *testing.T) {
	server := newCapabilityProxyServer(t, "capability-secret")
	for _, route := range []struct{ method, path string }{
		{http.MethodGet, "/hw-capabilities"},
		{http.MethodPost, "/admin/reprobe-capabilities"},
	} {
		if recorder := serveProxy(t, server, route.method, route.path, ""); recorder.Code != http.StatusUnauthorized {
			t.Fatalf("%s %s status = %d, want 401 without a bearer token", route.method, route.path, recorder.Code)
		}
	}
}
