package nodee2e

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"

	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/nodecontrol"
	"github.com/Silo-Server/silo-server/internal/nodepool"
	"github.com/Silo-Server/silo-server/internal/nodesessions"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/proxy"
)

// Rows of the proxies that serve from the database.
const (
	databaseProxyID = 21
	shadowProxyID   = 22
)

// databaseRuntime is the configuration a database proxy's watcher gives it:
// the deployment's settings, the shared secret included, and its row.
type databaseRuntime struct {
	cfg *config.Config
	id  int
}

func (r databaseRuntime) Config() *config.Config            { return r.cfg }
func (r databaseRuntime) NodeRowID() (int, bool)            { return r.id, true }
func (r databaseRuntime) ForceReload(context.Context) error { return nil }

// ownKey is a database proxy's own node key, as its credential registry
// answers it.
type ownKey struct {
	id  int
	key string
}

func (k ownKey) LoadedProxyKey(id int) string {
	if id != k.id {
		return ""
	}
	return k.key
}
func (k ownKey) ReloadProxyKey(id int) string { return k.LoadedProxyKey(id) }

// shadowPoster sends a shadow proxy's reports as shadow reports and keeps
// what was sent.
type shadowPoster struct {
	client *nodecontrol.Client
	mu     sync.Mutex
	sent   [][]byte
}

func (s *shadowPoster) PostReport(ctx context.Context, report []byte) error {
	s.mu.Lock()
	s.sent = append(s.sent, append([]byte(nil), report...))
	s.mu.Unlock()
	_, err := s.client.PostShadowReport(ctx, report)
	return err //nolint:wrapcheck // the client's error, as the reporter reads it
}

func (s *shadowPoster) last(t *testing.T) (nodecontrol.Report, []byte) {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.sent) == 0 {
		t.Fatal("no shadow report sent")
	}
	raw := s.sent[len(s.sent)-1]
	var report nodecontrol.Report
	if err := json.Unmarshal(raw, &report); err != nil {
		t.Fatal(err)
	}
	return report, raw
}

// databaseProxy is a proxy that serves from the database, as every proxy did
// before the modes: it holds the shared secret, verifies HS256 stream tokens
// with it, reads grants and deny markers from the deployment's Redis, checks
// login sessions itself and writes its own session records to Redis. With
// shadow it also holds a node key and sends shadow reports beside them
// (SILO_PROXY_CONTROL=shadow).
type databaseProxy struct {
	id   int
	key  string
	http *httptest.Server

	server  *proxy.Server
	tracker *nodesessions.Tracker
	// The shadow control plane; nil on a plain database proxy.
	client *nodecontrol.Client
	poster *shadowPoster
	shadow *nodecontrol.Reporter
}

func (p *databaseProxy) url() string { return p.http.URL }

// startDatabaseProxy starts a database proxy wired as the proxy branch of
// cmd/silo's main wires one, on the cluster's Redis.
func (c *cluster) startDatabaseProxy(t *testing.T, id int, shadow bool) *databaseProxy {
	t.Helper()
	p := &databaseProxy{id: id}
	var handler http.Handler
	p.http = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { handler.ServeHTTP(w, r) }))
	name := "proxy-" + strconv.Itoa(id)

	c.settingsMu.Lock()
	settings := maps.Clone(c.settings)
	c.settingsMu.Unlock()
	cfg, err := config.LoadFromDB(settings)
	if err != nil {
		t.Fatal(err)
	}
	url := "http://" + p.http.Listener.Addr().String()
	row := nodepool.Node{ID: id, Name: name, Type: nodepool.NodeTypeProxy, URL: url, Enabled: true}

	p.tracker = nodesessions.NewTracker(c.redis, url, name, nodepool.NodeTypeProxy)
	p.server = proxy.NewServer(databaseRuntime{cfg: cfg, id: id}, p.tracker)
	p.server.SetMediaGrantAuthority(c.grantStore, c.logins)
	p.server.SetStreamDeny(playback.NewStreamDeny(c.redis))
	p.server.SetOpenStreams(playback.NewOpenStreams())
	control := proxy.ControlDatabase
	signedWith := coreJWTSecret
	if shadow {
		control = proxy.ControlShadow
		p.key = c.nodes.add(t, row)
		signedWith = p.key
		p.server.SetOwnNodeKeys(ownKey{id: id, key: p.key})
		if p.client, err = nodecontrol.NewClient(c.replicas[0].http.URL, p.key); err != nil {
			t.Fatal(err)
		}
		p.poster = &shadowPoster{client: p.client}
		p.shadow = nodecontrol.NewReporter(p.poster, nil, nil)
		p.shadow.SetSessionReports(p.tracker.ReportSnapshot)
		p.shadow.SetShadow(true)
	} else {
		c.nodes.addKeyless(row)
	}
	p.server.SetControlStatus(func() proxy.ControlStatus { return proxy.ControlStatus{Control: control} })
	handler = p.server.Handler()
	p.http.Start()
	t.Cleanup(p.http.Close)
	c.sweepCapabilities(t, id, p.http.URL, signedWith)
	return p
}

// proxyHealth is what a proxy's unsigned health says about its control
// plane.
type proxyHealth struct {
	Status      string `json:"status"`
	Control     string `json:"control"`
	NodeKeyAuth bool   `json:"node_key_auth"`
	KeyRejected bool   `json:"key_rejected"`
}

func readHealth(t *testing.T, baseURL string) proxyHealth {
	t.Helper()
	status, _, body := do(t, newRequest(t, http.MethodGet, baseURL+"/api/v1/health", nil))
	var health proxyHealth
	if err := json.Unmarshal(body, &health); status != http.StatusOK || err != nil {
		t.Fatalf("health = %d %s", status, body)
	}
	return health
}
