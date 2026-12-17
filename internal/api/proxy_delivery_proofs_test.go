package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"

	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/nodeauth/nodeauthtest"
	"github.com/Silo-Server/silo-server/internal/nodecontrol"
	"github.com/Silo-Server/silo-server/internal/nodepool"
	"github.com/Silo-Server/silo-server/internal/noderouting"
	"github.com/Silo-Server/silo-server/internal/nodesessions"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/proxy"
	"github.com/Silo-Server/silo-server/internal/proxyauth/proxyauthtest"
	"github.com/Silo-Server/silo-server/internal/streamtoken"
)

const deliveryTestSecret = "delivery-proof-test-secret"

// keyedProxies are two key-only proxies the core knows: the session's own
// (proxyauthtest.ProxyID) and another.
type keyedProxies map[int]string

func (k keyedProxies) NodeKey(id int) (string, error) {
	if key, ok := k[id]; ok {
		return key, nil
	}
	return "", nodepool.ErrNoNodeKey
}
func (k keyedProxies) ReloadNodeKey(id int) (string, error) { return k.NodeKey(id) }
func (k keyedProxies) Identity(id int) (nodepool.Identity, bool) {
	if _, ok := k[id]; !ok {
		return nodepool.Identity{}, false
	}
	return nodepool.Identity{ID: id, Name: "edge", Type: nodepool.NodeTypeProxy, URL: "http://edge"}, true
}

// keyOnlyRuntime is a key-only proxy's configuration: no shared secret.
type keyOnlyRuntime struct{ id int }

func (r keyOnlyRuntime) Config() *config.Config            { return &config.Config{} }
func (r keyOnlyRuntime) NodeRowID() (int, bool)            { return r.id, true }
func (r keyOnlyRuntime) ForceReload(context.Context) error { return nil }

// coreGrants authorizes every /stream/v3 request as the core's authorize
// route answers it: the card, and the delivery proof the core mints.
type coreGrants struct {
	card  playback.RecipeCard
	proof func(proxyID int, sessionID string, expires time.Time) (string, error)
}

func (g coreGrants) AuthorizeGrant(_ context.Context, sessionID, _ string) (*proxy.AuthorizedGrant, *proxy.GrantRefusal) {
	proof, err := g.proof(proxyauthtest.ProxyID, sessionID, time.Now().Add(time.Hour))
	if err != nil || g.card.SessionID != sessionID {
		return nil, &proxy.GrantRefusal{Status: http.StatusServiceUnavailable, Code: "unavailable"}
	}
	return &proxy.AuthorizedGrant{Card: g.card, UserID: g.card.UserID, LoginSessionID: "login-1", DeliveryProof: proof}, nil
}

// A key-only proxy's delivery records reach the idle sweep for the sessions
// the core assigned to it, on a token route (the Ed25519 token's delivery
// proof) and on /stream/v3 (the authorize answer's), end to end: the proxy
// serves both, its tracker reports them, and the core's report route checks
// the proofs with the token service this server wires. Another proxy that
// lists the same sessions with the same proofs writes nothing.
func TestKeyOnlyProxyDeliveryRecordsNeedItsOwnSessions(t *testing.T) {
	ownKey, err := nodepool.GenerateNodeKey(proxyauthtest.ProxyID)
	if err != nil {
		t.Fatal(err)
	}
	otherKey, err := nodepool.GenerateNodeKey(proxyauthtest.OtherProxyID)
	if err != nil {
		t.Fatal(err)
	}
	keys := keyedProxies{proxyauthtest.ProxyID: ownKey, proxyauthtest.OtherProxyID: otherKey}
	tokens := auth.NewStreamTokens(func() string { return deliveryTestSecret }, keys.NodeKey)
	signing, err := auth.ParseStreamSigningKeys(auth.NewStreamSigningKeysFromSeed(bytes.Repeat([]byte{7}, 32)))
	if err != nil {
		t.Fatal(err)
	}
	if err := tokens.SetKeys(signing); err != nil {
		t.Fatal(err)
	}
	deps := Dependencies{StreamTokens: tokens}

	// The key-only proxy: Ed25519 tokens only, grants from the core, a
	// reporting tracker.
	media := filepath.Join(t.TempDir(), "movie.mp4")
	if err := os.WriteFile(media, bytes.Repeat([]byte("m"), 4096), 0o600); err != nil {
		t.Fatal(err)
	}
	tracker := nodesessions.NewReportingTracker("http://edge", "edge", nodepool.NodeTypeProxy)
	tracker.ReportSnapshot()
	srv := proxy.NewServer(keyOnlyRuntime{id: proxyauthtest.ProxyID}, tracker)
	srv.SetTokenVerifier(streamtoken.NewProxyVerifier(tokens.PublicKeys,
		func() (int, bool) { return proxyauthtest.ProxyID, true }, func() string { return ownKey }))
	srv.SetGrantAuthorizer(coreGrants{card: proxyauthtest.Card("grant-session", media), proof: deps.proxyDeliveryProofMinter()})
	edge := httptest.NewServer(srv.Handler())
	t.Cleanup(edge.Close)

	report, _ := json.Marshal(playback.HWAccelInfo{TransportFeatures: []string{playback.TransportFeatureStreamTokenEd25519V1}})
	token, err := tokens.SignForProxy(&nodepool.Node{ID: proxyauthtest.ProxyID, Type: nodepool.NodeTypeProxy, URL: "http://edge", Capabilities: report},
		streamtoken.Claims{
			SessionID: "token-session", MediaPath: media, PlayMethod: string(playback.PlayDirect), UserID: proxyauthtest.UserID, MediaFileID: 42,
			RoutingWorkload: string(noderouting.WorkloadDirectPlay), RoutingExecution: string(noderouting.ExecutionNone), RoutingEgress: string(noderouting.EgressProxy),
		}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	play := func(path, bearer string) {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, edge.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		resp, err := edge.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s = %d", path, resp.StatusCode)
		}
	}
	play("/stream/direct/"+token, "")
	play("/stream/v3/grant-session", "access-token")
	// A response's delivery is recorded as its handler finishes, which can
	// be after the client read the last byte.
	sessions := []string{"token-session", "grant-session"}
	snapshot := tracker.ReportSnapshot()
	for deadline := time.Now().Add(5 * time.Second); len(snapshot.Deliveries) < 2 && time.Now().Before(deadline); {
		//nolint:forbidigo // The record is made as the handler's copy returns, which a client that read every byte cannot observe; this polls the tracker for it.
		time.Sleep(10 * time.Millisecond)
		snapshot = tracker.ReportSnapshot()
	}
	if len(snapshot.Deliveries) != 2 {
		t.Fatalf("the proxy reports %d delivery records, want one for each session", len(snapshot.Deliveries))
	}

	core := newReportRoute(t, deps, keys)
	send := func(id int, key string) {
		core.send(t, id, key, nodecontrol.Report{BootID: "1800000000000000000", Seq: 1, Sessions: snapshot.Sessions, Deliveries: snapshot.Deliveries})
	}
	recent := func() map[string]nodesessions.Delivery { return core.recent(t, sessions) }

	send(proxyauthtest.OtherProxyID, otherKey)
	if got := recent(); len(got) != 0 {
		t.Fatalf("another proxy dated sessions assigned to proxy %d with their proofs: %v", proxyauthtest.ProxyID, got)
	}
	send(proxyauthtest.ProxyID, ownKey)
	got := recent()
	for _, session := range sessions {
		if got[session].Media.IsZero() {
			t.Fatalf("the assigned proxy's delivery of %s was not written: %v", session, got)
		}
	}
}

// reportRoute is the core's self/report route with deps' proxy options, over
// a miniredis the delivery records land in.
type reportRoute struct {
	handler http.Handler
	redis   *redis.Client
}

func newReportRoute(t *testing.T, deps Dependencies, keys keyedProxies) *reportRoute {
	t.Helper()
	rdb := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	control := nodecontrol.NewServer(nodecontrol.Options{Identities: keys, Redis: rdb, Proxy: deps.proxyControlOptions()})
	return &reportRoute{handler: nodecontrol.RequireNode(keys)(http.HandlerFunc(control.HandleReport)), redis: rdb}
}

// send posts report as proxy id, signed with key, and wants it taken.
func (c *reportRoute) send(t *testing.T, id int, key string, report nodecontrol.Report) {
	t.Helper()
	body, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, nodecontrol.PathReport, bytes.NewReader(body))
	nodeauthtest.SignFromNode(t, req, id, key)
	rec := httptest.NewRecorder()
	c.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("report of proxy %d = %d %s", id, rec.Code, rec.Body.String())
	}
}

// recent reads the delivery records written for sessions.
func (c *reportRoute) recent(t *testing.T, sessions []string) map[string]nodesessions.Delivery {
	t.Helper()
	got, err := nodesessions.RecentDeliveries(t.Context(), c.redis, sessions)
	if err != nil {
		t.Fatal(err)
	}
	return got
}
