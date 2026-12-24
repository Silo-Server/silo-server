package proxy

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/httpstream"
	"github.com/Silo-Server/silo-server/internal/nodeauth"
	"github.com/Silo-Server/silo-server/internal/noderouting"
	"github.com/Silo-Server/silo-server/internal/nodesessions"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/streamtoken"
)

// The fakes below stand for a proxy that holds no database, Redis or shared
// secret: everything it serves from comes through the interfaces of
// backend.go.

// memoryRuntime is a configuration with no shared secret, for the proxy row
// with id 11.
type memoryRuntime struct{ cfg config.Config }

func (m *memoryRuntime) Config() *config.Config            { return &m.cfg }
func (m *memoryRuntime) NodeRowID() (int, bool)            { return 11, true }
func (m *memoryRuntime) ForceReload(context.Context) error { return nil }

// memoryTracker records what the server tells a session tracker.
type memoryTracker struct {
	mu         sync.Mutex
	held       []nodesessions.SessionInfo
	deliveries []string
	// released carries each lingering release's delivered flag.
	released chan bool
}

func newMemoryTracker() *memoryTracker { return &memoryTracker{released: make(chan bool, 8)} }

func (m *memoryTracker) Hold(_ context.Context, info nodesessions.SessionInfo) func(context.Context) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.held = append(m.held, info)
	return func(context.Context) {}
}

func (m *memoryTracker) HoldLingering(_ context.Context, info nodesessions.SessionInfo) func(context.Context, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.held = append(m.held, info)
	return func(_ context.Context, delivered bool) { m.released <- delivered }
}

func (m *memoryTracker) Touch(_ context.Context, info nodesessions.SessionInfo) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.held = append(m.held, info)
}

func (m *memoryTracker) RecordDelivery(sessionID string, segment int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if segment == httpstream.WholeStream {
		m.deliveries = append(m.deliveries, sessionID)
	}
}

func (m *memoryTracker) ActiveCount() int { return 0 }
func (m *memoryTracker) NodeURL() string  { return "http://edge-11" }
func (m *memoryTracker) NodeName() string { return "edge-11" }

func (m *memoryTracker) snapshot() (held []nodesessions.SessionInfo, deliveries []string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]nodesessions.SessionInfo(nil), m.held...), append([]string(nil), m.deliveries...)
}

// memoryTokens verifies the tokens it was given and no other.
type memoryTokens map[string]streamtoken.Claims

func (m memoryTokens) Verify(token string) (*streamtoken.Claims, error) {
	claims, ok := m[token]
	if !ok {
		return nil, errors.New("unknown token")
	}
	return &claims, nil
}

// memoryAdmission answers every check with its fields and records the ids.
type memoryAdmission struct {
	denied bool
	asked  [][2]string
}

func (m *memoryAdmission) Denied(playbackSessionID, transportID string) bool {
	m.asked = append(m.asked, [2]string{playbackSessionID, transportID})
	return m.denied
}

// permitKeys signs a relay itself, as a relay permit does, and notes the
// stream token header it saw while signing.
type permitKeys struct {
	name      string
	sawTokens chan string
}

func newPermitKeys(name string) *permitKeys {
	return &permitKeys{name: name, sawTokens: make(chan string, 8)}
}

func (p *permitKeys) KeyFor(nodeauth.Target, string) (string, error) {
	return "", errors.New("a permit holds no node key")
}

func (p *permitKeys) SignRequest(req *http.Request, _ nodeauth.Target, _ string) error {
	p.sawTokens <- req.Header.Get("X-Silo-Stream-Token")
	req.Header.Set("Authorization", "Permit "+p.name)
	return nil
}

// memoryRelays is a relay authority with one prepared relay, one it moves
// to, and a record of what it was asked.
type memoryRelays struct {
	prepared   PreparedRelay
	prepareErr error
	moved      *PreparedRelay

	mu      sync.Mutex
	targets []RelayTarget
	dead    []string
}

func (m *memoryRelays) Prepare(_ context.Context, target RelayTarget) (PreparedRelay, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.targets = append(m.targets, target)
	return m.prepared, m.prepareErr
}

func (m *memoryRelays) Moved(_ context.Context, _ RelayTarget, deadNode string) (PreparedRelay, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.dead = append(m.dead, deadNode)
	if m.moved == nil {
		return PreparedRelay{}, false
	}
	return *m.moved, true
}

// proxyRouted is the routing tuple of a session whose egress is proxy 11.
func proxyRouted(claims streamtoken.Claims, workload noderouting.Workload, execution noderouting.Execution) streamtoken.Claims {
	claims.RoutingWorkload, claims.RoutingExecution = string(workload), string(execution)
	claims.RoutingEgress, claims.RoutingEgressNodeID = string(noderouting.EgressProxy), 11
	return claims
}

func newMemoryProxy(tokens memoryTokens) (*Server, *memoryTracker) {
	tracker := newMemoryTracker()
	srv := NewServer(&memoryRuntime{}, tracker)
	srv.SetTokenVerifier(tokens)
	return srv, tracker
}

func serveMemoryProxy(srv *Server, method, path string, header map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, nil)
	for name, value := range header {
		req.Header.Set(name, value)
	}
	rr := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rr, req)
	return rr
}

// A proxy built over in-memory backends serves a direct play: byte ranges with
// the strong ETag a resume validates against, the session held while it
// plays and lingering after media went out, and the delivery recorded.
func TestProxyDirectPlayWithInMemoryBackends(t *testing.T) {
	path := filepath.Join(t.TempDir(), "movie.mp4")
	if err := os.WriteFile(path, []byte(socketProxyMedia), 0o600); err != nil {
		t.Fatal(err)
	}
	direct := proxyRouted(streamtoken.Claims{
		SessionID: "memory-direct-1", MediaPath: path, PlayMethod: string(playback.PlayDirect),
		UserID: 7, ProfileID: "profile-1", MediaFileID: 42,
	}, noderouting.WorkloadDirectPlay, noderouting.ExecutionNone)
	srv, tracker := newMemoryProxy(memoryTokens{"direct-token": direct})
	admission := &memoryAdmission{}
	srv.SetPlaybackAdmission(admission)
	server := httptest.NewServer(srv.Handler())
	t.Cleanup(server.Close)
	url := server.URL + "/stream/direct/direct-token"

	first := socketProxyRequest(t, server.Client(), http.MethodGet, url, map[string]string{"Range": "bytes=0-9"})
	if first.status != http.StatusPartialContent || first.body != socketProxyMedia[:10] {
		t.Fatalf("first range = %d %q", first.status, first.body)
	}
	etag := first.header.Get("ETag")
	if etag == "" || strings.HasPrefix(etag, "W/") {
		t.Fatalf("ETag = %q, want a strong one", etag)
	}
	if delivered := <-tracker.released; !delivered {
		t.Fatal("a range that delivered media released its hold as undelivered")
	}
	resumed := socketProxyRequest(t, server.Client(), http.MethodGet, url, map[string]string{"Range": "bytes=10-", "If-Range": etag})
	if resumed.status != http.StatusPartialContent || resumed.body != socketProxyMedia[10:] || resumed.header.Get("ETag") != etag {
		t.Fatalf("resumed range = %d %q etag %q, want 206 with the rest under %q", resumed.status, resumed.body, resumed.header.Get("ETag"), etag)
	}
	<-tracker.released
	if head := socketProxyRequest(t, server.Client(), http.MethodHead, url, nil); head.status != http.StatusOK {
		t.Fatalf("HEAD = %d", head.status)
	}
	if delivered := <-tracker.released; delivered {
		t.Fatal("a HEAD released its hold as having delivered media")
	}

	held, deliveries := tracker.snapshot()
	if len(held) != 3 || held[0].SessionID != "memory-direct-1" || held[0].Type != "direct_play" ||
		held[0].NodeURL != "http://edge-11" || held[0].AuthUserID != 7 || held[0].MediaFileID != 42 {
		t.Fatalf("held sessions = %+v", held)
	}
	if len(deliveries) == 0 || deliveries[0] != "memory-direct-1" {
		t.Fatalf("recorded deliveries = %v, want the session's", deliveries)
	}
	if len(admission.asked) != 3 || admission.asked[0] != [2]string{"memory-direct-1", "memory-direct-1"} {
		t.Fatalf("admission was asked %v", admission.asked)
	}
	if got := socketProxyRequest(t, server.Client(), http.MethodGet, server.URL+"/stream/direct/other-token", nil); got.status != http.StatusUnauthorized {
		t.Fatalf("a token the verifier does not know = %d, want 401", got.status)
	}
}

// memoryGrants answers every /stream/v3 request with its fields.
type memoryGrants struct {
	grant   *AuthorizedGrant
	refusal *GrantRefusal
	asked   [][2]string
}

func (m *memoryGrants) AuthorizeGrant(_ context.Context, playbackSessionID, accessToken string) (*AuthorizedGrant, *GrantRefusal) {
	m.asked = append(m.asked, [2]string{playbackSessionID, accessToken})
	return m.grant, m.refusal
}

func directGrant(path string, egressNodeID int) *AuthorizedGrant {
	return &AuthorizedGrant{UserID: 7, LoginSessionID: "login-1", Card: playback.RecipeCard{
		SessionID: "grant-1", UserID: 7, InputPath: path, PlayMethod: playback.PlayDirect,
		RoutingWorkload: string(noderouting.WorkloadDirectPlay), RoutingExecution: string(noderouting.ExecutionNone),
		RoutingEgress: string(noderouting.EgressProxy), RoutingEgressNodeID: egressNodeID,
	}}
}

// The grant authorizer is the whole decision about a /stream/v3 caller: its
// refusal reaches the client as it is, and its grant is served. The proxy
// still holds an allowed grant to its own row, so a grant bound to another
// proxy is not served here whoever allowed it.
func TestGrantAuthorizerDecidesGrantRoutes(t *testing.T) {
	path := writeSocketProxyMedia(t)
	bearer := map[string]string{"Authorization": "Bearer viewer-access-token"}
	for _, tc := range []struct {
		name       string
		grants     memoryGrants
		header     map[string]string
		status     int
		body       string
		retryAfter string
		asked      int
	}{
		{name: "allowed", grants: memoryGrants{grant: directGrant(path, 11)}, header: bearer, status: http.StatusOK, body: socketProxyMedia, asked: 1},
		{name: "refused", grants: memoryGrants{refusal: &GrantRefusal{Status: http.StatusUnauthorized, Code: "unauthorized", Message: "Session is no longer valid"}},
			header: bearer, status: http.StatusUnauthorized, body: `"error":"unauthorized"`, asked: 1},
		{name: "authority unavailable", grants: memoryGrants{refusal: &GrantRefusal{Status: http.StatusServiceUnavailable, Code: "service_unavailable", Message: "try again", RetryAfter: 7}},
			header: bearer, status: http.StatusServiceUnavailable, body: `"error":"service_unavailable"`, retryAfter: "7", asked: 1},
		{name: "another proxy's grant", grants: memoryGrants{grant: directGrant(path, 12)}, header: bearer,
			status: http.StatusServiceUnavailable, body: `"error":"routing_policy_unsatisfied"`, asked: 1},
		{name: "no bearer", grants: memoryGrants{grant: directGrant(path, 11)}, status: http.StatusUnauthorized, body: `"error":"unauthorized"`},
		{name: "undecided", header: bearer, status: http.StatusServiceUnavailable, body: `"error":"service_unavailable"`, asked: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, _ := newMemoryProxy(nil)
			srv.SetGrantAuthorizer(&tc.grants)
			got := serveMemoryProxy(srv, http.MethodGet, "/stream/v3/grant-1", tc.header)
			if got.Code != tc.status || !strings.Contains(got.Body.String(), tc.body) || got.Header().Get("Retry-After") != tc.retryAfter {
				t.Fatalf("answer = %d Retry-After %q body %q", got.Code, got.Header().Get("Retry-After"), got.Body.String())
			}
			if len(tc.grants.asked) != tc.asked {
				t.Fatalf("the authorizer was asked %d time(s), want %d", len(tc.grants.asked), tc.asked)
			}
			if tc.asked == 1 && tc.grants.asked[0] != [2]string{"grant-1", "viewer-access-token"} {
				t.Fatalf("the authorizer was asked %v", tc.grants.asked[0])
			}
		})
	}
}

// storeBackedTranscode is a transcode token whose recipe lives in the shared
// store, bound to proxy 11 and naming tokenNode.
func storeBackedTranscode(tokenNode string) streamtoken.Claims {
	return proxyRouted(streamtoken.Claims{
		SessionID: "memory-hls-1", PlayMethod: string(playback.PlayTranscode),
		TranscodeNode: tokenNode, TranscodeTransportID: "transport-1",
	}, noderouting.WorkloadVideoTranscode, noderouting.ExecutionTranscode)
}

// receiptSignerFunc signs with a function.
type receiptSignerFunc func(streamtoken.Claims, time.Duration) (string, error)

func (f receiptSignerFunc) SignReceipt(claims streamtoken.Claims, ttl time.Duration) (string, error) {
	return f(claims, ttl)
}
