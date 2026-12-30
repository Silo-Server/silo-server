package nodecontrol

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/nodepool"
	"github.com/Silo-Server/silo-server/internal/playback"
)

// proxyRoutes are the routes only a proxy calls, each with a body its
// handler accepts.
var proxyRoutes = []struct {
	path string
	body any
}{
	{PathProxyAuthorize, ProxyAuthorizeRequest{PlaybackSessionID: "play-1", AccessToken: "viewer-token"}},
	{PathProxySync, ProxySyncRequest{Sessions: []string{"play-1"}}},
	{PathProxyRelayPermits, RelayPermitRequest{TransportID: "transport-1", StreamToken: "stream-token"}},
	{PathProxyArtifactMissing, ArtifactMissingRequest{DownloadToken: "download-token"}},
	{PathProxyDownloadBudget, DownloadBudgetRequest{UserID: 7, Bytes: 1 << 20}},
	{PathProxyDownloadTransfers, DownloadTransferRequest{DownloadToken: "download-token"}},
}

// proxyAuthorities is every proxy route's authority, recording the proxy
// each was called for.
type proxyAuthorities struct {
	decision *ProxyAuthorizeResponse
	err      error
	calledAs []int
}

func (a *proxyAuthorities) options() ProxyOptions {
	return ProxyOptions{Grants: a, Sync: a, Relays: a, Artifacts: a, Budget: a, Transfers: a}
}

func (a *proxyAuthorities) AuthorizeProxyGrant(_ context.Context, proxyID int, _ ProxyAuthorizeRequest) (*ProxyAuthorizeResponse, error) {
	a.calledAs = append(a.calledAs, proxyID)
	return a.decision, a.err
}

func (a *proxyAuthorities) SyncProxy(_ context.Context, proxyID int, req ProxySyncRequest) (*ProxySyncResponse, error) {
	a.calledAs = append(a.calledAs, proxyID)
	return &ProxySyncResponse{Denied: req.Sessions}, a.err
}

func (a *proxyAuthorities) RelayPermit(_ context.Context, proxyID int, _ RelayPermitRequest) (*RelayPermitResponse, error) {
	a.calledAs = append(a.calledAs, proxyID)
	return &RelayPermitResponse{NodeID: 1, NodeURL: "http://gpu-1:8080", Permit: "permit", WrappedKey: "wrapped", ExpiresAt: 1, ValidMillis: 30000}, a.err
}

func (a *proxyAuthorities) ReportArtifactMissing(_ context.Context, proxyID int, _ ArtifactMissingRequest) error {
	a.calledAs = append(a.calledAs, proxyID)
	return a.err
}

func (a *proxyAuthorities) LeaseDownloadBudget(_ context.Context, proxyID int, req DownloadBudgetRequest) (*DownloadBudgetResponse, error) {
	a.calledAs = append(a.calledAs, proxyID)
	return &DownloadBudgetResponse{Bytes: req.Bytes}, a.err
}

func (a *proxyAuthorities) HoldDownloadTransfer(_ context.Context, proxyID int, _ DownloadTransferRequest) (*DownloadTransferResponse, error) {
	a.calledAs = append(a.calledAs, proxyID)
	return &DownloadTransferResponse{}, a.err
}

// proxyRouteFixture is a core with a transcode node (1) and a keyed proxy
// (2), and a client for each.
type proxyRouteFixture struct {
	*controlFixture
	transcodeKey, proxyKey string
	proxy                  *Client
	// rejected counts the proxy client's unauthorized callbacks.
	rejected atomic.Int32
}

func newProxyRouteFixture(t *testing.T, options ProxyOptions) *proxyRouteFixture {
	t.Helper()
	f := &proxyRouteFixture{controlFixture: newControlFixture(t)}
	f.server.opts.Proxy = options
	f.transcodeKey = f.addNode(1, "gpu-1")
	f.nodes.add(t, nodepool.Node{ID: 2, Name: "proxy-2", Type: nodepool.NodeTypeProxy, URL: "http://proxy-2", Enabled: true})
	f.proxyKey = f.nodes.issueKey(t, 2)
	core := httptest.NewServer(f.handler)
	t.Cleanup(core.Close)
	client, err := NewClient(core.URL, f.proxyKey)
	if err != nil {
		t.Fatal(err)
	}
	client.SetOnUnauthorized(func() { f.rejected.Add(1) })
	f.proxy = client
	return f
}

// The proxy-only routes take a proxy's key and nothing else: an unsigned
// request is 401, a transcode node's key 403 before any authority runs, and
// a proxy's key reaches the route, which answers 501 on a core that was
// given no authority for it.
func TestProxyControlRoutesRequireProxyKey(t *testing.T) {
	served := &proxyAuthorities{decision: &ProxyAuthorizeResponse{Refusal: &ProxyGrantRefusal{Status: http.StatusNotFound, Code: "playback_session_not_found"}}}
	for _, tc := range []struct {
		name    string
		options ProxyOptions
		proxy   func(path string) int
	}{
		{"not served", ProxyOptions{}, func(string) int { return http.StatusNotImplemented }},
		{"served", served.options(), func(path string) int {
			if path == PathProxyArtifactMissing {
				return http.StatusNoContent
			}
			return http.StatusOK
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newProxyRouteFixture(t, tc.options)
			served.calledAs = nil
			for _, route := range proxyRoutes {
				unsigned := httptest.NewRecorder()
				f.handler.ServeHTTP(unsigned, httptest.NewRequest(http.MethodPost, route.path, strings.NewReader("{}")))
				if unsigned.Code != http.StatusUnauthorized {
					t.Errorf("unsigned %s: %d, want 401", route.path, unsigned.Code)
				}
				if got := f.serve(1, f.transcodeKey, http.MethodPost, route.path, route.body, nil); got.Code != http.StatusForbidden {
					t.Errorf("transcode key on %s: %d, want 403", route.path, got.Code)
				}
				// Another node's key does not pass as the proxy.
				if got := f.serve(2, f.transcodeKey, http.MethodPost, route.path, route.body, nil); got.Code != http.StatusUnauthorized {
					t.Errorf("transcode key signing as the proxy on %s: %d, want 401", route.path, got.Code)
				}
			}
			if len(served.calledAs) != 0 {
				t.Fatalf("a refused request reached an authority, as %v", served.calledAs)
			}
			for _, route := range proxyRoutes {
				if got, want := f.serve(2, f.proxyKey, http.MethodPost, route.path, route.body, nil), tc.proxy(route.path); got.Code != want {
					t.Errorf("proxy key on %s: %d %s, want %d", route.path, got.Code, got.Body.String(), want)
				}
			}
			// The authority is told who called from the verified key.
			for _, proxyID := range served.calledAs {
				if proxyID != 2 {
					t.Fatalf("an authority was called for proxy %d, want 2", proxyID)
				}
			}
			if tc.name == "served" && len(served.calledAs) != len(proxyRoutes) {
				t.Fatalf("%d of %d routes reached their authority", len(served.calledAs), len(proxyRoutes))
			}
		})
	}
}

// A viewer the core refuses is the viewer's refusal, even a 401: the proxy
// gets it as an answer to pass on, and is never told its own key was
// rejected. A refusal carries nothing of the grant.
func TestProxyAuthorizeRefusalIsNotTheProxysOwn(t *testing.T) {
	card := playback.RecipeCard{SessionID: "play-1", InputPath: "/media/movie.mkv"}
	authority := &proxyAuthorities{decision: &ProxyAuthorizeResponse{
		Refusal: &ProxyGrantRefusal{Status: http.StatusUnauthorized, Code: "unauthorized", Message: "Session is no longer valid"},
		Grant:   &card, RelayProof: "relay-proof",
	}}
	f := newProxyRouteFixture(t, authority.options())

	got, err := f.proxy.AuthorizeProxyGrant(t.Context(), ProxyAuthorizeRequest{PlaybackSessionID: "play-1", AccessToken: "viewer-token"})
	if err != nil {
		t.Fatalf("AuthorizeProxyGrant: %v", err)
	}
	if got.Allow || got.Refusal == nil || got.Refusal.Status != http.StatusUnauthorized || got.Refusal.Code != "unauthorized" {
		t.Fatalf("decision = %+v", got)
	}
	if got.Grant != nil || got.RelayProof != "" {
		t.Fatalf("a refusal carried the grant: %+v", got)
	}
	if rejected := f.rejected.Load(); rejected != 0 {
		t.Fatalf("a refused viewer told the proxy its key was rejected %d time(s)", rejected)
	}
}

// A proxy that spends its authorize budget, which viewers without a
// credential can make it do, is still answered on every other proxy route:
// the revocation sync, relay permits and the download budget each spend
// another budget.
func TestProxyAuthorizeFloodLeavesTheOtherRoutesTheirBudgets(t *testing.T) {
	served := &proxyAuthorities{decision: &ProxyAuthorizeResponse{Refusal: &ProxyGrantRefusal{Status: http.StatusUnauthorized, Code: "unauthorized"}}}
	f := newProxyRouteFixture(t, served.options())
	now := time.Now()
	f.server.now = func() time.Time { return now }
	for _, route := range proxyRoutes {
		calls, want := 1, http.StatusOK
		switch route.path {
		case PathProxyAuthorize:
			// First in proxyRoutes: the flood runs before the others are asked.
			calls, want = proxyAuthorizeBurst+1, http.StatusTooManyRequests
		case PathProxyArtifactMissing:
			continue
		}
		var status int
		for range calls {
			status = f.serve(2, f.proxyKey, http.MethodPost, route.path, route.body, nil).Code
		}
		if status != want {
			t.Errorf("%s after %d calls: %d, want %d", route.path, calls, status, want)
		}
	}
}
