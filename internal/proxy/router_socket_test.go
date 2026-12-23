package proxy

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/clientip"
	"github.com/Silo-Server/silo-server/internal/nodesessions"
	"github.com/Silo-Server/silo-server/internal/streamtelemetry"
	"github.com/Silo-Server/silo-server/internal/streamtoken"
)

const socketProxyMedia = "0123456789abcdefghijklmnopqrstuvwxyz"

// newSocketProxyServer builds a proxy Server whose Handler() is mounted on a
// real listener, so the tests below exercise the assembled middleware chain
// (client IP resolution -> CORS -> egress metering) rather than a handler in
// isolation. That chain is the thing P0a changed; a handler-level test would
// bypass all of it.
func newSocketProxyServer(t *testing.T, secret string, resolver *clientip.Resolver) *Server {
	t.Helper()
	srv := newSecretProxy(testRuntime(), nodesessions.NewReportingTracker("http://proxy", "proxy", "proxy"), secret)
	srv.SetClientIPResolver(resolver)
	telemetryConfig := streamtelemetry.DefaultConfig("socket-proxy")
	telemetryConfig.Enabled = true
	registry := streamtelemetry.NewRegistry(telemetryConfig, streamtelemetry.NewLocalStore(), nil)
	srv.SetStreamTelemetry(registry)
	t.Cleanup(func() { _ = registry.Stop(context.Background()) })
	return srv
}

// signToken signs claims for a test request, failing the test on error.
func signToken(t *testing.T, claims streamtoken.Claims, secret string, ttl time.Duration) string {
	t.Helper()
	token, err := streamtoken.Sign(claims, secret, ttl)
	if err != nil {
		t.Fatal(err)
	}
	return token
}

func socketProxyMediaToken(t *testing.T, secret, path string) string {
	t.Helper()
	return signToken(t, streamtoken.Claims{
		SessionID:   "socket-proxy-1",
		MediaPath:   path,
		PlayMethod:  "direct",
		UserID:      7,
		ProfileID:   "profile-1",
		MediaFileID: 42,
	}, secret, time.Minute)
}

func writeSocketProxyMedia(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "movie.mp4")
	if err := os.WriteFile(path, []byte(socketProxyMedia), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// socketProxyResult is the fully-drained result of one request. The body is read
// and closed inside the helper so each case can assert on it directly.
type socketProxyResult struct {
	status int
	header http.Header
	body   string
}

func socketProxyRequest(t *testing.T, client *http.Client, method, url string, headers map[string]string) socketProxyResult {
	t.Helper()
	req, err := http.NewRequest(method, url, nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("%s %s: read body: %v", method, url, err)
	}
	return socketProxyResult{status: resp.StatusCode, header: resp.Header, body: string(body)}
}

func TestMountedProxyRouterAuthorizationAndTransfersOverSocket(t *testing.T) {
	const secret = "socket-proxy-auth-secret"
	path := writeSocketProxyMedia(t)
	tests := []struct {
		name          string
		claims        streamtoken.Claims
		signingSecret string
		routePrefix   string
		wantStatus    int
		wantSessions  int
		wantTransfers int
	}{
		{name: "wrong signature", claims: streamtoken.Claims{SessionID: "bad", MediaPath: path, PlayMethod: "direct"}, signingSecret: "wrong", routePrefix: "/stream/direct/", wantStatus: http.StatusUnauthorized},
		{name: "download transfer", claims: streamtoken.Claims{SessionID: "download", MediaPath: path, PlayMethod: streamtoken.PlayMethodDownload, UserID: 7, ProfileID: "profile-1", MediaFileID: 42}, signingSecret: secret, wantStatus: http.StatusOK, wantTransfers: 1},
		{name: "playback token rejected from download", claims: streamtoken.Claims{SessionID: "playback", MediaPath: path, PlayMethod: "direct"}, signingSecret: secret, wantStatus: http.StatusUnauthorized},
		{name: "invalid remote artifact rejected", claims: streamtoken.Claims{SessionID: "artifact", PlayMethod: streamtoken.PlayMethodDownload, DownloadArtifactID: "../bad", TranscodeNode: "http://127.0.0.1"}, signingSecret: secret, wantStatus: http.StatusUnauthorized},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			srv := newSocketProxyServer(t, secret, nil)
			server := httptest.NewServer(srv.Handler())
			t.Cleanup(server.Close)
			token := signToken(t, test.claims, test.signingSecret, time.Minute)
			routePrefix := test.routePrefix
			if routePrefix == "" {
				routePrefix = "/downloads/file/"
			}
			got := socketProxyRequest(t, server.Client(), http.MethodGet, server.URL+routePrefix+token, nil)
			if got.status != test.wantStatus {
				t.Fatalf("status = %d, want %d", got.status, test.wantStatus)
			}
			snapshot := srv.telemetry.Sweep()
			if len(snapshot.Sessions) != test.wantSessions || len(snapshot.Transfers) != test.wantTransfers {
				t.Fatalf("snapshot = %+v", snapshot)
			}
			if test.wantTransfers == 1 {
				transfer := snapshot.Transfers[0]
				if transfer.Subject != streamtelemetry.UserSubject(7) || transfer.BytesAccepted != int64(len(socketProxyMedia)) {
					t.Fatalf("transfer = %+v", transfer)
				}
			}
		})
	}
}

// TestMountedProxyRouterResolvesViewerIPOverSocket is the trust-boundary test for
// the resolver P0a mounted on the proxy. It runs over a real socket because the
// resolver reads RemoteAddr, which only a real connection populates: the peer is
// loopback, so a forwarding header is honored only when loopback is trusted.
func TestMountedProxyRouterResolvesViewerIPOverSocket(t *testing.T) {
	const secret = "socket-proxy-ip-secret"

	trusted, err := clientip.ParseCIDRs("127.0.0.0/8,::1/128")
	if err != nil {
		t.Fatalf("ParseCIDRs: %v", err)
	}
	resolver := clientip.NewResolver(trusted)

	var seen string
	srv := newSocketProxyServer(t, secret, resolver)
	// No proxy route consumes the resolved address yet — that arrives with the
	// telemetry phase — so observe it from a NotFound handler, which chi still
	// runs through the full mounted middleware chain. That keeps this a test of
	// the real chain rather than of clientip.Middleware in isolation. Handler()
	// seals the router, so the test builds it through the unexported
	// constructor, which is the same router with the same chain.
	router := srv.router()
	router.NotFound(func(w http.ResponseWriter, r *http.Request) {
		seen = clientip.FromContext(r.Context())
		w.WriteHeader(http.StatusNoContent)
	})
	server := httptest.NewServer(router)
	t.Cleanup(server.Close)
	path := writeSocketProxyMedia(t)
	mediaURL := server.URL + "/stream/direct/" + socketProxyMediaToken(t, secret, path)
	mediaResult := socketProxyRequest(t, server.Client(), http.MethodGet, mediaURL, map[string]string{"X-Forwarded-For": "203.0.113.9"})
	if mediaResult.status != http.StatusOK {
		t.Fatalf("media status = %d", mediaResult.status)
	}
	snapshot := srv.telemetry.Sweep()
	if len(snapshot.Sessions) != 1 || len(snapshot.Sessions[0].ViewerIPs) != 1 || snapshot.Sessions[0].ViewerIPs[0] != "203.0.113.9" {
		t.Fatalf("viewer IPs = %+v", snapshot.Sessions)
	}

	probe := func(t *testing.T, headers map[string]string) string {
		t.Helper()
		seen = ""
		client := &http.Client{}
		defer client.CloseIdleConnections()
		req, err := http.NewRequest(http.MethodGet, server.URL+"/unrouted-probe", nil)
		if err != nil {
			t.Fatalf("new request: %v", err)
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("GET: %v", err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		return seen
	}

	// Loopback is trusted here, so the forwarded viewer address wins.
	if got := probe(t, map[string]string{"X-Forwarded-For": "203.0.113.9"}); got != "203.0.113.9" {
		t.Fatalf("trusted XFF resolved to %q, want 203.0.113.9", got)
	}
	if got := probe(t, map[string]string{"X-Real-IP": "203.0.113.10"}); got != "203.0.113.10" {
		t.Fatalf("trusted X-Real-IP resolved to %q, want 203.0.113.10", got)
	}

	// Narrow the trust set at runtime: loopback is no longer a trusted proxy, so
	// the same spoofed header must be ignored in favor of the real peer.
	narrowed, err := clientip.ParseCIDRs("10.0.0.0/8")
	if err != nil {
		t.Fatalf("ParseCIDRs: %v", err)
	}
	resolver.UpdateTrustedCIDRs(narrowed)
	got := probe(t, map[string]string{"X-Forwarded-For": "203.0.113.9"})
	if got == "203.0.113.9" {
		t.Fatal("spoofed X-Forwarded-For was honored from an untrusted peer")
	}
	if ip := net.ParseIP(got); ip == nil || !ip.IsLoopback() {
		t.Fatalf("untrusted peer resolved to %q, want the loopback peer address", got)
	}
}
