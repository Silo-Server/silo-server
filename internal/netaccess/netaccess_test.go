package netaccess

import (
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"
)

func TestMiddlewareValidTokenSetsPathAndStripsHeader(t *testing.T) {
	registry := NewRegistry()
	token, err := registry.Issue(7, "tailscale")
	if err != nil {
		t.Fatal(err)
	}
	var (
		gotPath   Path
		gotHeader []string
	)
	handler := Middleware(registry)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = PathFromContext(r.Context())
		gotHeader = r.Header.Values(IngressTokenHeader)
		w.WriteHeader(http.StatusNoContent)
	}))
	req := httptest.NewRequest(http.MethodGet, "/api/v2/system", nil)
	req.Header.Set(IngressTokenHeader, token)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204", rec.Code)
	}
	if gotPath.Provider != "tailscale" || gotPath.IsDefault() {
		t.Fatalf("path = %+v, want provider tailscale", gotPath)
	}
	if len(gotHeader) != 0 {
		t.Fatalf("ingress header reached the handler: %v", gotHeader)
	}
}

// peerThroughMiddleware sends one request through the middleware, checks
// that no peer header reached the handler, and answers the path it saw.
func peerThroughMiddleware(t *testing.T, registry *Registry, token string, peers ...string) Path {
	t.Helper()
	var (
		gotPath  Path
		gotPeers []string
	)
	handler := Middleware(registry)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = PathFromContext(r.Context())
		gotPeers = r.Header.Values(IngressPeerHeader)
		w.WriteHeader(http.StatusNoContent)
	}))
	req := httptest.NewRequest(http.MethodGet, "/api/v2/auth/providers", nil)
	if token != "" {
		req.Header.Set(IngressTokenHeader, token)
	}
	for _, peer := range peers {
		req.Header.Add(IngressPeerHeader, peer)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204", rec.Code)
	}
	if len(gotPeers) != 0 {
		t.Fatalf("peer header reached the handler: %v", gotPeers)
	}
	return gotPath
}

func TestMiddlewareRecordsPeerAndInstallationWithValidToken(t *testing.T) {
	registry := NewRegistry()
	token, err := registry.Issue(7, "tailscale")
	if err != nil {
		t.Fatal(err)
	}
	path := peerThroughMiddleware(t, registry, token, "100.101.102.103")
	want := Path{Provider: "tailscale", InstallationID: 7, Peer: netip.MustParseAddr("100.101.102.103")}
	if path != want {
		t.Fatalf("path = %+v, want %+v", path, want)
	}
	path = peerThroughMiddleware(t, registry, token, "fd7a:115c:a1e0::1")
	if path.Peer != netip.MustParseAddr("fd7a:115c:a1e0::1") {
		t.Fatalf("IPv6 peer = %v", path.Peer)
	}
	path = peerThroughMiddleware(t, registry, token, "::ffff:100.64.0.9")
	if path.Peer != netip.MustParseAddr("100.64.0.9") {
		t.Fatalf("IPv4-mapped peer = %v, want the IPv4 form", path.Peer)
	}
}

// A client on the LAN or public URL cannot name a peer: without a token the
// header is dropped unread, so the request carries no identity to look up.
func TestMiddlewareDropsPeerWithoutToken(t *testing.T) {
	path := peerThroughMiddleware(t, NewRegistry(), "", "100.101.102.103")
	if !path.IsDefault() || path.Peer.IsValid() || path.InstallationID != 0 {
		t.Fatalf("path = %+v, want the default path with no peer", path)
	}
}

// A provider that names no single valid IP leaves the request on its overlay
// path without a peer instead of failing it.
func TestMiddlewareIgnoresInvalidPeer(t *testing.T) {
	registry := NewRegistry()
	token, err := registry.Issue(7, "tailscale")
	if err != nil {
		t.Fatal(err)
	}
	for name, peers := range map[string][]string{
		"absent":    nil,
		"empty":     {""},
		"hostname":  {"laptop.tailnet.ts.net"},
		"with port": {"100.64.0.1:443"},
		"zone":      {"fe80::1%eth0"},
		"repeated":  {"100.64.0.1", "100.64.0.2"},
	} {
		t.Run(name, func(t *testing.T) {
			path := peerThroughMiddleware(t, registry, token, peers...)
			if path.Provider != "tailscale" || path.Peer.IsValid() {
				t.Fatalf("path = %+v, want the overlay path without a peer", path)
			}
		})
	}
}

func TestMiddlewareUnknownTokenIsForbidden(t *testing.T) {
	registry := NewRegistry()
	if _, err := registry.Issue(7, "tailscale"); err != nil {
		t.Fatal(err)
	}
	called := false
	handler := Middleware(registry)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { called = true }))
	for name, token := range map[string]string{
		"unknown": "not-a-token",
		"empty":   "",
	} {
		t.Run(name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			req.Header.Set(IngressTokenHeader, token)
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != http.StatusForbidden {
				t.Fatalf("status = %d, want 403", rec.Code)
			}
			if called {
				t.Fatal("handler ran for a rejected token")
			}
		})
	}
	t.Run("duplicate header", func(t *testing.T) {
		token, _ := registry.Issue(7, "tailscale")
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Header.Add(IngressTokenHeader, token)
		req.Header.Add(IngressTokenHeader, token)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden || called {
			t.Fatalf("duplicate header: status=%d called=%v", rec.Code, called)
		}
	})
	t.Run("revoked", func(t *testing.T) {
		token, _ := registry.Issue(7, "tailscale")
		if !registry.Revoke(7, token) {
			t.Fatal("current token not revoked")
		}
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Header.Set(IngressTokenHeader, token)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden || called {
			t.Fatalf("revoked token: status=%d called=%v", rec.Code, called)
		}
	})
}

func TestRegistryIssueRotatesAndRejectsInvalidInput(t *testing.T) {
	registry := NewRegistry()
	first, err := registry.Issue(3, "tailscale")
	if err != nil {
		t.Fatal(err)
	}
	second, err := registry.Issue(3, "tailscale")
	if err != nil {
		t.Fatal(err)
	}
	if first == second {
		t.Fatal("reissued token did not rotate")
	}
	if _, ok := registry.Lookup(first); ok {
		t.Fatal("stale token still resolves")
	}
	if registry.Revoke(3, first) {
		t.Fatal("stale token revoked the current one")
	}
	if _, ok := registry.Lookup(second); !ok {
		t.Fatal("current token lost to a stale revoke")
	}
	if ingress, ok := registry.Lookup(second); !ok || ingress.InstallationID != 3 || ingress.Provider != "tailscale" {
		t.Fatalf("lookup = %+v, %v", ingress, ok)
	}
	if got, ok := registry.IngressToken(3); !ok || got != second {
		t.Fatalf("IngressToken = %q, %v", got, ok)
	}
	if _, err := registry.Issue(-1, "tailscale"); err == nil {
		t.Fatal("negative installation id accepted")
	}
	if _, err := registry.Issue(4, ""); err == nil {
		t.Fatal("empty provider accepted")
	}
}

func TestStatusCacheConnectedOrigins(t *testing.T) {
	cache := NewStatusCache()
	if _, changed := cache.Report(Status{InstallationID: 1, Provider: "tailscale", State: StateConnecting}); !changed {
		t.Fatal("first report not a transition")
	}
	if got := cache.ConnectedOrigins(); len(got) != 0 {
		t.Fatalf("connecting provider leaked origins: %v", got)
	}
	previous, changed := cache.Report(Status{
		InstallationID: 1, Provider: "tailscale", State: StateConnected,
		Origin:    "https://Silo.tail1234.ts.net/",
		Listeners: []Listener{{Name: "api", Origin: "https://silo.tail1234.ts.net"}, {Name: "jellyfin", Origin: "https://silo.tail1234.ts.net:8096"}},
	})
	if !changed || previous.State != StateConnecting {
		t.Fatalf("transition: previous=%+v changed=%v", previous, changed)
	}
	cache.Report(Status{InstallationID: 2, Provider: "netbird", State: StateError, Origin: "https://broken.example"})
	got := cache.ConnectedOrigins()
	want := []string{"https://silo.tail1234.ts.net", "https://silo.tail1234.ts.net:8096"}
	if len(got) != len(want) {
		t.Fatalf("origins = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("origins = %v, want %v", got, want)
		}
	}
	cache.Forget(1)
	if got := cache.ConnectedOrigins(); len(got) != 0 {
		t.Fatalf("forgotten provider still listed: %v", got)
	}
}
