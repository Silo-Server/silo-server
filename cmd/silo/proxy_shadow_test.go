package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/redis/go-redis/v9"

	"github.com/Silo-Server/silo-server/internal/cache"
	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/httpstream"
	"github.com/Silo-Server/silo-server/internal/nodeconfig"
	"github.com/Silo-Server/silo-server/internal/nodecontrol"
	"github.com/Silo-Server/silo-server/internal/nodepool"
	"github.com/Silo-Server/silo-server/internal/nodesessions"
	"github.com/Silo-Server/silo-server/internal/opslog"
	"github.com/Silo-Server/silo-server/internal/proxy"
)

// These tests run a database-backed proxy's shadow control plane against the
// core's real node control routes over HTTP, with the core's Redis on
// miniredis and its stream_nodes rows faked.

const (
	shadowProxyID  = 3
	shadowProxyURL = "http://edge-3:8090"
)

// shadowCoreNodes is the core's stream_nodes rows and keys, and the registrar
// that applies declarations to them.
type shadowCoreNodes struct {
	mu       sync.Mutex
	row      nodepool.Node
	key      string
	declared []nodepool.UpdateNodeInput
}

func (n *shadowCoreNodes) GetByID(_ context.Context, id int) (*nodepool.Node, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if id != n.row.ID {
		return nil, nodepool.ErrNodeNotFound
	}
	row := n.row
	return &row, nil
}

func (n *shadowCoreNodes) Identity(id int) (nodepool.Identity, bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if id != n.row.ID {
		return nodepool.Identity{}, false
	}
	return nodepool.Identity{ID: n.row.ID, Name: n.row.Name, Type: n.row.Type, URL: n.row.URL}, true
}

func (n *shadowCoreNodes) NodeKey(id int) (string, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if id != n.row.ID || n.key == "" {
		return "", nodepool.ErrNoNodeKey
	}
	return n.key, nil
}

func (n *shadowCoreNodes) ReloadNodeKey(id int) (string, error) { return n.NodeKey(id) }

func (n *shadowCoreNodes) DeclareNode(_ context.Context, id int, input nodepool.UpdateNodeInput) (*nodepool.Node, bool, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.declared = append(n.declared, input)
	row := n.row
	return &row, false, nil
}

func (n *shadowCoreNodes) declarations() []nodepool.UpdateNodeInput {
	n.mu.Lock()
	defer n.mu.Unlock()
	return slices.Clone(n.declared)
}

type shadowDiscardLogs struct{}

func (shadowDiscardLogs) InsertNodeBatch(context.Context, string, []opslog.Entry) error { return nil }

type shadowDiscardBus struct{}

func (shadowDiscardBus) Publish(context.Context, string, cache.Event) error          { return nil }
func (shadowDiscardBus) Subscribe(context.Context, string, cache.EventHandler) error { return nil }
func (shadowDiscardBus) Close() error                                                { return nil }

// shadowCluster is a core and the database side of one proxy: its watcher
// and its Redis-backed session tracker.
type shadowCluster struct {
	t         *testing.T
	coreRedis *miniredis.Miniredis
	nodes     *shadowCoreNodes
	settingMu sync.Mutex
	settings  map[string]string
	reportMu  sync.Mutex
	reports   []nodecontrol.Report
	coreURL   string
	key       string
	watcher   *nodeconfig.Watcher
	tracker   *nodesessions.Tracker
}

func newShadowCluster(t *testing.T) *shadowCluster {
	t.Helper()
	coreRedis := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: coreRedis.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	key, err := nodepool.GenerateNodeKey(shadowProxyID)
	if err != nil {
		t.Fatal(err)
	}
	c := &shadowCluster{
		t: t, coreRedis: coreRedis, key: key,
		nodes: &shadowCoreNodes{
			row: nodepool.Node{ID: shadowProxyID, Name: "edge-3", Type: nodepool.NodeTypeProxy, URL: shadowProxyURL, Enabled: true},
			key: key,
		},
		settings: map[string]string{
			"playback.transcode_dir":         "/var/silo/transcode",
			"clientip.trusted_proxies":       "10.0.0.0/8",
			"download.server_bandwidth_mbps": "800",
			"download.user_bandwidth_mbps":   "40",
			"server.log_level":               "debug",
			"auth.jwt_secret":                "shared-secret",
		},
	}
	core := nodecontrol.NewServer(nodecontrol.Options{
		Nodes: c.nodes, Identities: c.nodes, Redis: rdb, Logs: shadowDiscardLogs{}, Events: shadowDiscardBus{}, Registrar: c.nodes,
		Settings: func(context.Context) (map[string]string, error) {
			c.settingMu.Lock()
			defer c.settingMu.Unlock()
			return maps.Clone(c.settings), nil
		},
	})
	// The routes as internal/api's router mounts them for both kinds of node.
	mux := http.NewServeMux()
	mux.Handle("GET "+nodecontrol.PathConfig, core.LimitNode(http.HandlerFunc(core.HandleConfig)))
	mux.Handle("PUT "+nodecontrol.PathRegistration, core.LimitNodeRegistration(http.HandlerFunc(core.HandleRegistration)))
	mux.Handle("POST "+nodecontrol.PathReport, c.captureReports(core.LimitNode(http.HandlerFunc(core.HandleReport))))
	coreHTTP := httptest.NewServer(nodecontrol.RequireNode(c.nodes)(mux))
	t.Cleanup(coreHTTP.Close)
	c.coreURL = coreHTTP.URL

	// The proxy's database side, as the proxy branch of main wires it.
	c.watcher = nodeconfig.NewWatcher(nil, nil, nil, nodeconfig.BootstrapOverrides{})
	c.watcher.PinNodeRow(shadowProxyID, shadowProxyURL)
	c.setWatcherSettings(c.coreSettings())
	proxyRedis := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
	t.Cleanup(func() { _ = proxyRedis.Close() })
	c.tracker = nodesessions.NewTracker(proxyRedis, shadowProxyURL, "edge-3", "proxy")
	return c
}

// captureReports keeps every report body the core receives, decoded.
func (c *shadowCluster) captureReports(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			c.t.Error(err)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		plain := body
		if r.Header.Get("Content-Encoding") == "gzip" {
			reader, gzErr := gzip.NewReader(bytes.NewReader(body))
			if gzErr != nil {
				c.t.Error(gzErr)
				return
			}
			if plain, err = io.ReadAll(reader); err != nil {
				c.t.Error(err)
				return
			}
		}
		var report nodecontrol.Report
		if err := json.Unmarshal(plain, &report); err != nil {
			c.t.Error(err)
			return
		}
		c.reportMu.Lock()
		c.reports = append(c.reports, report)
		c.reportMu.Unlock()
		next.ServeHTTP(w, r)
	})
}

func (c *shadowCluster) coreSettings() map[string]string {
	c.settingMu.Lock()
	defer c.settingMu.Unlock()
	return maps.Clone(c.settings)
}

func (c *shadowCluster) setCoreSetting(key, value string) {
	c.settingMu.Lock()
	defer c.settingMu.Unlock()
	c.settings[key] = value
}

// setWatcherSettings gives the proxy's watcher the config it would load from
// settings.
func (c *shadowCluster) setWatcherSettings(settings map[string]string) {
	c.t.Helper()
	cfg, err := config.LoadFromDB(settings)
	if err != nil {
		c.t.Fatal(err)
	}
	normalizeLoadedConfig(cfg)
	c.watcher.SetConfigForTest(cfg)
}

func (c *shadowCluster) getenv(extra map[string]string) func(string) string {
	env := map[string]string{"SILO_CORE_URL": c.coreURL, "SILO_NODE_KEY": c.key}
	maps.Copy(env, extra)
	return func(name string) string { return env[name] }
}

func (c *shadowCluster) shadow(registration nodecontrol.Registration) *proxyShadow {
	c.t.Helper()
	client, err := nodecontrol.NewClient(c.coreURL, c.key)
	if err != nil {
		c.t.Fatal(err)
	}
	return newProxyShadow(client, c.watcher, c.tracker, nil, registration, normalizeLoadedConfig)
}

func (c *shadowCluster) shadowReports() []nodecontrol.Report {
	c.reportMu.Lock()
	defer c.reportMu.Unlock()
	return slices.Clone(c.reports)
}

func TestProxyShadowEnvIsOptIn(t *testing.T) {
	key, err := nodepool.GenerateNodeKey(shadowProxyID)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name             string
		env              map[string]string
		enabled, refused bool
	}{
		{name: "neither", env: map[string]string{}},
		{name: "core URL only", env: map[string]string{"SILO_CORE_URL": "http://core:8080"}, refused: true},
		{name: "key only", env: map[string]string{"SILO_NODE_KEY": key}, refused: true},
		{name: "malformed key", env: map[string]string{"SILO_CORE_URL": "http://core:8080", "SILO_NODE_KEY": "not-a-key"}, refused: true},
		{name: "both", env: map[string]string{"SILO_CORE_URL": "http://core:8080", "SILO_NODE_KEY": key}, enabled: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, enabled, err := loadProxyShadowEnv(func(name string) string { return tc.env[name] })
			if enabled != tc.enabled || (err != nil) != tc.refused {
				t.Fatalf("enabled %v, error %v; want enabled %v, refused %v", enabled, err, tc.enabled, tc.refused)
			}
		})
	}
}

// A field the document gives another value than the watcher counts by name
// once it has differed for longer than a reload takes, and stops counting
// when the two agree; a key of another node sends nothing.
func TestProxyShadowCountsConfigMismatchesByField(t *testing.T) {
	c := newShadowCluster(t)
	c.setCoreSetting("download.user_bandwidth_mbps", "20")
	shadow := c.shadow(nodecontrol.Registration{})
	now := time.Unix(1_700_000_000, 0)
	shadow.now = func() time.Time { return now }
	const field = "download.user_bandwidth_bps"
	counted := func(name string) float64 { return testutil.ToFloat64(proxyShadowMismatches.WithLabelValues(name)) }
	before, otherBefore := counted(field), counted("playback.transcode_dir")

	if !shadow.check(t.Context()) {
		t.Fatal("the key is this proxy's own")
	}
	if status := shadow.controlStatus().Shadow; status.ConfigMatch || len(status.ConfigMismatches) != 0 || counted(field) != before {
		t.Fatalf("a fresh difference counted at once: %+v", status)
	}
	now = now.Add(proxyShadowMismatchGrace)
	shadow.check(t.Context())
	status := shadow.controlStatus().Shadow
	if counted(field) != before+1 || !slices.Equal(status.ConfigMismatches, []string{field}) || status.Config.Outcome != shadowOutcomeOK {
		t.Fatalf("mismatch counted %v (from %v), status %+v; want %s counted once", counted(field), before, status, field)
	}
	if counted("playback.transcode_dir") != otherBefore {
		t.Fatal("a field that agrees was counted")
	}

	// The watcher catches up.
	c.setWatcherSettings(c.coreSettings())
	now = now.Add(proxyShadowCheckInterval)
	shadow.check(t.Context())
	if status := shadow.controlStatus().Shadow; !status.ConfigMatch || len(status.ConfigMismatches) != 0 || counted(field) != before+1 {
		t.Fatalf("after the watcher agreed: %+v, counted %v", status, counted(field))
	}

	// A key that names another node than the proxy's row.
	c.watcher.PinNodeRow(shadowProxyID+1, "http://edge-4:8090")
	other := c.shadow(nodecontrol.Registration{})
	idBefore, declaredBefore := counted(shadowFieldNodeID), len(c.nodes.declarations())
	if other.check(t.Context()) {
		t.Fatal("a key of another node passed the identity check")
	}
	if counted(shadowFieldNodeID) != idBefore+1 || len(c.nodes.declarations()) != declaredBefore || !other.controlStatus().Shadow.Config.At.IsZero() {
		t.Fatal("a key of another node was not counted, or the shadow called the core with it")
	}
}

// Shadow reports carry the tracker's sessions and delivery records, marked
// shadow, and the core keeps nothing of them but their fence. What an
// accepted shadow report carried is acknowledged, as a real one's: the
// delivery record is not sent again, and the session, once it ends, is not
// listed for the minute an unacknowledged record would keep it. The proxy's
// declaration reaches the core's registration route.
//
// It waits for the reporter's first one-second tick.
func TestProxyShadowReportsTheTrackersRecords(t *testing.T) {
	c := newShadowCluster(t)
	release := c.tracker.Hold(t.Context(), nodesessions.SessionInfo{SessionID: "play-1", Type: "direct_play"})
	defer release(context.Background())
	c.tracker.RecordDelivery("play-1", httpstream.WholeStream)
	srv := proxy.NewServer(c.watcher, c.tracker)

	stop := startProxyShadow(t.Context(), c.getenv(map[string]string{"SILO_NODE_PUBLIC_URL": "https://edge-3.example"}), c.watcher, c.tracker, nil, srv)
	defer stop()
	waitFor(t, "a shadow report", 10*time.Second, func() bool { return len(c.shadowReports()) > 0 })
	report := c.shadowReports()[0]
	if !report.Shadow {
		t.Fatal("the report is not marked shadow")
	}
	if len(report.Sessions) != 1 || report.Sessions[0].SessionID != "play-1" {
		t.Fatalf("sessions %+v, want the held session", report.Sessions)
	}
	if len(report.Deliveries) != 1 || report.Deliveries[0].SessionID != "play-1" || report.Deliveries[0].Kind != nodesessions.DeliveryKindMedia {
		t.Fatalf("deliveries %+v, want the media record", report.Deliveries)
	}
	waitFor(t, "the report's outcome", 10*time.Second, func() bool { return c.shadowStatus(srv).Report.Outcome != "" })
	if status := c.shadowStatus(srv); status.Report.Outcome != shadowOutcomeOK || status.Registration.Outcome != shadowOutcomeOK {
		t.Fatalf("status %+v, want the report and registration accepted", status)
	}
	waitFor(t, "a second report", 10*time.Second, func() bool { return len(c.shadowReports()) > 1 })
	if again := c.shadowReports()[1]; len(again.Deliveries) != 0 {
		t.Fatalf("the next report carries %+v again; the accepted one was not acknowledged", again.Deliveries)
	}
	release(context.Background())
	sent := len(c.shadowReports())
	waitFor(t, "a report without the ended session", 10*time.Second, func() bool {
		reports := c.shadowReports()
		return len(reports) > sent+1 && len(reports[len(reports)-1].Sessions) == 0
	})
	stop()

	if keys := c.coreRedis.Keys(); !slices.Equal(keys, []string{"silo:nodereport:3:shadow"}) {
		t.Fatalf("core Redis keys %v, want only the shadow fence", keys)
	}
	// The proxy registers, but its key cannot set public_url: the core drops
	// it, and the proxy's database declaration stays the one that sets it.
	declared := c.nodes.declarations()
	if len(declared) == 0 || declared[0].PublicURL != nil {
		t.Fatalf("declarations %+v, want a registration without the proxy's public URL", declared)
	}
}

// shadowStatus reads the shadow state the proxy's signed /status serves.
func (c *shadowCluster) shadowStatus(srv *proxy.Server) proxy.ShadowStatus {
	c.t.Helper()
	status := c.health(srv, "/status")
	if status.Shadow == nil {
		c.t.Fatal("/status carries no shadow state")
	}
	return *status.Shadow
}

type shadowHealthBody struct {
	Status      string              `json:"status"`
	KeyRejected bool                `json:"key_rejected"`
	Control     string              `json:"control"`
	Shadow      *proxy.ShadowStatus `json:"shadow"`
}

// health reads one of the proxy's own routes, signed as the core signs its
// admin calls.
func (c *shadowCluster) health(srv *proxy.Server, path string) shadowHealthBody {
	c.t.Helper()
	req := httptest.NewRequestWithContext(c.t.Context(), http.MethodGet, path, nil)
	if path != "/api/v1/health" {
		req.Header.Set("Authorization", "Bearer "+c.watcher.Config().Auth.JWTSecret)
	}
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		c.t.Fatalf("%s answered %d: %s", path, rec.Code, rec.Body.String())
	}
	var body shadowHealthBody
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		c.t.Fatal(err)
	}
	return body
}

// A core that refuses the key or never answers is counted and shown in
// status, while the proxy stays healthy, starts at once and stops promptly.
func TestProxyShadowNeverAffectsServing(t *testing.T) {
	c := newShadowCluster(t)
	srv := proxy.NewServer(c.watcher, c.tracker)

	// The core holds another key for this proxy: a rotated key.
	rotated, err := nodepool.GenerateNodeKey(shadowProxyID)
	if err != nil {
		t.Fatal(err)
	}
	c.nodes.mu.Lock()
	c.nodes.key = rotated
	c.nodes.mu.Unlock()
	unauthorized := testutil.ToFloat64(proxyShadowCalls.WithLabelValues(shadowCallRegistration, shadowOutcomeUnauthorized))
	stopRefused := startProxyShadow(t.Context(), c.getenv(nil), c.watcher, c.tracker, nil, srv)
	defer stopRefused()
	// The first check runs at once and ends with the registration.
	waitFor(t, "the first check", 10*time.Second, func() bool { return c.shadowStatus(srv).Registration.Outcome != "" })
	if status := c.shadowStatus(srv); status.Config.Outcome != shadowOutcomeUnauthorized || status.Registration.Outcome != shadowOutcomeUnauthorized {
		t.Fatalf("status %+v, want both calls unauthorized", status)
	}
	if got := testutil.ToFloat64(proxyShadowCalls.WithLabelValues(shadowCallRegistration, shadowOutcomeUnauthorized)); got != unauthorized+1 {
		t.Fatalf("refused registrations counted %v, want %v", got, unauthorized+1)
	}
	health := c.health(srv, "/api/v1/health")
	if health.Status != "ok" || health.KeyRejected || health.Control != proxy.ControlShadow {
		t.Fatalf("health %+v: a refused shadow key must leave the proxy healthy", health)
	}
	stopRefused()

	// A core that never answers.
	hung := make(chan struct{})
	hangingCore := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-hung:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(hangingCore.Close)
	t.Cleanup(func() { close(hung) })
	hangingSrv := proxy.NewServer(c.watcher, c.tracker)
	started := time.Now()
	stop := startProxyShadow(t.Context(), func(name string) string {
		return map[string]string{"SILO_CORE_URL": hangingCore.URL, "SILO_NODE_KEY": c.key}[name]
	}, c.watcher, c.tracker, nil, hangingSrv)
	if health := c.health(hangingSrv, "/api/v1/health"); health.Status != "ok" || health.Control != proxy.ControlShadow {
		t.Fatalf("health %+v while the core hangs", health)
	}
	stop()
	if elapsed := time.Since(started); elapsed > proxyShadowStopTimeout {
		t.Fatalf("starting and stopping against a hung core took %v", elapsed)
	}

	// Without the variables nothing runs and health says nothing.
	plain := proxy.NewServer(c.watcher, c.tracker)
	startProxyShadow(t.Context(), func(string) string { return "" }, c.watcher, c.tracker, nil, plain)()
	if health := c.health(plain, "/api/v1/health"); health.Control != "" {
		t.Fatalf("health %+v: control set without shadow mode", health)
	}
}

// Reports go out only while the key names the proxy's row: once the watcher
// resolves the proxy to another row the reporter stops, stays stopped through
// later checks, and starts again when the two agree.
func TestProxyShadowReportsOnlyWhileTheKeyIsTheRows(t *testing.T) {
	interval := proxyShadowCheckInterval
	proxyShadowCheckInterval = 20 * time.Millisecond
	t.Cleanup(func() { proxyShadowCheckInterval = interval })
	c := newShadowCluster(t)
	srv := proxy.NewServer(c.watcher, c.tracker)
	stop := startProxyShadow(t.Context(), c.getenv(nil), c.watcher, c.tracker, nil, srv)
	defer stop()
	waitFor(t, "a shadow report", 10*time.Second, func() bool { return len(c.shadowReports()) > 0 })

	c.watcher.PinNodeRow(shadowProxyID+1, "http://edge-4:8090")
	waitFor(t, "the reporter to stop", 10*time.Second, func() bool { return !c.shadowStatus(srv).Reporting })
	idChecks := func() float64 { return testutil.ToFloat64(proxyShadowMismatches.WithLabelValues(shadowFieldNodeID)) }
	settled := idChecks()
	waitFor(t, "a check with the other row", 10*time.Second, func() bool { return idChecks() > settled })
	sent, checks := len(c.shadowReports()), idChecks()
	waitFor(t, "three more checks with the other row", 10*time.Second, func() bool { return idChecks() >= checks+3 })
	if got := len(c.shadowReports()); got != sent || c.shadowStatus(srv).Reporting {
		t.Fatalf("%d reports sent while the key named another node than the row", got-sent)
	}

	c.watcher.PinNodeRow(shadowProxyID, shadowProxyURL)
	waitFor(t, "reports to resume", 10*time.Second, func() bool { return len(c.shadowReports()) > sent })
}

// shadowPanickingWatcher is the proxy's watcher with a NodeRowID that panics
// while panics is set.
type shadowPanickingWatcher struct {
	*nodeconfig.Watcher
	panics bool
}

func (w shadowPanickingWatcher) NodeRowID() (int, bool) {
	if w.panics {
		panic("injected watcher panic")
	}
	return w.Watcher.NodeRowID()
}

// shadowPanickingSessions is a tracker whose ReportSnapshot panics.
type shadowPanickingSessions struct{ *nodesessions.Tracker }

func (shadowPanickingSessions) ReportSnapshot() *nodesessions.SessionReport {
	panic("injected tracker panic")
}

// A panic in the checks or in the reporter stops the shadow, is counted and
// shown, and leaves the proxy serving and healthy.
func TestProxyShadowPanicStopsOnlyTheShadow(t *testing.T) {
	for _, tc := range []struct {
		name     string
		watcher  func(*nodeconfig.Watcher) proxyShadowConfig
		sessions func(*nodesessions.Tracker) proxyShadowSessions
	}{
		{name: "checks",
			watcher:  func(w *nodeconfig.Watcher) proxyShadowConfig { return shadowPanickingWatcher{Watcher: w, panics: true} },
			sessions: func(tr *nodesessions.Tracker) proxyShadowSessions { return tr }},
		{name: "reports",
			watcher:  func(w *nodeconfig.Watcher) proxyShadowConfig { return w },
			sessions: func(tr *nodesessions.Tracker) proxyShadowSessions { return shadowPanickingSessions{tr} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newShadowCluster(t)
			srv := proxy.NewServer(c.watcher, c.tracker)
			panics := testutil.ToFloat64(proxyShadowPanics)
			stop := startProxyShadow(t.Context(), c.getenv(nil), tc.watcher(c.watcher), tc.sessions(c.tracker), nil, srv)
			waitFor(t, "the shadow to stop", 10*time.Second, func() bool { return c.shadowStatus(srv).Stopped == shadowStoppedPanic })
			if got := testutil.ToFloat64(proxyShadowPanics); got != panics+1 {
				t.Fatalf("panics counted %v, want %v", got, panics+1)
			}
			if health := c.health(srv, "/api/v1/health"); health.Status != "ok" {
				t.Fatalf("health %+v after a shadow panic", health)
			}
			stopped := make(chan struct{})
			go func() { stop(); close(stopped) }()
			select {
			case <-stopped:
			case <-time.After(proxyShadowStopTimeout):
				t.Fatal("stop did not return after a shadow panic")
			}
		})
	}
}

// A report the identity gate holds back is not accepted, so it acknowledges
// nothing: the records it would have carried go out once the key and the row
// agree again. The checks are spaced out of the test's way, so the poster's
// own gate, not a check, is what stops the reports.
func TestProxyShadowHeldBackReportAcknowledgesNothing(t *testing.T) {
	interval := proxyShadowCheckInterval
	proxyShadowCheckInterval = time.Hour
	t.Cleanup(func() { proxyShadowCheckInterval = interval })
	c := newShadowCluster(t)
	srv := proxy.NewServer(c.watcher, c.tracker)
	stop := startProxyShadow(t.Context(), c.getenv(nil), c.watcher, c.tracker, nil, srv)
	defer stop()
	waitFor(t, "a shadow report", 10*time.Second, func() bool { return len(c.shadowReports()) > 0 })

	release := c.tracker.Hold(t.Context(), nodesessions.SessionInfo{SessionID: "play-2", Type: "direct_play"})
	defer release(context.Background())
	c.tracker.RecordDelivery("play-2", httpstream.WholeStream)
	c.watcher.PinNodeRow(shadowProxyID+1, "http://edge-4:8090")
	waitFor(t, "the poster to stop the reporter", 10*time.Second, func() bool { return !c.shadowStatus(srv).Reporting })

	carried := false
	for _, report := range c.shadowReports() {
		for _, record := range report.Deliveries {
			carried = carried || record.SessionID == "play-2"
		}
	}
	pending := slices.ContainsFunc(c.tracker.ReportSnapshot().Deliveries, func(record nodesessions.DeliveryRecord) bool {
		return record.SessionID == "play-2"
	})
	if pending == carried {
		t.Fatalf("play-2's record sent %v and still pending %v: only an accepted report may acknowledge it", carried, pending)
	}
}
