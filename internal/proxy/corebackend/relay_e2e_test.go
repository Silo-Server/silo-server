package corebackend_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"

	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/cache"
	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/nodeauth"
	"github.com/Silo-Server/silo-server/internal/nodeauth/nodeauthtest"
	"github.com/Silo-Server/silo-server/internal/nodeconfig"
	"github.com/Silo-Server/silo-server/internal/nodecontrol"
	"github.com/Silo-Server/silo-server/internal/nodepool"
	"github.com/Silo-Server/silo-server/internal/noderecipe"
	"github.com/Silo-Server/silo-server/internal/noderouting"
	"github.com/Silo-Server/silo-server/internal/nodesessions"
	"github.com/Silo-Server/silo-server/internal/nodesource"
	"github.com/Silo-Server/silo-server/internal/opslog"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/proxy"
	"github.com/Silo-Server/silo-server/internal/proxy/corebackend"
	"github.com/Silo-Server/silo-server/internal/streamtoken"
	"github.com/Silo-Server/silo-server/internal/transcodenode"
)

// This file runs a key-only proxy end to end, in process: a real proxy
// server whose only credential is its own node key, a real transcode node,
// and the core's real node control routes between them over HTTP, with the
// core's Redis on miniredis and FFmpeg a script. The proxy relays a
// transcode's playlist and a segment, acknowledges the segment, and relays a
// prepared download, each under a relay permit the core issued for the
// client's token. The node's key never leaves the core and the node.

const (
	e2eSecret      = "e2e-core-stream-secret"
	e2eNodeID      = 7
	e2eProxyID     = 11
	e2eOtherProxy  = 12
	e2eDBProxyID   = 13
	e2eMediaFileID = 42
	e2eTransport   = "e2e-transport"
	e2eArtifact    = "e2e-artifact"
)

// e2eNodes is the core's stream_nodes rows and keys.
type e2eNodes struct {
	mu   sync.Mutex
	rows map[int]*nodepool.Node
	keys map[int]string
}

func (n *e2eNodes) GetByID(_ context.Context, id int) (*nodepool.Node, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	row, ok := n.rows[id]
	if !ok {
		return nil, nodepool.ErrNodeNotFound
	}
	copied := *row
	return &copied, nil
}

func (n *e2eNodes) Identity(id int) (nodepool.Identity, bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	row, ok := n.rows[id]
	if !ok {
		return nodepool.Identity{}, false
	}
	return nodepool.Identity{ID: row.ID, Name: row.Name, Type: row.Type, URL: row.URL}, true
}

func (n *e2eNodes) NodeKey(id int) (string, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if key := n.keys[id]; key != "" {
		return key, nil
	}
	return "", nodepool.ErrNoNodeKey
}

func (n *e2eNodes) ReloadNodeKey(id int) (string, error) { return n.NodeKey(id) }

func (n *e2eNodes) ProxyKey(id int) (string, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if row := n.rows[id]; row != nil && row.Type == nodepool.NodeTypeProxy && n.keys[id] != "" {
		return n.keys[id], nil
	}
	return "", nodepool.ErrNoNodeKey
}

// TranscodeNodeAt answers relay-permits from the rows: the transcode node
// registered at the URL, its key, and whether its stored capability report
// advertises relay permits.
func (n *e2eNodes) TranscodeNodeAt(_ context.Context, nodeURL string) (nodecontrol.RelayNode, bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	for id, row := range n.rows {
		if row.Type == nodepool.NodeTypeTranscode && nodepool.CanonicalNodeURL(row.URL) == nodepool.CanonicalNodeURL(nodeURL) && n.keys[id] != "" {
			return nodecontrol.RelayNode{
				ID: id, Key: n.keys[id],
				Permits: playback.NodeAdvertisesTransportFeature(row, playback.TransportFeatureRelayPermitV1),
			}, true
		}
	}
	return nodecontrol.RelayNode{}, false
}

// Unreachable asks the node's health route, as the core does.
func (n *e2eNodes) Unreachable(ctx context.Context, nodeURL string) bool {
	return !nodepool.CheckNodeReport(ctx, &nodepool.Node{URL: nodeURL}).Healthy
}

func (n *e2eNodes) setCapabilities(id int, report json.RawMessage) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.rows[id].Capabilities = report
}

type e2eCatalog struct{ files map[int]string }

func (c e2eCatalog) IsActiveFile(_ context.Context, id int, path string) (bool, error) {
	return c.files[id] == path, nil
}

func (e2eCatalog) IsActiveTheme(context.Context, int64, string) (bool, error) { return false, nil }

type e2eLogs struct{}

func (e2eLogs) InsertNodeBatch(context.Context, string, []opslog.Entry) error { return nil }

type e2eBus struct{}

func (e2eBus) Publish(context.Context, string, cache.Event) error          { return nil }
func (e2eBus) Subscribe(context.Context, string, cache.EventHandler) error { return nil }
func (e2eBus) Close() error                                                { return nil }

// nodeHit is one request the transcode node received.
type nodeHit struct {
	method, path, scheme string
	status               int
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (w *statusRecorder) WriteHeader(status int) {
	w.status = status
	w.ResponseWriter.WriteHeader(status)
}

func (w *statusRecorder) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// e2eCluster is one core, one transcode node and one key-only proxy.
type e2eCluster struct {
	t        *testing.T
	nodes    *e2eNodes
	tokens   *auth.StreamTokens
	recipes  *noderecipe.Store
	media    string
	nodeKey  string
	proxyKey string
	coreURL  string
	nodeURL  string
	proxyURL string
	relay    *corebackend.Relay
	// permits counts the relay-permits calls the core answered.
	permits atomic.Int32

	hitMu sync.Mutex
	hits  []nodeHit
}

func (c *e2eCluster) nodeHits() []nodeHit {
	c.hitMu.Lock()
	defer c.hitMu.Unlock()
	return slices.Clone(c.hits)
}

// waitForHit waits for the node to have answered a request, which a segment
// acknowledgement does after the client has its response.
func (c *e2eCluster) waitForHit(match func(nodeHit) bool) nodeHit {
	c.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if i := slices.IndexFunc(c.nodeHits(), match); i >= 0 {
			return c.nodeHits()[i]
		}
		if time.Now().After(deadline) {
			c.t.Fatalf("the node never received the request; it saw %+v", c.nodeHits())
		}
		time.Sleep(2 * time.Millisecond) //nolint:forbidigo // polls the node's request log, which an asynchronous acknowledgement appends to
	}
}

func e2eKey(t *testing.T, id int) string {
	t.Helper()
	key, err := nodepool.GenerateNodeKey(id)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

// e2eFFmpeg stands in for FFmpeg on the node: an HLS run writes three
// segments beside its playlist and ends, a remux writes to its pipe, and a
// capability probe is answered.
const e2eFFmpeg = `#!/bin/sh
out=""
for arg in "$@"; do
  case "$arg" in *.m3u8) out="$arg" ;; esac
done
case " $* " in *' pipe:1 '*) printf node-remux-bytes; exit 0 ;; esac
if [ -n "$out" ]; then
  dir=$(dirname "$out")
  for n in 00000 00001 00002; do printf 'segment-%s' "$n" > "$dir/seg_$n.ts"; done
  exit 0
fi
echo tonemapx
exit 0
`

//nolint:funlen // Wires a core, a node and a proxy as production does, in one place.
func newE2ECluster(t *testing.T) *e2eCluster {
	t.Helper()
	rdb := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	dir := t.TempDir()
	media := filepath.Join(dir, "movie.mkv")
	ffmpeg := filepath.Join(dir, "ffmpeg")
	artifacts := filepath.Join(dir, "artifacts")
	for path, content := range map[string]string{media: "source bytes", ffmpeg: e2eFFmpeg} {
		if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(artifacts, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(artifacts, e2eArtifact+".mp4"), []byte("prepared-download-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}

	// The node's and the proxy's listeners exist before their handlers, so
	// their rows can name the URLs they are reached at.
	var nodeHandler, proxyHandler atomic.Pointer[http.Handler]
	late := func(handler *atomic.Pointer[http.Handler]) *httptest.Server {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			(*handler.Load()).ServeHTTP(w, r)
		}))
		t.Cleanup(server.Close)
		return server
	}
	nodeHTTP, proxyHTTP := late(&nodeHandler), late(&proxyHandler)

	c := &e2eCluster{
		t: t, media: media, nodeURL: nodeHTTP.URL, proxyURL: proxyHTTP.URL,
		nodeKey: e2eKey(t, e2eNodeID), proxyKey: e2eKey(t, e2eProxyID),
		recipes: noderecipe.NewStore(rdb, 0),
	}
	ed25519Proxy := json.RawMessage(`{"transport_features":["` + playback.TransportFeatureStreamTokenEd25519V1 + `"]}`)
	c.nodes = &e2eNodes{
		rows: map[int]*nodepool.Node{
			e2eNodeID:     {ID: e2eNodeID, Name: "gpu-7", Type: nodepool.NodeTypeTranscode, URL: nodeHTTP.URL, Enabled: true, SourceAccess: nodepool.SourceAccessLocal},
			e2eProxyID:    {ID: e2eProxyID, Name: "edge-11", Type: nodepool.NodeTypeProxy, URL: proxyHTTP.URL, Enabled: true, Capabilities: ed25519Proxy},
			e2eOtherProxy: {ID: e2eOtherProxy, Name: "edge-12", Type: nodepool.NodeTypeProxy, URL: "http://edge-12:8080", Enabled: true, Capabilities: ed25519Proxy},
			e2eDBProxyID:  {ID: e2eDBProxyID, Name: "edge-13", Type: nodepool.NodeTypeProxy, URL: "http://edge-13:8080", Enabled: true},
		},
		keys: map[int]string{e2eNodeID: c.nodeKey, e2eProxyID: c.proxyKey, e2eOtherProxy: e2eKey(t, e2eOtherProxy)},
	}

	// The core.
	secret := func() string { return e2eSecret }
	c.tokens = auth.NewStreamTokens(secret, c.nodes.ProxyKey)
	signing, err := auth.ParseStreamSigningKeys(auth.NewStreamSigningKeysFromSeed(bytes.Repeat([]byte{7}, 32)))
	if err != nil {
		t.Fatal(err)
	}
	if err := c.tokens.SetKeys(signing); err != nil {
		t.Fatal(err)
	}
	deny := playback.NewStreamDeny(rdb)
	settings := map[string]string{
		"playback.ffmpeg_path":   ffmpeg,
		"playback.hw_accel":      playback.HWAccelNone,
		"playback.transcode_dir": filepath.Join(dir, "transcode"),
		"download.artifact_dir":  artifacts,
		"auth.jwt_secret":        e2eSecret,
	}
	relays := nodecontrol.NewRelayPermits(nodecontrol.RelayPermitsOptions{
		Tokens: c.tokens, Recipes: c.recipes, Deny: deny, Nodes: c.nodes, Secret: secret,
	})
	core := nodecontrol.NewServer(nodecontrol.Options{
		Nodes: c.nodes, Identities: c.nodes, Redis: rdb, Logs: e2eLogs{}, Events: e2eBus{},
		Settings:     func(context.Context) (map[string]string, error) { return maps.Clone(settings), nil },
		StreamSecret: secret, StreamTokens: c.tokens, StreamTokenKeys: c.tokens.PublicKeys,
		Recipes: c.recipes, Deny: deny, Revocations: c.recipes,
		Grants: nodesource.NewGrants(secret), Files: e2eCatalog{files: map[int]string{e2eMediaFileID: media}}, Themes: e2eCatalog{},
		Proxy: nodecontrol.ProxyOptions{Relays: relays},
	})
	transcodeOnly := nodecontrol.RequireNodeType(c.nodes, nodepool.NodeTypeTranscode)
	proxyOnly := nodecontrol.RequireNodeType(c.nodes, nodepool.NodeTypeProxy)
	mux := http.NewServeMux()
	mux.Handle("GET "+nodecontrol.PathConfig, core.LimitNode(http.HandlerFunc(core.HandleConfig)))
	mux.Handle("POST "+nodecontrol.PathReport, core.LimitNode(http.HandlerFunc(core.HandleReport)))
	mux.Handle("POST "+nodecontrol.PathResolve, transcodeOnly(core.LimitNodePlayback(http.HandlerFunc(core.HandleResolve))))
	mux.Handle("POST "+nodecontrol.PathSourcesOpen, transcodeOnly(core.LimitNodePlayback(http.HandlerFunc(core.HandleSourceOpen))))
	mux.Handle("GET "+nodecontrol.PathSources, transcodeOnly(http.HandlerFunc(core.HandleSource)))
	mux.Handle("POST "+nodecontrol.PathProxyRelayPermits, proxyOnly(core.LimitNodePlayback(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c.permits.Add(1)
		core.HandleProxyRelayPermit(w, r)
	}))))
	coreHTTP := httptest.NewServer(nodecontrol.RequireNode(c.nodes)(mux))
	t.Cleanup(coreHTTP.Close)
	c.coreURL = coreHTTP.URL

	// The transcode node, wired as runTranscodeNode wires it.
	nodeClient, err := nodecontrol.NewClient(coreHTTP.URL, c.nodeKey)
	if err != nil {
		t.Fatal(err)
	}
	nodeRemote := nodeconfig.NewRemote(nodeClient, ":0")
	if err := nodeRemote.Load(t.Context()); err != nil {
		t.Fatal(err)
	}
	opener := nodesource.NewOpener(nodeClient.OpenSource, slog.New(slog.DiscardHandler))
	opener.EnableCoreAccess(nodesource.CoreAccess{Fetch: nodeClient.ReadSource})
	opener.SetAccess(nodeRemote.Access)
	node := transcodenode.NewServer(nodeRemote, nodesessions.NewLocalTracker())
	node.SetNodeKey(c.nodeKey)
	node.SetCore(nodeClient)
	node.SetSourceOpener(opener)
	served := node.Handler()
	var recorded http.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		recorder := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		served.ServeHTTP(recorder, r)
		scheme, _, _ := strings.Cut(r.Header.Get("Authorization"), " ")
		c.hitMu.Lock()
		c.hits = append(c.hits, nodeHit{method: r.Method, path: r.URL.Path, scheme: scheme, status: recorder.status})
		c.hitMu.Unlock()
	})
	nodeHandler.Store(&recorded)
	t.Cleanup(func() {
		_ = node.Shutdown(context.Background())
		_ = opener.Close()
	})

	// The core reads the node's capability report, as its health sweep does.
	probe, err := http.NewRequestWithContext(t.Context(), http.MethodGet, nodeHTTP.URL+"/hw-capabilities", nil)
	if err != nil {
		t.Fatal(err)
	}
	nodeauthtest.Sign(t, probe, c.nodeKey)
	answer, err := http.DefaultClient.Do(probe)
	if err != nil {
		t.Fatal(err)
	}
	report, _ := io.ReadAll(answer.Body)
	_ = answer.Body.Close()
	if answer.StatusCode != http.StatusOK {
		t.Fatalf("node capabilities = %d %s", answer.StatusCode, report)
	}
	c.nodes.setCapabilities(e2eNodeID, report)

	// The key-only proxy: its node key, the core's URL, and nothing else.
	proxyClient, err := nodecontrol.NewClient(coreHTTP.URL, c.proxyKey)
	if err != nil {
		t.Fatal(err)
	}
	proxyRemote := nodeconfig.NewRemote(proxyClient, ":0")
	if err := proxyRemote.Load(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := proxyRemote.Config().Auth.JWTSecret; got != "" {
		t.Fatalf("the key-only proxy was sent the stream secret %q", got)
	}
	ownKey := func() string { return c.proxyKey }
	srv := proxy.NewServer(proxyRemote, nodesessions.NewReportingTracker(proxyHTTP.URL, "edge-11", nodepool.NodeTypeProxy))
	srv.SetTokenVerifier(streamtoken.NewProxyVerifier(proxyRemote.StreamTokenKeys, proxyRemote.NodeRowID, ownKey))
	c.relay = corebackend.NewRelay(proxyClient, corebackend.RelayOptions{ProxyID: proxyRemote.NodeRowID, OwnKey: ownKey})
	srv.SetRelayAuthority(c.relay)
	handler := srv.Handler()
	proxyHandler.Store(&handler)
	return c
}

// hlsCard stores the recipe the core started the transport with, routed
// through proxy proxyID, and returns it.
func (c *e2eCluster) hlsCard(transport string, proxyID int) playback.RecipeCard {
	c.t.Helper()
	card := playback.NewRecipeCard(3, "profile-3", e2eMediaFileID, c.nodeURL, playback.TranscodeOpts{
		InputPath: c.media, SessionID: "viewer-" + transport, TranscodeTransportID: transport,
		TargetCodecVideo: "h264", TargetCodecAudio: "aac", SegmentDuration: 2, TotalDuration: 6,
	})
	card.RoutingWorkload, card.RoutingExecution = string(noderouting.WorkloadVideoTranscode), string(noderouting.ExecutionTranscode)
	card.RoutingExecutionNodeID = e2eNodeID
	card.RoutingEgress, card.RoutingEgressNodeID = string(noderouting.EgressProxy), proxyID
	if err := c.recipes.Put(c.t.Context(), transport, card); err != nil {
		c.t.Fatal(err)
	}
	return card
}

// tokenFor mints the client's token for proxy proxyID as the API does.
func (c *e2eCluster) tokenFor(proxyID int, claims streamtoken.Claims) string {
	c.t.Helper()
	row, err := c.nodes.GetByID(c.t.Context(), proxyID)
	if err != nil {
		c.t.Fatal(err)
	}
	token, err := c.tokens.SignForProxy(row, claims, time.Hour)
	if err != nil {
		c.t.Fatal(err)
	}
	return token
}

func (c *e2eCluster) get(url string) (int, string) {
	c.t.Helper()
	req, err := http.NewRequestWithContext(c.t.Context(), http.MethodGet, url, nil)
	if err != nil {
		c.t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body)
}

func TestKeyOnlyProxyRelaysManifestSegmentAckAndArtifactUnderPermits(t *testing.T) {
	c := newE2ECluster(t)
	claims := c.hlsCard(e2eTransport, e2eProxyID).ToClaims()
	token := c.tokenFor(e2eProxyID, claims)
	if alg := tokenAlgorithm(t, token); alg != "EdDSA" {
		t.Fatalf("the client's token is %s, want the Ed25519 format a key-only proxy verifies", alg)
	}

	// The playlist: the node lost nothing, it never had the session, so it
	// rebuilds it through resolve from the client's token the proxy forwarded.
	status, playlist := c.get(c.proxyURL + "/stream/transcode/" + token + "/master.m3u8")
	if status != http.StatusOK || !strings.Contains(playlist, "#EXTM3U") || !strings.Contains(playlist, "seg_00000") {
		t.Fatalf("playlist through the proxy = %d %q", status, playlist)
	}
	status, segment := c.get(c.proxyURL + "/stream/transcode/" + token + "/segment/seg_00000.ts")
	if status != http.StatusOK || segment != "segment-00000" {
		t.Fatalf("segment through the proxy = %d %q", status, segment)
	}
	ack := c.waitForHit(func(hit nodeHit) bool {
		return hit.method == http.MethodPost && strings.HasSuffix(hit.path, "/downloaded")
	})
	if ack.status != http.StatusNoContent || ack.path != "/transcode/"+e2eTransport+"/segment/seg_00000.ts/downloaded" {
		t.Fatalf("segment acknowledgement = %+v, want the node to accept it", ack)
	}
	if got := c.permits.Load(); got != 1 {
		t.Fatalf("relay-permits calls = %d, want one for the playlist, the segment and its acknowledgement", got)
	}

	// A prepared download, under a permit of its own for the artifact.
	download := c.tokenFor(e2eProxyID, streamtoken.Claims{
		SessionID: "download-1", PlayMethod: streamtoken.PlayMethodDownload, UserID: 3,
		TranscodeNode: c.nodeURL, DownloadArtifactID: e2eArtifact, DownloadArtifactRowID: "row-1",
		DownloadFilename: "Movie.mp4", ProxyNodeID: e2eProxyID,
	})
	status, body := c.get(c.proxyURL + "/downloads/file/" + download)
	if status != http.StatusOK || body != "prepared-download-bytes" {
		t.Fatalf("download through the proxy = %d %q", status, body)
	}
	if got := c.permits.Load(); got != 2 {
		t.Fatalf("relay-permits calls = %d, want a second permit for the artifact", got)
	}

	// Everything the node received from the proxy came under a relay permit.
	// Its own key signed only the test's capability read.
	want := map[string]int{
		"GET /transcode/" + e2eTransport + "/master.m3u8":                      http.StatusOK,
		"GET /transcode/" + e2eTransport + "/segment/seg_00000.ts":             http.StatusOK,
		"POST /transcode/" + e2eTransport + "/segment/seg_00000.ts/downloaded": http.StatusNoContent,
		"GET /downloads/artifacts/" + e2eArtifact:                              http.StatusOK,
	}
	for _, hit := range c.nodeHits() {
		if hit.path == "/hw-capabilities" {
			continue
		}
		key := hit.method + " " + hit.path
		status, relayed := want[key]
		if !relayed || hit.scheme != nodeauth.RelayScheme || hit.status != status {
			t.Fatalf("node request %+v: want one of the four relays, under %s", hit, nodeauth.RelayScheme)
		}
		delete(want, key)
	}
	if len(want) != 0 {
		t.Fatalf("the node never received %v", want)
	}
}

// What the core refuses, a key-only proxy cannot relay: another proxy's
// token gets no permit over the signed route, and a node that stops
// advertising relay permits is refused before anything reaches it.
func TestKeyOnlyProxyCannotRelayWhatTheCoreRefuses(t *testing.T) {
	c := newE2ECluster(t)
	claims := c.hlsCard(e2eTransport, e2eProxyID).ToClaims()
	token := c.tokenFor(e2eProxyID, claims)

	// Another proxy, with a valid key of its own, shows this proxy's token.
	other, err := nodecontrol.NewClient(c.coreURL, c.nodes.keys[e2eOtherProxy])
	if err != nil {
		t.Fatal(err)
	}
	_, err = other.RelayPermit(t.Context(), nodecontrol.RelayPermitRequest{TransportID: e2eTransport, StreamToken: token})
	if nodecontrol.Status(err) != http.StatusForbidden || nodecontrol.Reason(err) != nodecontrol.ProxyRefusalWrongProxy {
		t.Fatalf("another proxy's request with this proxy's token: %v, want 403 wrong_proxy", err)
	}
	// The transcode node's own key is no proxy's: the route refuses it.
	asNode, err := nodecontrol.NewClient(c.coreURL, c.nodeKey)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := asNode.RelayPermit(t.Context(), nodecontrol.RelayPermitRequest{TransportID: e2eTransport, StreamToken: token}); nodecontrol.Status(err) != http.StatusForbidden {
		t.Fatalf("a transcode node asking for a relay permit: %v, want 403", err)
	}

	// The node's report no longer advertises relay_permit_v1 (a downgrade).
	c.nodes.setCapabilities(e2eNodeID, json.RawMessage(`{"transport_features":["progressive_remux_relay_v1"]}`))
	before := len(c.nodeHits())
	status, body := c.get(c.proxyURL + "/stream/transcode/" + token + "/master.m3u8")
	if status != http.StatusBadGateway {
		t.Fatalf("relay to a node that accepts no permits = %d %q, want 502", status, body)
	}
	if hits := c.nodeHits(); len(hits) != before {
		t.Fatalf("the node received %+v although the core issued no permit", hits[before:])
	}
}

// A proxy that reads the database is not touched by any of this: it signs
// the same relay with the node's own key from its registry, asks the core
// nothing, and the node serves it as before.
func TestDatabaseProxyStillRelaysWithTheNodeKey(t *testing.T) {
	c := newE2ECluster(t)
	claims := c.hlsCard(e2eTransport, e2eDBProxyID).ToClaims()
	token, err := c.tokens.Sign(claims, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if alg := tokenAlgorithm(t, token); alg != "HS256" {
		t.Fatalf("a database proxy's token is %s, want HS256", alg)
	}
	cfg := &config.Config{}
	cfg.Auth.JWTSecret = e2eSecret
	srv := proxy.NewServer(staticRuntime{cfg: cfg, id: e2eDBProxyID}, nodesessions.NewReportingTracker("http://edge-13:8080", "edge-13", nodepool.NodeTypeProxy))
	srv.SetNodeKeys(nodeauthtest.NodeKey(c.nodeKey))
	database := httptest.NewServer(srv.Handler())
	defer database.Close()

	status, playlist := c.get(database.URL + "/stream/transcode/" + token + "/master.m3u8")
	if status != http.StatusOK || !strings.Contains(playlist, "seg_00000") {
		t.Fatalf("playlist through the database proxy = %d %q", status, playlist)
	}
	status, segment := c.get(database.URL + "/stream/transcode/" + token + "/segment/seg_00001.ts")
	if status != http.StatusOK || segment != "segment-00001" {
		t.Fatalf("segment through the database proxy = %d %q", status, segment)
	}
	ack := c.waitForHit(func(hit nodeHit) bool {
		return hit.method == http.MethodPost && strings.HasSuffix(hit.path, "/downloaded")
	})
	if ack.status != http.StatusNoContent {
		t.Fatalf("segment acknowledgement = %+v", ack)
	}
	for _, hit := range c.nodeHits() {
		if hit.scheme == nodeauth.RelayScheme {
			t.Fatalf("a database proxy's relay %+v came under a relay permit", hit)
		}
	}
	if got := c.permits.Load(); got != 0 {
		t.Fatalf("a database proxy asked the core for %d relay permits", got)
	}
}

// staticRuntime is the configuration of a proxy that reads the database.
type staticRuntime struct {
	cfg *config.Config
	id  int
}

func (r staticRuntime) Config() *config.Config          { return r.cfg }
func (r staticRuntime) NodeRowID() (int, bool)          { return r.id, true }
func (staticRuntime) ForceReload(context.Context) error { return nil }

func tokenAlgorithm(t *testing.T, token string) string {
	t.Helper()
	header, _, _ := strings.Cut(token, ".")
	decoded, err := base64.RawURLEncoding.DecodeString(header)
	if err != nil {
		t.Fatal(err)
	}
	var fields struct {
		Alg string `json:"alg"`
	}
	if err := json.Unmarshal(decoded, &fields); err != nil {
		t.Fatal(err)
	}
	return fields.Alg
}
