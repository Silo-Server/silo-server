package corebackend_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/netaccess"
	"github.com/Silo-Server/silo-server/internal/nodeauth/nodeauthtest"
	"github.com/Silo-Server/silo-server/internal/nodecontrol"
	"github.com/Silo-Server/silo-server/internal/nodepool"
	"github.com/Silo-Server/silo-server/internal/noderouting"
	"github.com/Silo-Server/silo-server/internal/nodesessions"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/proxy"
	"github.com/Silo-Server/silo-server/internal/proxy/corebackend"
	"github.com/Silo-Server/silo-server/internal/streamtoken"
)

const (
	nodeProxyID = 11
	nodeKeyID   = "st1-0123456789abcdef0123456789abcdef"
)

// nodeDocument is a key-only proxy's configuration document as
// nodeconfig.Remote serves it.
type nodeDocument struct {
	cfg      *config.Config
	id       int
	section  *nodecontrol.ProxyConfig
	rejected bool
	changed  []func()
}

func (d *nodeDocument) Config() *config.Config            { return d.cfg }
func (d *nodeDocument) NodeRowID() (int, bool)            { return d.id, d.id > 0 }
func (d *nodeDocument) ForceReload(context.Context) error { return nil }
func (d *nodeDocument) Proxy() *nodecontrol.ProxyConfig   { return d.section }
func (d *nodeDocument) StreamTokenKeys() streamtoken.KeySet {
	return d.section.TokenKeys()
}
func (d *nodeDocument) KeyRejected() bool       { return d.rejected }
func (d *nodeDocument) NodeName() string        { return "edge-11" }
func (d *nodeDocument) NodeURL() string         { return "http://edge-11:8090" }
func (d *nodeDocument) OnProxyChange(fn func()) { d.changed = append(d.changed, fn) }

// nodeCore is the core a key-only proxy calls: it admits every id, keeps
// the reports it is sent and can be made to fail them.
type nodeCore struct {
	wireCore
	mu         sync.Mutex
	reports    []nodecontrol.Report
	permits    []nodecontrol.RelayPermitRequest
	failReport error
}

// RelayPermit keeps the request and issues nothing, as a core that cannot
// (501).
func (c *nodeCore) RelayPermit(_ context.Context, req nodecontrol.RelayPermitRequest) (*nodecontrol.RelayPermitResponse, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.permits = append(c.permits, req)
	return nil, &nodecontrol.StatusError{Status: http.StatusNotImplemented}
}

func (c *nodeCore) permitRequests() []nodecontrol.RelayPermitRequest {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]nodecontrol.RelayPermitRequest(nil), c.permits...)
}

func (c *nodeCore) SyncProxy(context.Context, nodecontrol.ProxySyncRequest) (*nodecontrol.ProxySyncResponse, error) {
	return &nodecontrol.ProxySyncResponse{}, nil
}

func (c *nodeCore) PostReport(_ context.Context, body []byte) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.failReport != nil {
		return c.failReport
	}
	var report nodecontrol.Report
	if err := json.Unmarshal(body, &report); err != nil {
		return err
	}
	c.reports = append(c.reports, report)
	return nil
}

func (c *nodeCore) sent() []nodecontrol.Report {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]nodecontrol.Report(nil), c.reports...)
}

// keyOnlyNode is a key-only proxy over nodeCore, and the core's signing key.
type keyOnlyNode struct {
	*corebackend.Node
	core   *nodeCore
	doc    *nodeDocument
	key    string
	signer *streamtoken.Ed25519Signer
	media  string
}

func newKeyOnlyNode(t *testing.T) *keyOnlyNode {
	t.Helper()
	key, err := nodepool.GenerateNodeKey(nodeProxyID)
	if err != nil {
		t.Fatal(err)
	}
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := streamtoken.NewEd25519Signer(nodeKeyID, private, func(int) (string, error) { return key, nil })
	if err != nil {
		t.Fatal(err)
	}
	media := filepath.Join(t.TempDir(), "movie.mp4")
	if err := os.WriteFile(media, []byte("the movie's bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	doc := &nodeDocument{cfg: &config.Config{}, id: nodeProxyID, section: &nodecontrol.ProxyConfig{
		StreamTokenKeys: &nodecontrol.StreamTokenKeys{KeySet: streamtoken.KeySet{{ID: nodeKeyID, Key: public}}},
	}}
	core := &nodeCore{}
	node, err := corebackend.NewNode(corebackend.NodeOptions{Core: core, Config: doc, NodeKey: key})
	if err != nil {
		t.Fatal(err)
	}
	return &keyOnlyNode{Node: node, core: core, doc: doc, key: key, signer: signer, media: media}
}

func (n *keyOnlyNode) directClaims(session string) streamtoken.Claims {
	return streamtoken.Claims{
		SessionID: session, UserID: 3, ProfileID: "profile-3", MediaFileID: 42, MediaPath: n.media,
		PlayMethod:      string(playback.PlayDirect),
		RoutingWorkload: string(noderouting.WorkloadDirectPlay), RoutingExecution: string(noderouting.ExecutionNone),
		RoutingEgress: string(noderouting.EgressProxy), RoutingEgressNodeID: nodeProxyID,
	}
}

func (n *keyOnlyNode) token(t *testing.T, claims streamtoken.Claims) string {
	t.Helper()
	token, err := n.signer.Sign(claims, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	return token
}

func (n *keyOnlyNode) get(t *testing.T, path string, prepare func(*http.Request)) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	if prepare != nil {
		prepare(req)
	}
	recorder := httptest.NewRecorder()
	n.Server.Handler().ServeHTTP(recorder, req)
	return recorder
}

// The assembly is refused for a key that is not a proxy's: a transcode
// node's document has no proxy section, and the key format does not say
// which kind of node it names.
func TestNodeRefusesADocumentWithoutAProxySection(t *testing.T) {
	key, err := nodepool.GenerateNodeKey(nodeProxyID)
	if err != nil {
		t.Fatal(err)
	}
	transcode := &nodeDocument{cfg: &config.Config{}, id: nodeProxyID}
	if _, err := corebackend.NewNode(corebackend.NodeOptions{Core: &nodeCore{}, Config: transcode, NodeKey: key}); err == nil {
		t.Fatal("assembled a proxy from a document without a proxy section")
	}
	withSection := &nodeDocument{cfg: &config.Config{}, id: nodeProxyID, section: &nodecontrol.ProxyConfig{}}
	if _, err := corebackend.NewNode(corebackend.NodeOptions{Core: &nodeCore{}, Config: withSection, NodeKey: "not-a-key"}); err == nil {
		t.Fatal("assembled a proxy without a well-formed node key")
	}
}

// A key-only proxy holds no shared secret. Its admin routes take only a
// request signed with its own node key, never the legacy bearer or a
// signature made with the deployment's secret, and its media routes take
// only an Ed25519 token the core signed for this proxy, never an HS256 one.
func TestNodeRefusesSharedBearerAndLegacyStreamToken(t *testing.T) {
	const shared = "the-deployment-secret"
	n := newKeyOnlyNode(t)
	if secret := n.doc.Config().Auth.JWTSecret; secret != "" {
		t.Fatalf("the fixture's configuration carries a shared secret %q", secret)
	}

	for name, tc := range map[string]struct {
		prepare func(*http.Request)
		want    int
	}{
		"signed with the proxy's own key": {func(r *http.Request) { nodeauthtest.Sign(t, r, n.key) }, http.StatusOK},
		"signed with the shared secret":   {func(r *http.Request) { nodeauthtest.Sign(t, r, shared) }, http.StatusUnauthorized},
		"legacy bearer":                   {func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+shared) }, http.StatusUnauthorized},
		"bearer of the node key":          {func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+n.key) }, http.StatusUnauthorized},
		"no credential":                   {nil, http.StatusUnauthorized},
	} {
		if got := n.get(t, "/status", tc.prepare).Code; got != tc.want {
			t.Errorf("/status %s = %d, want %d", name, got, tc.want)
		}
	}

	claims := n.directClaims("play-1")
	if got := n.get(t, "/stream/direct/"+n.token(t, claims), nil); got.Code != http.StatusOK || got.Body.String() != "the movie's bytes" {
		t.Fatalf("Ed25519 token = %d %q, want the file", got.Code, got.Body.String())
	}
	legacy, err := streamtoken.Sign(claims, shared, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if got := n.get(t, "/stream/direct/"+legacy, nil).Code; got != http.StatusUnauthorized {
		t.Fatalf("HS256 token = %d, want 401", got)
	}
	sibling := n.directClaims("play-2")
	sibling.RoutingEgressNodeID = nodeProxyID + 1
	if got := n.get(t, "/stream/direct/"+n.token(t, sibling), nil).Code; got == http.StatusOK {
		t.Fatal("served a token the core signed for another proxy")
	}
}

// No provider plugin runs beside a key-only proxy, so no ingress token is
// valid: a request that carries one is refused before any handler, where a
// server without the registry would have passed the forged header through.
func TestNodeRefusesForgedIngressHeaders(t *testing.T) {
	n := newKeyOnlyNode(t)
	forged := n.get(t, "/api/v1/health", func(r *http.Request) {
		r.Header.Set(netaccess.IngressTokenHeader, "forged")
		r.Header.Set(netaccess.IngressPeerHeader, "100.64.0.9")
	})
	if forged.Code != http.StatusForbidden {
		t.Fatalf("a forged ingress token = %d, want 403", forged.Code)
	}
	if got := n.get(t, "/api/v1/health", nil).Code; got != http.StatusOK {
		t.Fatalf("health without ingress headers = %d", got)
	}
}

// Health and status name the control plane, the proxy says it verifies with
// its own key, and the status carries what an operator checks: the keys,
// whether Ed25519 tokens are advertised, the cache and sync times in effect,
// and the last report.
func TestNodeReportsItsControlPlane(t *testing.T) {
	n := newKeyOnlyNode(t)
	var health struct {
		Control     string `json:"control"`
		NodeKeyAuth bool   `json:"node_key_auth"`
		KeyRejected bool   `json:"key_rejected"`
	}
	if err := json.Unmarshal(n.get(t, "/api/v1/health", nil).Body.Bytes(), &health); err != nil {
		t.Fatal(err)
	}
	if health.Control != proxy.ControlCore || !health.NodeKeyAuth || health.KeyRejected {
		t.Fatalf("health = %+v, want control core with node_key_auth", health)
	}
	n.doc.rejected = true
	if err := json.Unmarshal(n.get(t, "/api/v1/health", nil).Body.Bytes(), &health); err != nil {
		t.Fatal(err)
	}
	if !health.KeyRejected {
		t.Fatal("health does not carry key_rejected while the core refuses the key")
	}
	n.doc.rejected = false

	if err := n.Reporter.Flush(t.Context()); err != nil {
		t.Fatal(err)
	}
	var status struct {
		Control string            `json:"control"`
		Core    *proxy.CoreStatus `json:"core"`
	}
	body := n.get(t, "/status", func(r *http.Request) { nodeauthtest.Sign(t, r, n.key) }).Body.Bytes()
	if err := json.Unmarshal(body, &status); err != nil {
		t.Fatal(err)
	}
	core := status.Core
	if status.Control != proxy.ControlCore || core == nil || core.NodeID != nodeProxyID || core.StreamTokenKeys != 1 || !core.Ed25519Tokens ||
		core.GrantCacheMS != nodecontrol.DefaultGrantCacheMillis || core.SyncMS != nodecontrol.DefaultSyncMillis {
		t.Fatalf("status = %s", body)
	}
}

// A key-only proxy holds no transcode node's key. A relay asks the core for a
// permit naming the transport and the client's token, and a core that issues
// none is answered to the client as a failed relay: the proxy never sends
// the node an unsigned request. NodeOptions.Relays replaces the authority.
func TestNodeRelaysUnderPermitsFromTheCore(t *testing.T) {
	n := newKeyOnlyNode(t)
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("the transcode node received a relay the core issued no permit for")
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(node.Close)
	claims := streamtoken.Claims{
		SessionID: "play-relay", UserID: 3, ProfileID: "profile-3", MediaFileID: 42, MediaPath: n.media,
		PlayMethod: string(playback.PlayRemux), TranscodeNode: node.URL, TranscodeTransportID: "transport-1",
		RoutingWorkload: string(noderouting.WorkloadRemux), RoutingExecution: string(noderouting.ExecutionTranscode),
		RoutingExecutionNodeID: 7,
		RoutingEgress:          string(noderouting.EgressProxy), RoutingEgressNodeID: nodeProxyID,
	}
	token := n.token(t, claims)
	if got := n.get(t, "/stream/remux/"+token, nil); got.Code < http.StatusInternalServerError {
		t.Fatalf("relayed remux without a permit = %d %q, want a 5xx", got.Code, got.Body.String())
	}
	asked := n.core.permitRequests()
	if len(asked) != 1 || asked[0].TransportID != "transport-1" || asked[0].StreamToken != token || asked[0].ArtifactID != "" {
		t.Fatalf("permit requests = %+v, want one for the transport with the client's token", asked)
	}

	// A given authority replaces it.
	relays := &countingRelays{}
	withRelays, err := corebackend.NewNode(corebackend.NodeOptions{Core: n.core, Config: n.doc, NodeKey: n.key, Relays: relays})
	if err != nil {
		t.Fatal(err)
	}
	recorder := httptest.NewRecorder()
	withRelays.Server.Handler().ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/stream/remux/"+token, nil))
	if relays.prepared != 1 || recorder.Code != http.StatusGone || len(n.core.permitRequests()) != 1 {
		t.Fatalf("with an authority: %d prepares, status %d, %d permit requests; want the authority's own answer", relays.prepared, recorder.Code, len(n.core.permitRequests()))
	}
}

type countingRelays struct{ prepared int }

func (c *countingRelays) Prepare(context.Context, proxy.RelayTarget) (proxy.PreparedRelay, error) {
	c.prepared++
	return proxy.PreparedRelay{}, &proxy.RelayError{Status: http.StatusGone, Err: errors.New("ended")}
}

func (*countingRelays) Moved(context.Context, proxy.RelayTarget, string) (proxy.PreparedRelay, bool) {
	return proxy.PreparedRelay{}, false
}

func carries(report nodecontrol.Report, session string) (listed, delivered bool) {
	for _, info := range report.Sessions {
		listed = listed || info.SessionID == session
	}
	for _, record := range report.Deliveries {
		delivered = delivered || (record.SessionID == session && record.Kind == nodesessions.DeliveryKindMedia)
	}
	return listed, delivered
}

// Stopping the proxy sends what its last requests delivered before it drops
// its sessions: the first of the two final reports carries the delivery
// record the periodic report had not sent yet, with its session, and the
// last one lists no session, so the core drops the proxy's records instead
// of letting them expire. Every loop Start ran has ended by then.
func TestNodeStopFlushesDeliveriesThenClearsItsSessions(t *testing.T) {
	n := newKeyOnlyNode(t)
	ctx, cancel := context.WithCancel(t.Context())
	n.Start(ctx)

	const session = "play-last"
	if got := n.get(t, "/stream/direct/"+n.token(t, n.directClaims(session)), nil).Code; got != http.StatusOK {
		t.Fatalf("direct play = %d", got)
	}
	if n.Tracker.ActiveCount() == 0 {
		t.Fatal("the direct play is not counted while it lingers")
	}

	cancel()
	stopCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer stop()
	if err := n.Stop(stopCtx); err != nil {
		t.Fatalf("stop: %v", err)
	}
	reports := n.core.sent()
	if len(reports) < 2 {
		t.Fatalf("%d final reports, want the deliveries and then the empty list", len(reports))
	}
	if listed, delivered := carries(reports[len(reports)-2], session); !listed || !delivered {
		t.Fatalf("the report before the cleanup carried session %v, delivery %v; want both", listed, delivered)
	}
	if last := reports[len(reports)-1]; len(last.Sessions) != 0 || len(last.Deliveries) != 0 {
		t.Fatalf("the last report still lists %d sessions and %d deliveries", len(last.Sessions), len(last.Deliveries))
	}
	if n.Tracker.ActiveCount() != 0 {
		t.Fatal("sessions left after stop")
	}

	// A core that does not take the final report is an error, not a hang.
	failing := newKeyOnlyNode(t)
	failing.core.failReport = errors.New("core down")
	ctx2, cancel2 := context.WithCancel(t.Context())
	failing.Start(ctx2)
	cancel2()
	if err := failing.Stop(stopCtx); err == nil {
		t.Fatal("stop reported no error although the core took no report")
	}
}
