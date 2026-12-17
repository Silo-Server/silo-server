package proxy

import (
	"context"
	"errors"
	"io"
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
	"github.com/Silo-Server/silo-server/internal/transcodeproxy"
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
	err    error
	asked  [][2]string
}

func (m *memoryAdmission) Check(_ context.Context, playbackSessionID, transportID string) (bool, error) {
	m.asked = append(m.asked, [2]string{playbackSessionID, transportID})
	return m.denied, m.err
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

func (m *memoryRelays) target(t *testing.T) RelayTarget {
	t.Helper()
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.targets) != 1 {
		t.Fatalf("the relay authority prepared %d relays, want 1", len(m.targets))
	}
	return m.targets[0]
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

// A proxy built over in-memory backends, with no shared secret to verify a
// token with, serves a direct play as a database proxy does: byte ranges with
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

// A denied session answers 410 and one that could not be checked a retryable
// 503. Neither sends media or holds the session.
func TestPlaybackAdmissionRefusesBeforeServing(t *testing.T) {
	path := writeSocketProxyMedia(t)
	direct := proxyRouted(streamtoken.Claims{SessionID: "memory-direct-2", MediaPath: path, PlayMethod: string(playback.PlayDirect)},
		noderouting.WorkloadDirectPlay, noderouting.ExecutionNone)
	for _, tc := range []struct {
		name       string
		admission  memoryAdmission
		status     int
		retryAfter string
	}{
		{"denied", memoryAdmission{denied: true}, http.StatusGone, ""},
		{"unchecked", memoryAdmission{err: errors.New("core unreachable")}, http.StatusServiceUnavailable, "1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, tracker := newMemoryProxy(memoryTokens{"direct-token": direct})
			srv.SetPlaybackAdmission(&tc.admission)
			got := serveMemoryProxy(srv, http.MethodGet, "/stream/direct/direct-token", nil)
			if got.Code != tc.status || got.Header().Get("Retry-After") != tc.retryAfter || strings.Contains(got.Body.String(), socketProxyMedia) {
				t.Fatalf("answer = %d Retry-After %q body %q", got.Code, got.Header().Get("Retry-After"), got.Body.String())
			}
			if held, _ := tracker.snapshot(); len(held) != 0 {
				t.Fatalf("a refused request held %+v", held)
			}
		})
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

// relayNode is a transcode node that serves one segment and takes its
// acknowledgement, recording how each request was signed.
type relayNode struct {
	*httptest.Server
	requests chan relayNodeRequest
}

type relayNodeRequest struct {
	method, path, authorization, streamToken string
}

func newRelayNode(t *testing.T) *relayNode {
	t.Helper()
	node := &relayNode{requests: make(chan relayNodeRequest, 8)}
	node.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		node.requests <- relayNodeRequest{r.Method, r.URL.Path, r.Header.Get("Authorization"), r.Header.Get("X-Silo-Stream-Token")}
		if r.Method == http.MethodPost {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.Header().Set(transcodeproxy.GenerationHeader, "generation-1")
		_, _ = io.WriteString(w, "segment-bytes")
	}))
	t.Cleanup(node.Close)
	return node
}

func (n *relayNode) next(t *testing.T) relayNodeRequest {
	t.Helper()
	select {
	case request := <-n.requests:
		return request
	case <-time.After(5 * time.Second):
		t.Fatal("the transcode node saw no request")
		return relayNodeRequest{}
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

// A relay goes where its authority says, signed with the credential the
// authority gave for that node and nothing else: the segment, and the
// acknowledgement that follows it. The token handed to the node is set before
// the request is signed, so a credential that covers it can.
func TestRelayAuthorityNamesTheNodeAndSignsTheRelay(t *testing.T) {
	node := newRelayNode(t)
	keys := newPermitKeys("node-a")
	relays := &memoryRelays{prepared: PreparedRelay{NodeURL: node.URL, ForwardToken: "core-minted-token", Keys: keys}}
	srv, _ := newMemoryProxy(memoryTokens{"hls-token": storeBackedTranscode("http://token-node.invalid")})
	srv.SetRelayAuthority(relays)

	got := serveMemoryProxy(srv, http.MethodGet, "/stream/transcode/hls-token/segment/seg_00003.ts", nil)
	if got.Code != http.StatusOK || got.Body.String() != "segment-bytes" {
		t.Fatalf("relayed segment = %d %q", got.Code, got.Body.String())
	}
	want := RelayTarget{
		TransportID: "transport-1", PlaybackSessionID: "memory-hls-1", StreamToken: "hls-token",
		TokenNode: "http://token-node.invalid", StoreBacked: true,
	}
	if target := relays.target(t); target.TransportID != want.TransportID || target.PlaybackSessionID != want.PlaybackSessionID ||
		target.StreamToken != want.StreamToken || target.TokenNode != want.TokenNode || target.StoreBacked != want.StoreBacked || target.RelayProof != "" {
		t.Fatalf("relay target = %+v, want %+v", target, want)
	}
	segment := node.next(t)
	if segment.path != "/transcode/transport-1/segment/seg_00003.ts" || segment.authorization != "Permit node-a" || segment.streamToken != "core-minted-token" {
		t.Fatalf("segment request = %+v", segment)
	}
	if saw := <-keys.sawTokens; saw != "core-minted-token" {
		t.Fatalf("the relay was signed before its stream token was set: the signer saw %q", saw)
	}
	if ack := node.next(t); ack.method != http.MethodPost || ack.path != "/transcode/transport-1/segment/seg_00003.ts/downloaded" || ack.authorization != "Permit node-a" {
		t.Fatalf("acknowledgement = %+v", ack)
	}
}

// When the node of a store-backed transport does not answer, the authority
// says where it runs now, and the relay there is signed with the credential
// for that node, never the dead node's.
func TestRelayAuthorityMovesAStoreBackedTransport(t *testing.T) {
	node := newRelayNode(t)
	dead := deadNodeURL(t)
	relays := &memoryRelays{
		prepared: PreparedRelay{NodeURL: dead, Keys: newPermitKeys("dead-node")},
		moved:    &PreparedRelay{NodeURL: node.URL, Keys: newPermitKeys("node-b")},
	}
	srv, _ := newMemoryProxy(memoryTokens{"hls-token": storeBackedTranscode(dead)})
	srv.SetRelayAuthority(relays)

	got := serveMemoryProxy(srv, http.MethodGet, "/stream/transcode/hls-token/segment/seg_00003.ts", nil)
	if got.Code != http.StatusOK {
		t.Fatalf("relayed segment = %d %q", got.Code, got.Body.String())
	}
	if len(relays.dead) != 1 || relays.dead[0] != dead {
		t.Fatalf("the authority was told %v did not answer, want %q", relays.dead, dead)
	}
	if segment := node.next(t); segment.authorization != "Permit node-b" {
		t.Fatalf("the moved relay was signed %q", segment.authorization)
	}
}

// A grant route relays under the proof its grant carries, with no token of
// its own to hand the node when it holds no shared secret.
func TestGrantRelayPresentsItsRelayProof(t *testing.T) {
	node := newRelayNode(t)
	relays := &memoryRelays{prepared: PreparedRelay{NodeURL: node.URL, ForwardToken: "core-minted-token", Keys: newPermitKeys("node-a")}}
	srv, _ := newMemoryProxy(nil)
	srv.SetRelayAuthority(relays)
	srv.SetGrantAuthorizer(&memoryGrants{grant: &AuthorizedGrant{
		UserID: 7, LoginSessionID: "login-1", RelayProof: "relay-proof-1",
		Card: playback.RecipeCard{
			SessionID: "grant-hls-1", UserID: 7, PlayMethod: playback.PlayTranscode, InputPath: "/media/movie.mkv",
			TranscodeNodeURL: "http://token-node.invalid", TranscodeTransportID: "transport-2",
			RoutingWorkload: string(noderouting.WorkloadVideoTranscode), RoutingExecution: string(noderouting.ExecutionTranscode),
			RoutingEgress: string(noderouting.EgressProxy), RoutingEgressNodeID: 11,
		},
	}})

	got := serveMemoryProxy(srv, http.MethodGet, "/stream/v3/grant-hls-1/segment/seg_00001.ts", map[string]string{"Authorization": "Bearer viewer-access-token"})
	if got.Code != http.StatusOK {
		t.Fatalf("relayed grant segment = %d %q", got.Code, got.Body.String())
	}
	if target := relays.target(t); target.RelayProof != "relay-proof-1" || target.StreamToken != "" || target.TransportID != "transport-2" || target.PlaybackSessionID != "grant-hls-1" {
		t.Fatalf("relay target = %+v", target)
	}
	if segment := node.next(t); segment.streamToken != "core-minted-token" {
		t.Fatalf("the node was handed %q", segment.streamToken)
	}
}

// A relay its authority refuses answers the client with the refusal's
// status, except a 401, which a player would read as its own sign-in failing.
func TestRelayErrorAnswersTheClient(t *testing.T) {
	for _, tc := range []struct {
		name       string
		err        error
		status     int
		retryAfter string
	}{
		{"session ended", &RelayError{Status: http.StatusGone}, http.StatusGone, ""},
		{"authority unavailable", &RelayError{Status: http.StatusServiceUnavailable, RetryAfter: 3}, http.StatusServiceUnavailable, "3"},
		{"unauthorized is not passed on", &RelayError{Status: http.StatusUnauthorized}, http.StatusBadGateway, ""},
		{"any other failure", errors.New("core unreachable"), http.StatusBadGateway, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, _ := newMemoryProxy(memoryTokens{"hls-token": storeBackedTranscode("http://token-node.invalid")})
			srv.SetRelayAuthority(&memoryRelays{prepareErr: tc.err})
			got := serveMemoryProxy(srv, http.MethodGet, "/stream/transcode/hls-token/segment/seg_00003.ts", nil)
			if got.Code != tc.status || got.Header().Get("Retry-After") != tc.retryAfter {
				t.Fatalf("answer = %d Retry-After %q", got.Code, got.Header().Get("Retry-After"))
			}
		})
	}
}

// A download whose origin node has lost the artifact is reported with the
// client's own token, which is the only authority a proxy without the
// database has for it; a token that names no artifact row reports nothing.
func TestArtifactMissIsReportedWithTheDownloadToken(t *testing.T) {
	origin := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(origin.Close)
	download := streamtoken.Claims{
		SessionID: "download-1", PlayMethod: streamtoken.PlayMethodDownload, UserID: 7,
		TranscodeNode: origin.URL, DownloadArtifactID: "artifact-1", DownloadArtifactRowID: "row-1",
	}
	rowless := download
	rowless.DownloadArtifactRowID = ""
	srv, _ := newMemoryProxy(memoryTokens{"download-token": download, "rowless-token": rowless})
	relays := &memoryRelays{prepared: PreparedRelay{NodeURL: origin.URL, Keys: newPermitKeys("origin")}}
	srv.SetRelayAuthority(relays)
	var reported []string
	srv.SetArtifactMissCallback(func(_ context.Context, downloadToken string) error {
		reported = append(reported, downloadToken)
		return nil
	})

	for _, token := range []string{"download-token", "rowless-token"} {
		if got := serveMemoryProxy(srv, http.MethodGet, "/downloads/file/"+token, nil); got.Code != http.StatusNotFound {
			t.Fatalf("%s = %d, want 404", token, got.Code)
		}
	}
	if len(reported) != 1 || reported[0] != "download-token" {
		t.Fatalf("reported misses = %v, want the one token that names its artifact row", reported)
	}
	relays.mu.Lock()
	defer relays.mu.Unlock()
	if len(relays.targets) != 2 || relays.targets[0].ArtifactID != "artifact-1" || relays.targets[0].StreamToken != "download-token" || relays.targets[0].TokenNode != origin.URL {
		t.Fatalf("artifact relay targets = %+v", relays.targets)
	}
}

// receiptSignerFunc signs with a function.
type receiptSignerFunc func(streamtoken.Claims, time.Duration) (string, error)

func (f receiptSignerFunc) SignReceipt(claims streamtoken.Claims, ttl time.Duration) (string, error) {
	return f(claims, ttl)
}

// A proxy without the shared secret signs its probe receipts with the signer
// it was given, and sends none when that signer refuses.
func TestProbeReceiptComesFromTheReceiptSigner(t *testing.T) {
	probe := streamtoken.Claims{PlayMethod: streamtoken.PlayMethodBandwidthProbe, UserID: 7, ProbeDevice: "tv-1"}
	srv, _ := newMemoryProxy(memoryTokens{"probe-token": probe})
	var signed streamtoken.Claims
	srv.SetReceiptSigner(receiptSignerFunc(func(claims streamtoken.Claims, _ time.Duration) (string, error) {
		signed = claims
		return "node-signed-receipt", nil
	}))
	got := serveMemoryProxy(srv, http.MethodGet, "/stream/bandwidth-probe/probe-token?size=1024", nil)
	if got.Code != http.StatusOK || got.Header().Get(streamtoken.ConnectionReceiptHeader) != "node-signed-receipt" {
		t.Fatalf("probe = %d receipt %q", got.Code, got.Header().Get(streamtoken.ConnectionReceiptHeader))
	}
	if signed.Host != "node:11" || signed.UserID != 7 || signed.DeviceID != "tv-1" || signed.ConnectionClass != streamtoken.ConnectionClassRegular {
		t.Fatalf("receipt claims = %+v", signed)
	}

	unsigned, _ := newMemoryProxy(memoryTokens{"probe-token": probe})
	if got := serveMemoryProxy(unsigned, http.MethodGet, "/stream/bandwidth-probe/probe-token?size=1024", nil); got.Code != http.StatusOK || got.Header().Get(streamtoken.ConnectionReceiptHeader) != "" {
		t.Fatalf("a proxy with no secret and no signer answered %d with receipt %q", got.Code, got.Header().Get(streamtoken.ConnectionReceiptHeader))
	}
}
