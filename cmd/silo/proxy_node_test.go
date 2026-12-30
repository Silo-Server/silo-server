package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/go-chi/chi/v5"
	"github.com/redis/go-redis/v9"

	"github.com/Silo-Server/silo-server/internal/cache"
	"github.com/Silo-Server/silo-server/internal/nodeauth/nodeauthtest"
	"github.com/Silo-Server/silo-server/internal/nodecontrol"
	"github.com/Silo-Server/silo-server/internal/nodepool"
	"github.com/Silo-Server/silo-server/internal/noderouting"
	"github.com/Silo-Server/silo-server/internal/nodesessions"
	"github.com/Silo-Server/silo-server/internal/opslog"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/proxy"
	"github.com/Silo-Server/silo-server/internal/streamtoken"
)

const (
	proxyNodeSigningKeyID = "st1-0123456789abcdef0123456789abcdef"
	proxyNodeID           = 3
	proxyNodeURL          = "http://edge-3:8090"
)

func envOf(values map[string]string) func(string) string {
	return func(name string) string { return values[name] }
}

// proxyCoreNodes is the core's stream_nodes row and key, and the registrar
// that takes declarations for it.
type proxyCoreNodes struct {
	mu       sync.Mutex
	row      nodepool.Node
	key      string
	declared []nodepool.UpdateNodeInput
}

func (n *proxyCoreNodes) GetByID(_ context.Context, id int) (*nodepool.Node, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if id != n.row.ID {
		return nil, nodepool.ErrNodeNotFound
	}
	row := n.row
	return &row, nil
}

func (n *proxyCoreNodes) Identity(id int) (nodepool.Identity, bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if id != n.row.ID {
		return nodepool.Identity{}, false
	}
	return nodepool.Identity{ID: n.row.ID, Name: n.row.Name, Type: n.row.Type, URL: n.row.URL}, true
}

func (n *proxyCoreNodes) NodeKey(id int) (string, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if id != n.row.ID || n.key == "" {
		return "", nodepool.ErrNoNodeKey
	}
	return n.key, nil
}

func (n *proxyCoreNodes) ReloadNodeKey(id int) (string, error) { return n.NodeKey(id) }

func (n *proxyCoreNodes) DeclareNode(_ context.Context, _ int, input nodepool.UpdateNodeInput) (*nodepool.Node, bool, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.declared = append(n.declared, input)
	row := n.row
	return &row, false, nil
}

func (n *proxyCoreNodes) declarations() []nodepool.UpdateNodeInput {
	n.mu.Lock()
	defer n.mu.Unlock()
	return slices.Clone(n.declared)
}

type discardLogs struct{}

func (discardLogs) InsertNodeBatch(context.Context, string, []opslog.Entry) error { return nil }

type discardBus struct{}

func (discardBus) Publish(context.Context, string, cache.Event) error          { return nil }
func (discardBus) Subscribe(context.Context, string, cache.EventHandler) error { return nil }
func (discardBus) Close() error                                                { return nil }

// proxyNodeCore is a core for one proxy: the real node control
// routes behind the real node authentication, over miniredis, with one
// stream_nodes row and the core's Ed25519 signing key.
type proxyNodeCore struct {
	*httptest.Server
	nodes   *proxyCoreNodes
	key     string
	private ed25519.PrivateKey
	media   string

	mu      sync.Mutex
	reports []nodecontrol.Report
	paths   map[string]int
}

type admitEverything struct{}

func (admitEverything) SyncProxy(context.Context, int, nodecontrol.ProxySyncRequest) (*nodecontrol.ProxySyncResponse, error) {
	return &nodecontrol.ProxySyncResponse{}, nil
}

func newProxyNodeCore(t *testing.T, nodeType string) *proxyNodeCore {
	t.Helper()
	rdb := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	key := nodeKeyFor(t, proxyNodeID)
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	ffmpeg := filepath.Join(dir, "ffmpeg")
	script := "#!/bin/sh\ncase \"$*\" in\n  *-bsfs*) echo 'dovi_rpu' ;;\n  *-encoders*) printf ' V..... libx264 H.264\\n A..... aac AAC\\n' ;;\nesac\nexit 0\n"
	if err := os.WriteFile(ffmpeg, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	media := filepath.Join(dir, "movie.mp4")
	if err := os.WriteFile(media, []byte("the movie's bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	core := &proxyNodeCore{
		key: key, private: private, media: media, paths: map[string]int{},
		nodes: &proxyCoreNodes{
			row: nodepool.Node{ID: proxyNodeID, Name: "edge-3", Type: nodeType, URL: proxyNodeURL, Enabled: true},
			key: key,
		},
	}
	settings := map[string]string{
		"playback.ffmpeg_path":   ffmpeg,
		"playback.transcode_dir": filepath.Join(dir, "transcode"),
		"auth.jwt_secret":        proxyNodeSharedSecret,
	}
	server := nodecontrol.NewServer(nodecontrol.Options{
		Nodes: core.nodes, Identities: core.nodes, Redis: rdb, Logs: discardLogs{}, Events: discardBus{}, Registrar: core.nodes,
		Settings:        func(context.Context) (map[string]string, error) { return maps.Clone(settings), nil },
		StreamTokenKeys: func() streamtoken.KeySet { return streamtoken.KeySet{{ID: proxyNodeSigningKeyID, Key: public}} },
		Proxy:           nodecontrol.ProxyOptions{Sync: admitEverything{}},
	})
	// The routes as internal/api's router mounts them.
	r := chi.NewRouter()
	r.Use(core.count)
	r.Route("/api/internal/nodes/self", func(r chi.Router) {
		r.Use(nodecontrol.RequireNode(core.nodes))
		r.With(server.LimitNodeRegistration).Put("/registration", server.HandleRegistration)
		r.With(server.LimitNode).Get("/config", server.HandleConfig)
		r.With(server.LimitNode).Post("/report", server.HandleReport)
		r.With(server.LimitNode).Post("/logs", server.HandleLogs)
		r.Group(func(r chi.Router) {
			r.Use(nodecontrol.RequireNodeType(core.nodes, nodepool.NodeTypeProxy))
			r.With(server.LimitProxyAuthorize).Post("/proxy/authorize", server.HandleProxyAuthorize)
			r.With(server.LimitProxySync).Post("/proxy/sync", server.HandleProxySync)
			r.With(server.LimitNodePlayback).Post("/proxy/relay-permits", server.HandleProxyRelayPermit)
			r.With(server.LimitNodePlayback).Post("/proxy/download-budget", server.HandleProxyDownloadBudget)
			r.With(server.LimitNodePlayback).Post("/proxy/download-transfers", server.HandleProxyDownloadTransfers)
			r.With(server.LimitNode).Post("/proxy/artifact-missing", server.HandleProxyArtifactMissing)
		})
	})
	core.Server = httptest.NewServer(r)
	t.Cleanup(core.Close)
	return core
}

// count keeps how often each route was called and every report's content.
func (c *proxyNodeCore) count(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		report := readReport(r)
		c.mu.Lock()
		c.paths[r.Method+" "+r.URL.Path]++
		if report != nil {
			c.reports = append(c.reports, *report)
		}
		c.mu.Unlock()
		next.ServeHTTP(w, r)
	})
}

// readReport decodes the report a request to the report route carries and
// puts the body back; nil for any other request.
func readReport(r *http.Request) *nodecontrol.Report {
	if r.URL.Path != nodecontrol.PathReport {
		return nil
	}
	body, _ := io.ReadAll(r.Body)
	r.Body = io.NopCloser(bytes.NewReader(body))
	plain := body
	if r.Header.Get("Content-Encoding") == "gzip" {
		reader, err := gzip.NewReader(bytes.NewReader(body))
		if err != nil {
			return nil
		}
		plain, _ = io.ReadAll(reader)
	}
	var report nodecontrol.Report
	if json.Unmarshal(plain, &report) != nil {
		return nil
	}
	return &report
}

func (c *proxyNodeCore) calls(route string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.paths[route]
}

func (c *proxyNodeCore) sentReports() []nodecontrol.Report {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.reports)
}

// directToken is the token the core mints for a direct play through the
// proxy: Ed25519, bound to the proxy's row, its path sealed under its key.
func (c *proxyNodeCore) directToken(t *testing.T, session string) string {
	t.Helper()
	signer, err := streamtoken.NewEd25519Signer(proxyNodeSigningKeyID, c.private, func(int) (string, error) { return c.key, nil })
	if err != nil {
		t.Fatal(err)
	}
	token, err := signer.Sign(streamtoken.Claims{
		SessionID: session, UserID: 3, ProfileID: "profile-3", MediaFileID: 42, MediaPath: c.media,
		PlayMethod:      string(playback.PlayDirect),
		RoutingWorkload: string(noderouting.WorkloadDirectPlay), RoutingExecution: string(noderouting.ExecutionNone),
		RoutingEgress: string(noderouting.EgressProxy), RoutingEgressNodeID: proxyNodeID,
	}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	return token
}

// The node key format does not say which kind of node a key names. A
// proxy started with a transcode node's key reads that node's
// document, finds no proxy section and stops, before it declares anything:
// it must not rewrite the transcode node's row with a proxy's declaration.
func TestCoreProxyRejectsTranscodeKeyBeforeRegistration(t *testing.T) {
	core := newProxyNodeCore(t, nodepool.NodeTypeTranscode)
	env, err := loadProxyNodeEnv(envOf(map[string]string{"SILO_CORE_URL": core.URL, "SILO_NODE_KEY": core.key, "SILO_NODE_GROUP": "edge"}))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	node, err := startProxyNode(ctx, ctx, env, testListen)
	if !errors.Is(err, errNotAProxyKey) || node != nil {
		t.Fatalf("started with a transcode node's key: node %v, error %v", node != nil, err)
	}
	if n := core.calls("PUT " + nodecontrol.PathRegistration); n != 0 || len(core.nodes.declarations()) != 0 {
		t.Fatalf("the core received %d registrations from a key that is not a proxy's", n)
	}
}

// testListen binds a proxy's port as runProxyNode does, without
// the congestion settings.
func testListen(addr string) (net.Listener, error) {
	var config net.ListenConfig
	return config.Listen(context.Background(), "tcp", addr)
}

type proxyNodeHealth struct {
	Status      string `json:"status"`
	NodeKeyAuth bool   `json:"node_key_auth"`
	KeyRejected bool   `json:"key_rejected"`
	// NodeControlVersion must stay absent; see proxy's healthResponse.
	NodeControlVersion *int `json:"node_control_version"`
}

// proxyNodeProcess is a proxy running as its own process.
type proxyNodeProcess struct {
	cmd    *exec.Cmd
	exited chan error
	output *syncBuffer
	base   string
}

// startProxyNodeProcess runs this test binary as a proxy with exactly the
// given variables beside what the host needs (PATH, HOME, TMPDIR): none of
// the test process's own environment reaches it.
func startProxyNodeProcess(t *testing.T, port string, env ...string) *proxyNodeProcess {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestCoreProxyStartsWithOnlyURLAndNodeKeyFile$")
	cmd.Env = append([]string{"PATH=" + os.Getenv("PATH"), "HOME=" + t.TempDir(), "TMPDIR=" + t.TempDir(), "SILO_TEST_PROXY_NODE=1"}, env...)
	p := &proxyNodeProcess{cmd: cmd, exited: make(chan error, 1), output: &syncBuffer{}, base: "http://127.0.0.1:" + port}
	cmd.Stdout, cmd.Stderr = p.output, p.output
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { p.exited <- cmd.Wait() }()
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	return p
}

func (p *proxyNodeProcess) waitHealthy(t *testing.T) (proxyNodeHealth, map[string]json.RawMessage) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		select {
		case err := <-p.exited:
			t.Fatalf("proxy exited before it served health: %v\n%s", err, p.output.String())
		default:
		}
		if resp, err := http.Get(p.base + "/api/v1/health"); err == nil {
			body, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			var health proxyNodeHealth
			var raw map[string]json.RawMessage
			if resp.StatusCode == http.StatusOK && json.Unmarshal(body, &health) == nil && json.Unmarshal(body, &raw) == nil {
				return health, raw
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("proxy did not serve health\n%s", p.output.String())
		}
		time.Sleep(50 * time.Millisecond) //nolint:forbidigo // polls another process's health, which is the observable state
	}
}

func (p *proxyNodeProcess) get(t *testing.T, path string, prepare func(*http.Request)) (int, []byte) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, p.base+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if prepare != nil {
		prepare(req)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v\n%s", path, err, p.output.String())
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, body
}

func (p *proxyNodeProcess) stop(t *testing.T) {
	t.Helper()
	if err := p.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-p.exited:
		if err != nil {
			t.Fatalf("proxy exited with %v after SIGTERM\n%s", err, p.output.String())
		}
	case <-time.After(45 * time.Second):
		t.Fatalf("proxy did not stop on SIGTERM\n%s", p.output.String())
	}
}

// runAsProxyNodeProcess is the proxy process of
// TestCoreProxyStartsWithOnlyURLAndNodeKeyFile: the mode decision main makes
// before the bootstrap, then the proxy.
func runAsProxyNodeProcess() {
	if !proxyNodeMode() {
		fmt.Fprintln(os.Stderr, "not a proxy")
		os.Exit(3)
	}
	runProxyNode()
	os.Exit(0)
}

const proxyNodeSharedSecret = "the-shared-secret-a-proxy-never-sees"

// A proxy starts with MODE=proxy and three variables: the core URL, its
// node key (here from a file) and its port. It has no database, Redis or
// SECRET_KEY to read, declares itself over its key, serves health without
// posing as a transcode node, answers the core's signed requests with its
// own key only, serves a token the core signed for it, and on SIGTERM ends
// every loop and sends its last report. An environment that names a database
// and no key stops the process before it does anything.
func TestCoreProxyStartsWithOnlyURLAndNodeKeyFile(t *testing.T) {
	if os.Getenv("SILO_TEST_PROXY_NODE") == "1" {
		runAsProxyNodeProcess()
	}
	if testing.Short() {
		t.Skip("starts a proxy process")
	}
	core := newProxyNodeCore(t, nodepool.NodeTypeProxy)
	keyFile := filepath.Join(t.TempDir(), "proxy.key")
	if err := os.WriteFile(keyFile, []byte(core.key+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	proxyNodeRefusesToStart(t, core)

	port := freePort(t)
	p := startProxyNodeProcess(t, port, "MODE=proxy", "SILO_CORE_URL="+core.URL, "SILO_NODE_KEY_FILE="+keyFile, "PORT="+port)
	health, raw := p.waitHealthy(t)
	if health.Status != "ok" || !health.NodeKeyAuth || health.KeyRejected {
		t.Fatalf("health = %+v, want an ok proxy that verifies with its own key", health)
	}
	if _, present := raw["node_control_version"]; present {
		t.Fatalf("proxy health carries node_control_version, which names a transcode node: %s", raw["node_control_version"])
	}
	proxyNodeTakesOnlyItsOwnKey(t, core, p)

	// Media: the core's Ed25519 token, never an HS256 one.
	const session = "play-direct"
	if status, body := p.get(t, "/stream/direct/"+core.directToken(t, session), nil); status != http.StatusOK || string(body) != "the movie's bytes" {
		t.Fatalf("direct play = %d %q\n%s", status, body, p.output.String())
	}
	legacy, err := streamtoken.Sign(streamtoken.Claims{SessionID: session, UserID: 3, MediaFileID: 42, MediaPath: core.media, PlayMethod: string(playback.PlayDirect)},
		proxyNodeSharedSecret, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if status, _ := p.get(t, "/stream/direct/"+legacy, nil); status != http.StatusUnauthorized {
		t.Fatalf("an HS256 token = %d, want 401", status)
	}

	// The token the proxy just served is listed by its next sync, a second
	// later at most.
	for deadline := time.Now().Add(10 * time.Second); core.calls("POST "+nodecontrol.PathProxySync) == 0 && time.Now().Before(deadline); {
		time.Sleep(50 * time.Millisecond) //nolint:forbidigo // polls the calls another process makes, which is the observable state
	}
	p.stop(t)
	if core.calls("PUT "+nodecontrol.PathRegistration) == 0 || core.calls("POST "+nodecontrol.PathProxySync) == 0 {
		t.Fatal("the proxy never declared itself to the core, or never reconciled revocations with it")
	}
	reports := core.sentReports()
	delivered := slices.ContainsFunc(reports, func(report nodecontrol.Report) bool {
		return slices.ContainsFunc(report.Deliveries, func(record nodesessions.DeliveryRecord) bool { return record.SessionID == session })
	})
	if len(reports) < 2 || !delivered || len(reports[len(reports)-1].Sessions) != 0 {
		t.Fatalf("%d reports, delivery of %s reported %v; want the delivery and then an empty list\n%s", len(reports), session, delivered, p.output.String())
	}
	output := p.output.String()
	for _, name := range []string{"DATABASE_URL", "REDIS_URL", "SECRET_KEY"} {
		if strings.Contains(output, name) {
			t.Fatalf("a proxy given none of them mentions %s:\n%s", name, output)
		}
	}
}

// proxyNodeRefusesToStart starts the proxy with environments it must not
// run with, and requires exit status 1, the variable named, and no call to
// the core.
func proxyNodeRefusesToStart(t *testing.T, core *proxyNodeCore) {
	t.Helper()
	for name, tc := range map[string]struct {
		env  []string
		want []string
	}{
		"a database and no key": {
			env: []string{
				"MODE=proxy", "DATABASE_URL=postgres://silo:hunter2@127.0.0.1:1/silo", "REDIS_URL=redis://127.0.0.1:1",
				"SECRET_KEY=hunter2hunter2hunter2hunter2hunter2", "SILO_NODE_URL=http://edge-3:8090",
			},
			want: []string{"SILO_CORE_URL", "SILO_NODE_KEY", proxyNodeDocs},
		},
	} {
		refused := startProxyNodeProcess(t, "1", tc.env...)
		select {
		case err := <-refused.exited:
			if exit, ok := errors.AsType[*exec.ExitError](err); !ok || exit.ExitCode() != 1 {
				t.Fatalf("%s: process ended with %v, want exit status 1\n%s", name, err, refused.output.String())
			}
		case <-time.After(30 * time.Second):
			t.Fatalf("%s: the process kept running\n%s", name, refused.output.String())
		}
		for _, want := range tc.want {
			if !strings.Contains(refused.output.String(), want) {
				t.Fatalf("%s: output does not name %s:\n%s", name, want, refused.output.String())
			}
		}
	}
	if n := core.calls("GET " + nodecontrol.PathConfig); n != 0 {
		t.Fatalf("a refused proxy called the core %d times", n)
	}
}

// proxyNodeTakesOnlyItsOwnKey makes the core's admin calls: signed with the
// proxy's key they are answered, with the shared secret or its bearer they
// are not.
func proxyNodeTakesOnlyItsOwnKey(t *testing.T, core *proxyNodeCore, p *proxyNodeProcess) {
	t.Helper()
	status, body := p.get(t, "/status", func(r *http.Request) { nodeauthtest.Sign(t, r, core.key) })
	var state struct {
		Core *proxy.CoreStatus `json:"core"`
	}
	if err := json.Unmarshal(body, &state); status != http.StatusOK || err != nil || state.Core == nil ||
		state.Core.NodeID != proxyNodeID || state.Core.StreamTokenKeys != 1 {
		t.Fatalf("signed /status = %d %s", status, body)
	}
	for name, prepare := range map[string]func(*http.Request){
		"the shared secret's signature": func(r *http.Request) { nodeauthtest.Sign(t, r, proxyNodeSharedSecret) },
		"the legacy bearer":             func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+proxyNodeSharedSecret) },
	} {
		if status, _ := p.get(t, "/status", prepare); status != http.StatusUnauthorized {
			t.Fatalf("/status with %s = %d, want 401", name, status)
		}
	}
}
