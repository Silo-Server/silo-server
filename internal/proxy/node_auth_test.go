package proxy

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Silo-Server/silo-server/internal/nodeauth/nodeauthtest"
	"github.com/Silo-Server/silo-server/internal/nodepool"
)

func testNodeKey(t *testing.T, nodeID int) string {
	t.Helper()
	key, err := nodepool.GenerateNodeKey(nodeID)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

// A proxy's admin routes accept a request an API server signed with the
// proxy's own node key and nothing else: another node's key, an unsigned
// request and the key sent as a bearer are refused, and health says the
// proxy verifies with its key. A proxy that was given no key refuses every
// admin request and does not say so.
func TestProxyAdminRoutesAcceptOnlyTheProxysOwnKey(t *testing.T) {
	own, other := testNodeKey(t, 11), testNodeKey(t, 12)
	server := newSecretProxy(testRuntime(), nil, "unused")
	server.SetOwnNodeKey(own)
	serve := func(r *http.Request) *httptest.ResponseRecorder {
		recorder := httptest.NewRecorder()
		server.Handler().ServeHTTP(recorder, r)
		return recorder
	}
	signedWith := func(key string) int {
		r := httptest.NewRequest(http.MethodGet, "/status", nil)
		nodeauthtest.Sign(t, r, key)
		return serve(r).Code
	}
	nodeKeyAuth := func() bool {
		var health struct {
			NodeKeyAuth bool `json:"node_key_auth"`
		}
		if err := json.Unmarshal(serve(httptest.NewRequest(http.MethodGet, "/api/v1/health", nil)).Body.Bytes(), &health); err != nil {
			t.Fatal(err)
		}
		return health.NodeKeyAuth
	}

	if code := signedWith(own); code != http.StatusOK {
		t.Fatalf("signed with the proxy's own key: %d, want 200", code)
	}
	if code := signedWith(other); code != http.StatusUnauthorized {
		t.Fatalf("signed with another node's key: %d, want 401", code)
	}
	if code := serve(httptest.NewRequest(http.MethodGet, "/status", nil)).Code; code != http.StatusUnauthorized {
		t.Fatalf("unsigned request: %d, want 401", code)
	}
	bearer := httptest.NewRequest(http.MethodGet, "/status", nil)
	bearer.Header.Set("Authorization", "Bearer "+own)
	if code := serve(bearer).Code; code != http.StatusUnauthorized {
		t.Fatalf("the proxy's own key as a bearer: %d, want 401", code)
	}
	if !nodeKeyAuth() {
		t.Fatal("health does not say node_key_auth for a proxy that holds its key")
	}

	server.SetOwnNodeKey("")
	if code := signedWith(own); code != http.StatusUnauthorized {
		t.Fatalf("a proxy without a key answered a signed request %d, want 401", code)
	}
	if nodeKeyAuth() {
		t.Fatal("health says node_key_auth for a proxy without a key")
	}
}

// Both capability routes run ffmpeg, so they must stay inside the signed admin
// group; the test above only reaches the middleware through /status.
func TestProxyCapabilityRoutesRequireBearer(t *testing.T) {
	server := newSecretProxy(testRuntime(), nil, "capability-secret")
	for _, route := range []struct{ method, path string }{
		{http.MethodGet, "/hw-capabilities"},
		{http.MethodPost, "/admin/reprobe-capabilities"},
	} {
		if recorder := serveProxy(t, server, route.method, route.path, ""); recorder.Code != http.StatusUnauthorized {
			t.Fatalf("%s %s status = %d, want 401 without a bearer token", route.method, route.path, recorder.Code)
		}
	}
}
