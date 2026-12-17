// Package nodee2e runs a key-only cluster in process: core API replicas
// serving the real node control routes with real signed node auth over
// miniredis and in-memory catalogs, key-only proxies built by the assembly the
// key-only startup runs (corebackend.NewNode: internal/proxy with every
// corebackend seam, a reporting session tracker and an open-stream registry,
// and nothing that reaches Redis, Postgres or the shared secret), and a
// transcode worker that reads its configuration and sources from the core.
// The core mints stream tokens with its own token service (auth.StreamTokens)
// over a stored signing key set, so a proxy gets the format it advertises. Every boundary between
// them is a real HTTP call signed with the caller's own node key.
package nodee2e

import (
	"bytes"
	"context"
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
	defaultLogin  = "login-a"
	secondLogin   = "login-b"
)

// clusterOptions vary what newCluster builds. The zero value is two core
// replicas and the default grant cache.
type clusterOptions struct {
	// grantCacheMillis is the proxies' own grant_cache_ms and
	// coreCacheMillis the core's; nil is the 2000 ms default, 0 strict.
	grantCacheMillis *int
	coreCacheMillis  *int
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

// ProxyKey is a proxy row's node key, as nodepool.KeyRegistry.ProxyKey
// answers the token service: an error for a row that is not a proxy with a
// key.
func (n *coreNodes) ProxyKey(id int) (string, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	row, ok := n.rows[id]
	if !ok || row.Type != nodepool.NodeTypeProxy || n.keys[id] == "" {
		return "", nodepool.ErrNoNodeKey
	}
	return n.keys[id], nil
}

// addKeyless adds a row that holds no node key: a proxy the core signs for
// with the shared secret.
func (n *coreNodes) addKeyless(row nodepool.Node) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.rows[row.ID] = &row
}

// replaceKey issues row id a new node key, as the admin key route does. The
// previous key stops authenticating at once.
func (n *coreNodes) replaceKey(t *testing.T, id int) string {
	t.Helper()
	key, err := nodepool.GenerateNodeKey(id)
	if err != nil {
		t.Fatal(err)
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	n.keys[id] = key
	return key
}

// row is a copy of row id, or nil.
func (n *coreNodes) row(id int) *nodepool.Node {
	n.mu.Lock()
	defer n.mu.Unlock()
	row, ok := n.rows[id]
	if !ok {
		return nil
	}
	copied := *row
	return &copied
}

// storeCapabilities keeps a node's capability report on its row, as the
// health sweep does after it fetched one.
func (n *coreNodes) storeCapabilities(id int, report []byte, hash string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	row := n.rows[id]
	row.Capabilities, row.CapabilitiesHash, row.AdvertisedCapabilitiesHash = report, &hash, &hash
}

// settingsStore is the core's server_settings row of the stream signing
// keys, which every API replica reads.
type settingsStore struct {
	mu     sync.Mutex
	values map[string]string
}

func (s *settingsStore) Get(_ context.Context, key string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.values[key], nil
}

func (s *settingsStore) SetIfAbsent(_ context.Context, key, value string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.values[key]; ok {
		return false, nil
	}
	s.values[key] = value
	return true, nil
}

func (s *settingsStore) UpdateValueAtomic(_ context.Context, key string, update func(string) (string, error)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	next, err := update(s.values[key])
	if err != nil {
		return err
	}
	s.values[key] = next
	return nil
}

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

func (b *budgetReserver) Reserve(ctx context.Context, proxy, user, bytes int) (int, time.Duration, error) {
	if b.down.Load() {
		return 0, 0, errors.New("download budget store unavailable")
	}
	b.calls.Add(1)
	granted, wait, err := b.manager.Reserve(ctx, proxy, user, bytes)
	b.reserved.Add(int64(granted))
	return granted, wait, err
}

// relayNodes answers the core's relay-permits authority about transcode
// nodes from the cluster's rows, as internal/api answers it from the
// credential registry and the transcode pool: the node registered at a URL,
// its key, and whether its stored capability report advertises
// relay_permit_v1.
type relayNodes struct{ nodes *coreNodes }

func (n relayNodes) TranscodeNodeAt(_ context.Context, nodeURL string) (nodecontrol.RelayNode, bool) {
	n.nodes.mu.Lock()
	defer n.nodes.mu.Unlock()
	for id, row := range n.nodes.rows {
		if row.Type != nodepool.NodeTypeTranscode || !noderecipe.SameNode(row.URL, nodeURL) || n.nodes.keys[id] == "" {
			continue
		}
		return nodecontrol.RelayNode{
			ID: id, Key: n.nodes.keys[id],
			Permits: playback.NodeAdvertisesTransportFeature(row, playback.TransportFeatureRelayPermitV1),
		}, true
	}
	return nodecontrol.RelayNode{}, false
}

func (n relayNodes) ProxyKey(id int) (string, error) { return n.nodes.ProxyKey(id) }

// Unreachable asks the node's health route, as internal/api does when its
// pool still calls the node healthy.
func (n relayNodes) Unreachable(ctx context.Context, nodeURL string) bool {
	return !nodepool.CheckNodeReport(ctx, &nodepool.Node{URL: nodeURL}).Healthy
}

// relayProofs checks the relay proofs the authorize route mints and the
// logins they were minted for, as internal/api's relayProofChecker does.
type relayProofs struct {
	proofs *proxyauth.RelayProofs
	logins *logins
}

func (r relayProofs) VerifyRelayProof(proof string, proxy int, session string) (nodecontrol.RelayGrant, error) {
	claims, err := r.proofs.Verify(proof, proxy, session)
	if errors.Is(err, proxyauth.ErrRelayProofScope) {
		return nodecontrol.RelayGrant{}, nodecontrol.ErrRelayProofScope
	}
	if err != nil {
		return nodecontrol.RelayGrant{}, err //nolint:wrapcheck // answered as an invalid token
	}
	return nodecontrol.RelayGrant{TransportID: claims.TransportID, UserID: claims.UserID, LoginSessionID: claims.LoginSessionID}, nil
}

func (r relayProofs) LoginActive(ctx context.Context, user int, login string) (bool, error) {
	_, active, err := r.logins.ActiveSession(ctx, login, user)
	return active, err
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
	settingsMu   sync.Mutex
	settings     map[string]string
	replicas     []*coreReplica
	calls        *coreCalls

	// tokens is the core's stream token service: it mints the format each
	// proxy advertises, verifies both, and mints and checks delivery proofs.
	// keyStore holds its Ed25519 signing key set.
	tokens   *auth.StreamTokens
	keyStore *settingsStore

	dir    string
	media  string
	ffmpeg string

	// worker is the first transcode node, the one every recipe names until
	// a test moves a transport; workers lists every node by row id, and
	// mover is the core side that performs a move.
	worker  *worker
	workers map[int]*worker
	mover   *mover
	proxies map[int]*keyOnlyProxy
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
		keyStore:     &settingsStore{values: map[string]string{}},
		workers:      map[int]*worker{},
	}
	c.mover = &mover{c: c}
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
	// The signing keys exist before any proxy starts, as on a deployment
	// whose primary created them when the first proxy row took a key.
	c.tokens = auth.NewStreamTokens(func() string { return coreJWTSecret }, c.nodes.ProxyKey)
	if _, err := auth.EnsureStreamSigningKeys(t.Context(), c.keyStore, time.Now()); err != nil {
		t.Fatal(err)
	}
	c.readSigningKeys(t)
	for range 2 {
		c.replicas = append(c.replicas, c.newReplica())
	}
	c.worker = c.addWorker(t, workerID)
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
	// A transport whose node the proxy could not reach is moved by the
	// core, which waits for the move as internal/api's follower does.
	moves := noderecipe.NewMoveFollower(c.recipes, c.mover, "nodecontrol")
	moves.SetTimings(nodecontrol.RelayMoveWait, 20*time.Millisecond, 0)
	proxyOpts := nodecontrol.ProxyOptions{
		Grants:    grants,
		Sync:      &proxyauth.Sync{Grants: c.grantStore, Logins: c.logins, Deny: deny},
		Artifacts: nodecontrol.NewProxyArtifactMisses(c.tokens, c.artifacts),
		Budget:    nodecontrol.NewProxyDownloadBudget(c.budget, downloads.BudgetLeaseValidity),
		// A delivery record counts only with the core's proof that the
		// session was routed through the reporting proxy.
		Deliveries: c.tokens,
		// Relay permits, built as internal/api builds them: the client's
		// token or the grant's relay proof says what may be relayed, the
		// recipe store and the node rows say from where.
		Relays: nodecontrol.NewRelayPermits(nodecontrol.RelayPermitsOptions{
			Tokens: c.tokens, Proofs: relayProofs{proofs: grants.RelayProofs, logins: c.logins},
			Grants: c.grantStore, Recipes: c.recipes, Deny: deny,
			Nodes:  relayNodes{c.nodes},
			Moves:  moves,
			Secret: func() string { return coreJWTSecret },
		}),
	}
	grants.DeliveryProof = c.tokens.DeliveryProof
	server := nodecontrol.NewServer(nodecontrol.Options{
		Nodes: c.nodes, Identities: c.nodes, Redis: c.redis, Logs: discardLogs{}, Events: discardBus{},
		Settings: func(context.Context) (map[string]string, error) {
			c.settingsMu.Lock()
			defer c.settingsMu.Unlock()
			return maps.Clone(c.settings), nil
		},
		StreamSecret: func() string { return coreJWTSecret },
		StreamTokens: c.tokens, StreamTokenKeys: c.tokens.PublicKeys,
		Recipes: c.recipes, Deny: deny, Revocations: c.recipes,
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
			r.With(s.LimitProxyAuthorize).Post("/proxy/authorize", s.HandleProxyAuthorize)
			r.With(s.LimitProxySync).Post("/proxy/sync", s.HandleProxySync)
			r.Group(func(r chi.Router) {
				r.Use(s.LimitNodePlayback)
				r.Post("/proxy/relay-permits", s.HandleProxyRelayPermit)
				r.Post("/proxy/download-budget", s.HandleProxyDownloadBudget)
			})
			r.With(s.LimitNode).Post("/proxy/artifact-missing", s.HandleProxyArtifactMissing)
		})
	})
	r.With(nodecontrol.RequireNode(nodes), nodecontrol.RequireNodeType(nodes, nodepool.NodeTypeTranscode)).Get("/api/internal/nodes/sources", s.HandleSource)
	return r
}

// readSigningKeys has the core's token service read the stored signing keys,
// as every API replica does on its refresh.
func (c *cluster) readSigningKeys(t *testing.T) {
	t.Helper()
	if err := c.tokens.Refresh(t.Context(), c.keyStore); err != nil {
		t.Fatalf("read the stream signing keys: %v", err)
	}
}

// mintToken mints claims as the core's playback API does: for the proxy the
// claims name, in the format that proxy's stored capability report
// advertises (Ed25519 for a key-only proxy, with its delivery proof), and
// the shared-secret HS256 token for a proxy that advertises none and for
// media no proxy is named for.
func (c *cluster) mintToken(claims streamtoken.Claims, ttl time.Duration) string {
	c.t.Helper()
	token, err := c.tokens.SignForProxy(c.nodes.row(max(claims.ProxyNodeID, claims.RoutingEgressNodeID)), claims, ttl)
	if err != nil {
		c.t.Fatalf("mint token: %v", err)
	}
	return token
}

// tokenAlgorithm is the alg header of a stream token.
func tokenAlgorithm(t *testing.T, token string) string {
	t.Helper()
	header, _, _ := strings.Cut(token, ".")
	raw, err := base64.RawURLEncoding.DecodeString(header)
	var decoded struct {
		Algorithm string `json:"alg"`
	}
	if err != nil || json.Unmarshal(raw, &decoded) != nil {
		t.Fatalf("token header %q does not decode", header)
	}
	return decoded.Algorithm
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
