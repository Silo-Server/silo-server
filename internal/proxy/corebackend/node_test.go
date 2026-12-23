package corebackend_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/nodeauth/nodeauthtest"
	"github.com/Silo-Server/silo-server/internal/nodecontrol"
	"github.com/Silo-Server/silo-server/internal/nodepool"
	"github.com/Silo-Server/silo-server/internal/noderouting"
	"github.com/Silo-Server/silo-server/internal/playback"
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
}

func (d *nodeDocument) Config() *config.Config            { return d.cfg }
func (d *nodeDocument) NodeRowID() (int, bool)            { return d.id, d.id > 0 }
func (d *nodeDocument) ForceReload(context.Context) error { return nil }
func (d *nodeDocument) Proxy() *nodecontrol.ProxyConfig   { return d.section }
func (d *nodeDocument) StreamTokenKeys() streamtoken.KeySet {
	return d.section.TokenKeys()
}
func (d *nodeDocument) KeyRejected() bool { return d.rejected }
func (d *nodeDocument) NodeName() string  { return "edge-11" }
func (d *nodeDocument) NodeURL() string   { return "http://edge-11:8090" }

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
