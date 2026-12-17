// Package nodee2e runs a key-only cluster in process: core API replicas
// serving the real node control routes with real signed node auth over
// miniredis and in-memory catalogs, key-only proxies assembled the way the
// key-only startup assembles them (internal/proxy with the corebackend seams,
// a reporting session tracker and an open-stream registry, and nothing that
// reaches Redis, Postgres or the shared secret), and a transcode worker that
// reads its configuration and sources from the core. Every boundary between
// them is a real HTTP call signed with the caller's own node key.
package nodee2e

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/go-chi/chi/v5"
	"github.com/redis/go-redis/v9"

	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/cache"
	"github.com/Silo-Server/silo-server/internal/downloads"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/nodecontrol"
	"github.com/Silo-Server/silo-server/internal/nodepool"
	"github.com/Silo-Server/silo-server/internal/noderecipe"
	"github.com/Silo-Server/silo-server/internal/nodesessions"
	"github.com/Silo-Server/silo-server/internal/nodesource"
	"github.com/Silo-Server/silo-server/internal/opslog"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/proxyauth"
	"github.com/Silo-Server/silo-server/internal/streamtoken"
)

// Rows of the cluster's stream_nodes table.
const (
	workerID     = 7
	proxyID      = 11
	otherProxyID = 12
)

// The catalog and the viewers.
const (
	mediaFileID   = 42
	userID        = 3
	otherUserID   = 4
	profileID     = "profile-3"
	coreJWTSecret = "core-jwt-secret-never-on-a-proxy"
	ed25519KeyID  = "stream-2026-12"
	defaultLogin  = "login-a"
	secondLogin   = "login-b"
)

// tokenFormat is how the core mints the stream and download tokens a
// key-only proxy verifies.
type tokenFormat int

const (
	// tokensHS256 is the shared-secret token. A key-only proxy cannot verify
	// it without the secret, so in this format the proxy's token verifier is
	// handed the secret: the stand-in until WP6 has the core mint Ed25519
	// tokens for key-only proxies. Nothing else on the proxy sees it.
	tokensHS256 tokenFormat = iota
	// tokensEd25519 is the token a key-only proxy verifies with the core's
	// public key set and opens with its own node key (streamtoken
	// ProxyVerifier). The fixture mints it as the core's signer would; WP6
	// wires the same signer into the core's playback paths.
	tokensEd25519
)

func (f tokenFormat) String() string {
	if f == tokensEd25519 {
		return "ed25519"
	}
	return "hs256"
}

// clusterOptions vary what newCluster builds. The zero value is two core
// replicas, HS256 tokens, the default grant cache and no delivery proofs.
type clusterOptions struct {
	tokens tokenFormat
	// grantCacheMillis is the proxies' own grant_cache_ms and
	// coreCacheMillis the core's; nil is the 2000 ms default, 0 strict.
	grantCacheMillis *int
	coreCacheMillis  *int
	// deliveryProofs has the core mint a delivery proof with every allowed
	// authorize answer and check it on the delivery records of proxies'
	// reports (nodecontrol.ProxyOptions.Deliveries). The minter is a
	// stand-in until WP6 wires the core's own.
	deliveryProofs bool
	// downloadUserMbps is download.user_bandwidth_mbps; 0 is unlimited.
	downloadUserMbps int64
}

func millis(ms int) *int { return &ms }

// fakeClock is a clock the tests move by hand.
type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock() *fakeClock { return &fakeClock{now: time.Now()} }

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// coreNodes is the core's stream_nodes rows and their keys, the node key
// registry RequireNode verifies against.
type coreNodes struct {
	mu   sync.Mutex
	rows map[int]*nodepool.Node
	keys map[int]string
}

func (n *coreNodes) add(t *testing.T, row nodepool.Node) string {
	t.Helper()
	key, err := nodepool.GenerateNodeKey(row.ID)
	if err != nil {
		t.Fatal(err)
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	n.rows[row.ID] = &row
	n.keys[row.ID] = key
	return key
}

func (n *coreNodes) GetByID(_ context.Context, id int) (*nodepool.Node, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	row, ok := n.rows[id]
	if !ok {
		return nil, nodepool.ErrNodeNotFound
	}
	copied := *row
	return &copied, nil
}

func (n *coreNodes) Identity(id int) (nodepool.Identity, bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	row, ok := n.rows[id]
	if !ok {
		return nodepool.Identity{}, false
	}
	return nodepool.Identity{ID: row.ID, Name: row.Name, Type: row.Type, URL: row.URL}, true
}

func (n *coreNodes) NodeKey(id int) (string, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	switch _, ok := n.rows[id]; {
	case !ok:
		return "", nodepool.ErrNodeNotFound
	case n.keys[id] == "":
		return "", nodepool.ErrNoNodeKey
	}
	return n.keys[id], nil
}

func (n *coreNodes) ReloadNodeKey(id int) (string, error) { return n.NodeKey(id) }

// catalog is the core's media_files: file ids at their paths.
type catalog struct {
	mu    sync.Mutex
	files map[int]string
}

func (c *catalog) IsActiveFile(_ context.Context, id int, path string) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.files[id] == path, nil
}

func (c *catalog) IsActiveTheme(context.Context, int64, string) (bool, error) { return false, nil }

// logins is the core's login sessions (Postgres in production): every login
// is active until revoked. It answers both the authorize route's check and
// the sync route's batch.
type logins struct {
	mu      sync.Mutex
	revoked map[string]bool
}

func (l *logins) revoke(id string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.revoked[id] = true
}

func (l *logins) ActiveSession(_ context.Context, id string, _ int) (auth.SessionAuthority, bool, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return auth.SessionAuthority{Role: models.RoleUser, Purpose: models.SessionPurposeAccount}, !l.revoked[id], nil
}

func (l *logins) LiveSessions(_ context.Context, ids []string, _ []int) (map[string]bool, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	live := make(map[string]bool, len(ids))
	for _, id := range ids {
		live[id] = !l.revoked[id]
	}
	return live, nil
}

// artifactMisses is the core's artifact manager: it records each requeue.
type artifactMisses struct {
	mu       sync.Mutex
	requeued []string
}

func (a *artifactMisses) ReportRemoteArtifactMissing(_ context.Context, artifactID, originNodeURL, originArtifactID string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.requeued = append(a.requeued, artifactID+" "+originNodeURL+" "+originArtifactID)
	return nil
}

func (a *artifactMisses) list() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.requeued...)
}

// budgetReserver is the core's shared download budget, counting what it
// reserves and failing while down is set.
type budgetReserver struct {
	manager  *downloads.BandwidthManager
	down     atomic.Bool
	calls    atomic.Int64
	reserved atomic.Int64
}

func (b *budgetReserver) Reserve(ctx context.Context, user, bytes int) (int, time.Duration, error) {
	if b.down.Load() {
		return 0, 0, errors.New("download budget store unavailable")
	}
	b.calls.Add(1)
	granted, wait, err := b.manager.Reserve(ctx, user, bytes)
	b.reserved.Add(int64(granted))
	return granted, wait, err
}

// deliveryProofs is the stand-in for the core's delivery proof minter and
// verifier until WP6 wires the real ones: an HMAC over the proxy, the
// playback session and the expiry, under a key only the core holds.
type deliveryProofs struct {
	key []byte
	now func() time.Time
}

func (d deliveryProofs) mint(proxy int, session string, expires time.Time) (string, error) {
	payload := strconv.Itoa(proxy) + "|" + session + "|" + strconv.FormatInt(expires.Unix(), 10)
	mac := hmac.New(sha256.New, d.key)
	mac.Write([]byte(payload))
	return base64.RawURLEncoding.EncodeToString([]byte(payload)) + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil)), nil
}

func (d deliveryProofs) VerifyDeliveryProof(proof string, proxy int, session string) error {
	encoded, sig, ok := strings.Cut(proof, ".")
	payload, err := base64.RawURLEncoding.DecodeString(encoded)
	if !ok || err != nil {
		return errors.New("malformed delivery proof")
	}
	mac := hmac.New(sha256.New, d.key)
	mac.Write(payload)
	if want := base64.RawURLEncoding.EncodeToString(mac.Sum(nil)); !hmac.Equal([]byte(sig), []byte(want)) {
		return errors.New("delivery proof signature")
	}
	parts := strings.Split(string(payload), "|")
	if len(parts) != 3 || parts[0] != strconv.Itoa(proxy) || parts[1] != session {
		return errors.New("delivery proof names another proxy or session")
	}
	if exp, err := strconv.ParseInt(parts[2], 10, 64); err != nil || d.now().Unix() > exp {
		return errors.New("delivery proof expired")
	}
	return nil
}

type discardLogs struct{}

func (discardLogs) InsertNodeBatch(context.Context, string, []opslog.Entry) error { return nil }

type discardBus struct{}

func (discardBus) Publish(context.Context, string, cache.Event) error          { return nil }
func (discardBus) Subscribe(context.Context, string, cache.EventHandler) error { return nil }
func (discardBus) Close() error                                                { return nil }

// coreReplica is one API server: its own node control server, rate limits
// and deny marker cache, over the shared Redis and catalogs.
type coreReplica struct {
	server *nodecontrol.Server
	deny   *playback.StreamDeny
	http   *httptest.Server
}

// coreCalls counts the node control calls the core received, by path, and
// fails a path with a status while one is set.
type coreCalls struct {
	mu     sync.Mutex
	counts map[string]int
	fail   map[string]int
}

func (c *coreCalls) count(path string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.counts[path]
}

// failPath answers path with status until it is cleared with 0.
func (c *coreCalls) failPath(path string, status int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if status == 0 {
		delete(c.fail, path)
		return
	}
	c.fail[path] = status
}

func (c *coreCalls) wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c.mu.Lock()
		c.counts[r.URL.Path]++
		status := c.fail[r.URL.Path]
		c.mu.Unlock()
		if status != 0 {
			w.Header().Set("Retry-After", "1")
			http.Error(w, "injected failure", status)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// cluster is the core, the key-only proxies and the transcode worker.
type cluster struct {
	t    *testing.T
	opts clusterOptions
	// clock drives the proxies' grant caches and revocation sync.
	clock *fakeClock
	mr    *miniredis.Miniredis
	redis *redis.Client

	nodes        *coreNodes
	catalog      *catalog
	logins       *logins
	grantStore   *noderecipe.Store
	recipes      *noderecipe.Store
	sourceGrants *nodesource.Grants
	artifacts    *artifactMisses
	budget       *budgetReserver
	proofs       deliveryProofs
	settingsMu   sync.Mutex
	settings     map[string]string
	replicas     []*coreReplica
	calls        *coreCalls

	// The core's Ed25519 signing key and the public key set proxies read.
	signingKey ed25519.PrivateKey
	keySet     streamtoken.KeySet

	dir    string
	media  string
	ffmpeg string

	workerKey string
	worker    *worker
	proxies   map[int]*keyOnlyProxy
}

// newCluster builds the core replicas and the transcode worker. Proxies
// start with startProxy.
func newCluster(t *testing.T, opts clusterOptions) *cluster {
	t.Helper()
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	dir := t.TempDir()
	clock := newFakeClock()
	c := &cluster{
		t: t, opts: opts, clock: clock, mr: mr, redis: rdb, dir: dir,
		nodes:        &coreNodes{rows: map[int]*nodepool.Node{}, keys: map[int]string{}},
		logins:       &logins{revoked: map[string]bool{}},
		grantStore:   noderecipe.NewProxyGrantStore(rdb, 0),
		recipes:      noderecipe.NewStore(rdb, 0),
		sourceGrants: nodesource.NewGrants(func() string { return coreJWTSecret }),
		artifacts:    &artifactMisses{},
		calls:        &coreCalls{counts: map[string]int{}, fail: map[string]int{}},
		proxies:      map[int]*keyOnlyProxy{},
		proofs:       deliveryProofs{key: []byte("core-delivery-proof-key"), now: time.Now},
	}
	c.media = writeMedia(t, dir)
	c.catalog = &catalog{files: map[int]string{mediaFileID: c.media}}
	c.ffmpeg = writeFakeFFmpeg(t, dir)
	c.budget = &budgetReserver{manager: downloads.NewBandwidthManager(0, opts.downloadUserMbps*125_000)}
	c.settings = map[string]string{
		"playback.ffmpeg_path":           c.ffmpeg,
		"playback.hw_accel":              playback.HWAccelNone,
		"playback.transcode_dir":         filepath.Join(dir, "transcode"),
		"download.artifact_dir":          filepath.Join(dir, "artifacts"),
		"download.user_bandwidth_mbps":   strconv.FormatInt(opts.downloadUserMbps, 10),
		"download.server_bandwidth_mbps": "0",
		"auth.jwt_secret":                coreJWTSecret,
	}
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	c.signingKey = private
	c.keySet = streamtoken.KeySet{{ID: ed25519KeyID, Key: public}}
	// The worker's address is known before its row is written, so its
	// listener starts first and serves whichever process runs now.
	c.worker = newWorkerListener(t)
	c.workerKey = c.nodes.add(t, nodepool.Node{ID: workerID, Name: "gpu-7", Type: nodepool.NodeTypeTranscode, URL: c.worker.url(), Enabled: true, SourceAccess: nodepool.SourceAccessLocal})
	for range 2 {
		c.replicas = append(c.replicas, c.newReplica())
	}
	c.restartWorker(t)
	return c
}

// newReplica starts one API server's node control routes.
func (c *cluster) newReplica() *coreReplica {
	t := c.t
	deny := playback.NewStreamDeny(c.redis)
	authority := proxyauth.Authority{
		Secret: func() string { return coreJWTSecret },
		Grants: c.grantStore, Logins: c.logins, Deny: deny,
	}
	grants := &proxyauth.Core{Authority: authority, RelayProofs: proxyauth.NewRelayProofs(func() string { return coreJWTSecret })}
	if c.opts.coreCacheMillis != nil {
		ms := *c.opts.coreCacheMillis
		grants.CacheMillis = func() int { return ms }
	}
	proxyOpts := nodecontrol.ProxyOptions{
		Grants:    grants,
		Sync:      &proxyauth.Sync{Grants: c.grantStore, Logins: c.logins, Deny: deny},
		Artifacts: nodecontrol.NewProxyArtifactMisses(c.coreTokenVerifier(), c.artifacts),
		Budget:    nodecontrol.NewProxyDownloadBudget(c.budget, downloads.BudgetLeaseValidity),
	}
	if c.opts.deliveryProofs {
		grants.DeliveryProof = c.proofs.mint
		proxyOpts.Deliveries = c.proofs
	}
	server := nodecontrol.NewServer(nodecontrol.Options{
		Nodes: c.nodes, Identities: c.nodes, Redis: c.redis, Logs: discardLogs{}, Events: discardBus{},
		Settings: func(context.Context) (map[string]string, error) {
			c.settingsMu.Lock()
			defer c.settingsMu.Unlock()
			return maps.Clone(c.settings), nil
		},
		StreamSecret: func() string { return coreJWTSecret },
		Recipes:      c.recipes, Deny: deny, Revocations: c.recipes,
		Grants: c.sourceGrants, Files: c.catalog, Themes: c.catalog,
		Proxy: proxyOpts,
	})
	replica := &coreReplica{server: server, deny: deny}
	replica.http = httptest.NewServer(c.calls.wrap(mountNodeControl(server, c.nodes)))
	t.Cleanup(replica.http.Close)
	return replica
}

// mountNodeControl mounts the node control routes as internal/api's router
// does: every self/ route behind RequireNode, the transcode-only and
// proxy-only routes behind their type guard, each on its budget.
func mountNodeControl(s *nodecontrol.Server, nodes *coreNodes) http.Handler {
	r := chi.NewRouter()
	r.Route("/api/internal/nodes/self", func(r chi.Router) {
		r.Use(nodecontrol.RequireNode(nodes))
		r.With(s.LimitNodeRegistration).Put("/registration", s.HandleRegistration)
		r.Group(func(r chi.Router) {
			r.Use(s.LimitNode)
			r.Get("/config", s.HandleConfig)
			r.Post("/report", s.HandleReport)
			r.Post("/logs", s.HandleLogs)
		})
		r.Group(func(r chi.Router) {
			r.Use(nodecontrol.RequireNodeType(nodes, nodepool.NodeTypeTranscode))
			r.Group(func(r chi.Router) {
				r.Use(s.LimitNodePlayback)
				r.Post("/resolve", s.HandleResolve)
				r.Post("/sources/open", s.HandleSourceOpen)
			})
			r.Group(func(r chi.Router) {
				r.Use(s.LimitNode)
				r.Post("/health-changed", s.HandleHealthChanged)
				r.Post("/revoke-recipes", s.HandleRevokeRecipes)
			})
		})
		r.Group(func(r chi.Router) {
			r.Use(nodecontrol.RequireNodeType(nodes, nodepool.NodeTypeProxy))
			r.Group(func(r chi.Router) {
				r.Use(s.LimitNodePlayback)
				r.Post("/proxy/authorize", s.HandleProxyAuthorize)
				r.Post("/proxy/relay-permits", s.HandleProxyRelayPermit)
				r.Post("/proxy/download-budget", s.HandleProxyDownloadBudget)
			})
			r.Group(func(r chi.Router) {
				r.Use(s.LimitNode)
				r.Post("/proxy/sync", s.HandleProxySync)
				r.Post("/proxy/artifact-missing", s.HandleProxyArtifactMissing)
			})
		})
	})
	r.With(nodecontrol.RequireNode(nodes), nodecontrol.RequireNodeType(nodes, nodepool.NodeTypeTranscode)).Get("/api/internal/nodes/sources", s.HandleSource)
	return r
}

// coreTokenVerifier verifies the stream and download tokens this core mints,
// in either format.
func (c *cluster) coreTokenVerifier() streamtoken.Verifier {
	return streamtoken.NewCoreVerifier(streamtoken.NewHMAC(func() string { return coreJWTSecret }),
		func() streamtoken.KeySet { return c.keySet }, c.nodes.NodeKey)
}

// mintToken mints claims as the core's playback API does for a proxy, in
// the cluster's token format.
func (c *cluster) mintToken(claims streamtoken.Claims, ttl time.Duration) string {
	c.t.Helper()
	var (
		token string
		err   error
	)
	switch c.opts.tokens {
	case tokensEd25519:
		var signer *streamtoken.Ed25519Signer
		signer, err = streamtoken.NewEd25519Signer(ed25519KeyID, c.signingKey, c.nodes.NodeKey)
		if err == nil {
			token, err = signer.Sign(claims, ttl)
		}
	default:
		token, err = streamtoken.Sign(claims, coreJWTSecret, ttl)
	}
	if err != nil {
		c.t.Fatalf("mint %s token: %v", c.opts.tokens, err)
	}
	return token
}

// accessToken is a viewer's access token for login session loginID.
func (c *cluster) accessToken(user int, loginID string) string {
	c.t.Helper()
	token, err := auth.NewJWTService(coreJWTSecret, time.Hour, time.Hour).GenerateAccessToken(user, "user", loginID)
	if err != nil {
		c.t.Fatal(err)
	}
	return token
}

// putGrant stores the grant the core's playback API writes when it plans a
// /stream/v3 session through a proxy.
func (c *cluster) putGrant(card playback.RecipeCard) {
	c.t.Helper()
	if err := c.grantStore.Put(c.t.Context(), card.SessionID, card); err != nil {
		c.t.Fatal(err)
	}
}

// terminate stops a playback session on core replica i, as a stop, an
// expiry or an administrator's terminate does: it writes the deny marker.
func (c *cluster) terminate(i int, id string) {
	c.replicas[i].deny.Deny(c.t.Context(), id)
}

// reconcile runs one revocation sync and one report on every proxy, as
// their sync_ms and report loops would.
func (c *cluster) reconcile(t *testing.T) {
	t.Helper()
	for _, id := range []int{proxyID, otherProxyID} {
		p := c.proxies[id]
		if p == nil {
			continue
		}
		if err := p.revocations.Reconcile(t.Context()); err != nil {
			t.Fatalf("proxy %d reconcile: %v", id, err)
		}
		if err := p.reporter.Flush(t.Context()); err != nil {
			t.Fatalf("proxy %d report: %v", id, err)
		}
	}
}

// recentDelivery is when the core last recorded media delivered for a
// playback session, zero for never.
func (c *cluster) recentDelivery(sessionID string) time.Time {
	c.t.Helper()
	got, err := nodesessions.RecentDeliveries(c.t.Context(), c.redis, []string{sessionID})
	if err != nil {
		c.t.Fatal(err)
	}
	return got[sessionID].Media
}

// writeMedia writes the library file: deterministic bytes, large enough
// that a response a client stops reading stalls in the socket buffers.
func writeMedia(t *testing.T, dir string) string {
	t.Helper()
	path := filepath.Join(dir, "movie.mp4")
	data := make([]byte, mediaSize)
	for i := range data {
		data[i] = byte(i*31 + i/251)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// mediaSize is the library file's size: more than socket buffers hold, so a
// stalled reader leaves its response open.
const mediaSize = 24 << 20

// remuxPrefix and remuxBurst zero bytes are what the stand-in FFmpeg writes
// for a progressive remux before it stalls: more than a response buffer, so
// a relay that does not flush each chunk still passes them on.
const (
	remuxPrefix = "remux-bytes:"
	remuxBurst  = 64 << 10
)

// writeFakeFFmpeg writes the FFmpeg every process of the cluster runs: a
// remux to pipe:1 writes remuxPrefix and remuxBurst bytes and then stalls, as a long remux whose
// reader has stopped does; an HLS transcode writes a playable fMP4 playlist
// with three segments and keeps running; probes exit.
func writeFakeFFmpeg(t *testing.T, dir string) string {
	t.Helper()
	path := filepath.Join(dir, "ffmpeg")
	script := "#!/bin/sh\n" +
		"case \" $* \" in *\" -filters \"*) exit 0 ;; esac\n" +
		"last=\"\"\n" +
		"for arg in \"$@\"; do last=\"$arg\"; done\n" +
		"case \" $* \" in *' pipe:1 '*) printf '" + remuxPrefix + "'; head -c " + strconv.Itoa(remuxBurst) + " /dev/zero; exec sleep 60 ;; esac\n" +
		"case \"$last\" in\n" +
		"  *.m3u8) out=\"$(dirname \"$last\")\"; mkdir -p \"$out\"; " +
		"printf init > \"$out/init.mp4\"; printf seg0 > \"$out/seg_0.m4s\"; " +
		"printf seg1 > \"$out/seg_1.m4s\"; printf seg2 > \"$out/seg_2.m4s\"; " +
		"printf '#EXTM3U\\n#EXT-X-VERSION:7\\n#EXT-X-TARGETDURATION:2\\n" +
		"#EXT-X-MEDIA-SEQUENCE:0\\n#EXT-X-MAP:URI=\"init.mp4\"\\n" +
		"#EXTINF:2.0,\\nseg_0.m4s\\n#EXTINF:2.0,\\nseg_1.m4s\\n" +
		"#EXTINF:2.0,\\nseg_2.m4s\\n' > \"$last\"; exec sleep 60 ;;\n" +
		"esac\n"
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

// waitFor waits, bounded, for cond, which observes state another goroutine
// changes.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.NewTimer(10 * time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	for !cond() {
		select {
		case <-deadline.C:
			t.Fatalf("timed out waiting for %s", what)
		case <-tick.C:
		}
	}
}

// do sends req and returns the status, headers and whole body.
func do(t *testing.T, req *http.Request) (int, http.Header, []byte) {
	t.Helper()
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read %s: %v", req.URL.Path, err)
	}
	return resp.StatusCode, resp.Header, body
}

// mustJSON encodes v.
func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// openStream starts a request whose body the caller reads at its own pace:
// a client that stops reading stalls the response in the socket buffers.
type openStream struct {
	resp   *http.Response
	cancel context.CancelFunc
}

func startStream(t *testing.T, req *http.Request) *openStream {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	resp, err := http.DefaultClient.Do(req.WithContext(ctx))
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	s := &openStream{resp: resp, cancel: cancel}
	t.Cleanup(func() {
		cancel()
		_ = resp.Body.Close()
	})
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("%s = %d %s", req.URL.Path, resp.StatusCode, body)
	}
	return s
}

// readN reads exactly n bytes of the stream.
func (s *openStream) readN(t *testing.T, n int) []byte {
	t.Helper()
	buf := make([]byte, n)
	if _, err := io.ReadFull(s.resp.Body, buf); err != nil {
		t.Fatalf("read %d bytes: %v", n, err)
	}
	return buf
}

// ended reads the rest of the stream, bounded, and reports whether it ended
// short of total bytes (cut) and how much was read in all after the first
// read of already bytes.
func (s *openStream) ended(t *testing.T, already, total int) (cut bool, read int) {
	t.Helper()
	done := make(chan struct{})
	var n int64
	var err error
	go func() {
		defer close(done)
		n, err = io.Copy(io.Discard, s.resp.Body)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		s.cancel()
		<-done
		t.Fatalf("stream did not end after %d bytes", already+int(n))
	}
	read = already + int(n)
	return err != nil || (total > 0 && read < total), read
}

// stillOpen reports whether the stream still yields bytes: it reads n more.
func (s *openStream) stillOpen(t *testing.T, n int) bool {
	t.Helper()
	got := make(chan error, 1)
	go func() {
		_, err := io.ReadFull(s.resp.Body, make([]byte, n))
		got <- err
	}()
	select {
	case err := <-got:
		return err == nil
	case <-time.After(5 * time.Second):
		return false
	}
}

// newRequest is a viewer's request under the test's context.
func newRequest(t *testing.T, method, url string, body []byte) *http.Request {
	t.Helper()
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(t.Context(), method, url, reader)
	if err != nil {
		t.Fatal(err)
	}
	return req
}
