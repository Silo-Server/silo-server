package nodee2e

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/nodeauth"
	"github.com/Silo-Server/silo-server/internal/nodeauth/nodeauthtest"
	"github.com/Silo-Server/silo-server/internal/nodeconfig"
	"github.com/Silo-Server/silo-server/internal/nodecontrol"
	"github.com/Silo-Server/silo-server/internal/nodepool"
	"github.com/Silo-Server/silo-server/internal/noderouting"
	"github.com/Silo-Server/silo-server/internal/nodesessions"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/proxy"
	"github.com/Silo-Server/silo-server/internal/proxy/corebackend"
	"github.com/Silo-Server/silo-server/internal/proxyauth"
	"github.com/Silo-Server/silo-server/internal/streamtoken"
)

// keyOnlyProxy is a proxy that holds its node key and nothing else: no
// Redis, no Postgres, no shared secret. It is built by the assembly the
// key-only startup runs (corebackend.NewNode, which cmd/silo's runProxyNode
// calls): the configuration document from the core, every seam of
// internal/proxy from corebackend over its signed client, a reporting tracker
// and an open-stream registry the revocation sync cuts. The fixture gives it
// the cluster's clock, a poster that records its reports and, until WP11, a
// stand-in relay authority; it starts none of its loops, and the tests drive
// Reconcile and Flush.
type keyOnlyProxy struct {
	id      int
	key     string
	replica int
	http    *httptest.Server
	handler atomic.Pointer[http.Handler]

	client      *nodecontrol.Client
	remote      *nodeconfig.Remote
	node        *corebackend.Node
	tracker     *nodesessions.Tracker
	streams     *playback.OpenStreams
	grants      *corebackend.Grants
	revocations *corebackend.Revocations
	poster      *recordingPoster
	reporter    *nodecontrol.Reporter
	relays      *fixtureRelays
	server      *proxy.Server
}

func (p *keyOnlyProxy) url() string { return p.http.URL }

// startProxy starts the key-only proxy proxyID against core replica 1.
func (c *cluster) startProxy(t *testing.T) *keyOnlyProxy {
	t.Helper()
	return c.startProxyAs(t, proxyID, 1)
}

// startProxyAs starts key-only proxy id against core replica replica, with
// a row and a key the core issued it.
func (c *cluster) startProxyAs(t *testing.T, id, replica int) *keyOnlyProxy {
	t.Helper()
	p := &keyOnlyProxy{id: id, replica: replica}
	p.http = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if h := p.handler.Load(); h != nil {
			(*h).ServeHTTP(w, r)
			return
		}
		http.Error(w, "proxy starting", http.StatusServiceUnavailable)
	}))
	t.Cleanup(p.http.Close)
	p.key = c.nodes.add(t, nodepool.Node{ID: id, Name: "proxy-" + strconv.Itoa(id), Type: nodepool.NodeTypeProxy, URL: p.http.URL, Enabled: true})
	c.assembleProxy(t, p)
	c.proxies[id] = p
	return p
}

// restartProxy restarts p as a new process with key: a new client, a new
// configuration read and a new assembly behind the same address.
func (c *cluster) restartProxy(t *testing.T, p *keyOnlyProxy, key string) {
	t.Helper()
	p.key = key
	c.assembleProxy(t, p)
}

// proxyDocument is a proxy's configuration document with the fixture's
// grant_cache_ms in place of the document's, which the core does not set
// yet.
type proxyDocument struct {
	*nodeconfig.Remote
	grantCacheMillis *int
}

func (d proxyDocument) Proxy() *nodecontrol.ProxyConfig {
	section := d.Remote.Proxy()
	if section == nil || d.grantCacheMillis == nil {
		return section
	}
	copied := *section
	copied.GrantCacheMillis = d.grantCacheMillis
	return &copied
}

// assembleProxy builds p as cmd/silo's key-only startup does: the signed
// client, the proxy's configuration document, the 401 hook, and
// corebackend.NewNode over them. It then stores the proxy's capability
// report on its row, as the core's health sweep does, so the core mints its
// tokens in the format it advertises.
func (c *cluster) assembleProxy(t *testing.T, p *keyOnlyProxy) {
	t.Helper()
	var err error
	if p.client, err = nodecontrol.NewClient(c.replicas[p.replica].http.URL, p.key); err != nil {
		t.Fatal(err)
	}
	p.remote = nodeconfig.NewProxyRemote(p.client, ":0")
	p.client.SetOnUnauthorized(p.remote.ReportUnauthorized)
	if err := p.remote.Load(t.Context()); err != nil {
		t.Fatalf("proxy %d configuration: %v", p.id, err)
	}
	p.relays = &fixtureRelays{c: c, proxyID: p.id, proxyKey: p.key}
	p.poster = &recordingPoster{client: p.client}
	p.node, err = corebackend.NewNode(corebackend.NodeOptions{
		Core:    p.client,
		Config:  proxyDocument{Remote: p.remote, grantCacheMillis: c.opts.grantCacheMillis},
		NodeKey: p.key,
		Reports: p.poster,
		Relays:  p.relays,
		Now:     c.clock.Now,
	})
	if err != nil {
		t.Fatalf("assemble proxy %d: %v", p.id, err)
	}
	p.tracker, p.streams, p.grants = p.node.Tracker, p.node.Streams, p.node.Grants
	p.revocations, p.reporter, p.server = p.node.Revocations, p.node.Reporter, p.node.Server
	h := p.server.Handler()
	p.handler.Store(&h)
	c.sweepCapabilities(t, p.id, p.http.URL, p.key)
}

// sweepCapabilities fetches a proxy's capability report with a request
// signed as the core signs it (the proxy's own key, or the shared secret for
// a proxy without one) and stores it on the proxy's row.
func (c *cluster) sweepCapabilities(t *testing.T, id int, url, key string) {
	t.Helper()
	req := newRequest(t, http.MethodGet, url+"/hw-capabilities", nil)
	nodeauthtest.Sign(t, req, key)
	status, _, body := do(t, req)
	var report playback.HWAccelInfo
	if err := json.Unmarshal(body, &report); status != http.StatusOK || err != nil {
		t.Fatalf("proxy %d capabilities = %d %s", id, status, body)
	}
	c.nodes.storeCapabilities(id, body, report.CapabilityHash)
}

// recordingPoster sends a proxy's reports with its signed client and keeps
// each encoded report and its outcome.
type recordingPoster struct {
	client *nodecontrol.Client
	mu     sync.Mutex
	sent   [][]byte
}

func (r *recordingPoster) PostReport(ctx context.Context, report []byte) error {
	r.mu.Lock()
	r.sent = append(r.sent, append([]byte(nil), report...))
	r.mu.Unlock()
	return r.client.PostReport(ctx, report) //nolint:wrapcheck // the client's error, as the reporter reads it
}

// last is the last report sent, decoded, and its encoding.
func (r *recordingPoster) last(t *testing.T) (nodecontrol.Report, []byte) {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.sent) == 0 {
		t.Fatal("no report sent")
	}
	raw := r.sent[len(r.sent)-1]
	var report nodecontrol.Report
	if err := json.Unmarshal(raw, &report); err != nil {
		t.Fatal(err)
	}
	return report, raw
}

// carriesDelivery reports whether report carries a media delivery record of
// sessionID.
func carriesDelivery(report nodecontrol.Report, sessionID string) bool {
	for _, record := range report.Deliveries {
		if record.SessionID == sessionID && record.Kind == nodesessions.DeliveryKindMedia {
			return true
		}
	}
	return false
}

// fixtureRelays is the stand-in for the key-only proxy's relay authority
// until WP11: it does what the core's relay-permits route and the proxy's
// permit-backed authority will do together, in process. It checks the
// relay's authority as the core does (the grant's relay proof, or the
// client's token bound to this proxy), mints a relay permit with the
// worker's key, wraps its signing key under the proxy's key, and hands the
// proxy a nodeauth.PermitSigner. The worker verifies every request against
// the permit (WP10b). WP11 replaces it with the corebackend authority over
// POST self/proxy/relay-permits.
type fixtureRelays struct {
	c        *cluster
	proxyID  int
	proxyKey string
	prepared atomic.Int64
}

var _ proxy.RelayAuthority = (*fixtureRelays)(nil)

func (f *fixtureRelays) Prepare(_ context.Context, target proxy.RelayTarget) (proxy.PreparedRelay, error) {
	switch {
	case target.RelayProof != "":
		if _, err := proxyauth.NewRelayProofs(func() string { return coreJWTSecret }).Verify(target.RelayProof, f.proxyID, target.PlaybackSessionID); err != nil {
			return proxy.PreparedRelay{}, &proxy.RelayError{Status: http.StatusForbidden, Err: err}
		}
	case target.StreamToken != "":
		claims, err := f.c.tokens.Verify(target.StreamToken)
		if err != nil {
			return proxy.PreparedRelay{}, &proxy.RelayError{Status: http.StatusForbidden, Err: err}
		}
		if bound := max(claims.ProxyNodeID, claims.RoutingEgressNodeID); bound != f.proxyID {
			return proxy.PreparedRelay{}, &proxy.RelayError{Status: http.StatusForbidden, Err: errors.New("token bound to another proxy")}
		}
	default:
		return proxy.PreparedRelay{}, &proxy.RelayError{Status: http.StatusForbidden, Err: errors.New("no relay authority")}
	}
	permit := nodeauth.RelayPermit{V: nodeauth.RelayPermitVersion, ProxyID: f.proxyID, NodeID: workerID, Exp: nodeauth.RelayPermitExpiry(time.Now())}
	if target.ArtifactID != "" {
		permit.Artifact, permit.Ops = target.ArtifactID, []string{nodeauth.RelayOpArtifact}
	} else {
		permit.Transport = target.TransportID
		permit.Ops = []string{nodeauth.RelayOpManifest, nodeauth.RelayOpSegment, nodeauth.RelayOpSegmentAck, nodeauth.RelayOpRemux}
	}
	encoded, signingKey, err := nodeauth.MintRelayPermit(f.c.workerKey, permit)
	if err != nil {
		return proxy.PreparedRelay{}, err //nolint:wrapcheck // answered 502
	}
	wrapped, err := nodeauth.WrapRelayKey(f.proxyKey, encoded, signingKey)
	if err != nil {
		return proxy.PreparedRelay{}, err //nolint:wrapcheck // answered 502
	}
	signer, err := nodeauth.NewPermitSigner(f.proxyKey, f.proxyID, nodeauth.RelayCredential{
		NodeURL: f.c.worker.url(), Permit: encoded, WrappedKey: wrapped, ValidFor: nodeauth.RelayPermitLifetime,
	})
	if err != nil {
		return proxy.PreparedRelay{}, err //nolint:wrapcheck // answered 502
	}
	f.prepared.Add(1)
	return proxy.PreparedRelay{NodeURL: f.c.worker.url(), Keys: signer}, nil
}

func (*fixtureRelays) Moved(context.Context, proxy.RelayTarget, string) (proxy.PreparedRelay, bool) {
	return proxy.PreparedRelay{}, false
}

// directClaims is the core's token for a direct play of the library file
// through proxy egress.
func (c *cluster) directClaims(sessionID string, egress int) streamtoken.Claims {
	return streamtoken.Claims{
		SessionID: sessionID, UserID: userID, ProfileID: profileID, MediaFileID: mediaFileID, MediaPath: c.media,
		PlayMethod:      string(playback.PlayDirect),
		RoutingWorkload: string(noderouting.WorkloadDirectPlay), RoutingExecution: string(noderouting.ExecutionNone),
		RoutingEgress: string(noderouting.EgressProxy), RoutingEgressNodeID: egress,
	}
}

// directCard is the grant the core writes for a /stream/v3 direct play of
// the library file through proxy egress.
func (c *cluster) directCard(sessionID string, egress int) playback.RecipeCard {
	return playback.RecipeCard{
		SessionID: sessionID, UserID: userID, ProfileID: profileID, MediaFileID: mediaFileID,
		PlayMethod: playback.PlayDirect, InputPath: c.media,
		RoutingWorkload: string(noderouting.WorkloadDirectPlay), RoutingExecution: string(noderouting.ExecutionNone),
		RoutingEgress: string(noderouting.EgressProxy), RoutingEgressNodeID: egress,
	}
}

// grantRequest is a viewer's /stream/v3 request with its access token.
func grantRequest(t *testing.T, method, url, accessToken string) *http.Request {
	t.Helper()
	req := newRequest(t, method, url, nil)
	req.Header.Set("Authorization", "Bearer "+accessToken)
	return req
}

func mediaFile(path string) *models.MediaFile {
	return &models.MediaFile{ID: mediaFileID, FilePath: path}
}

// A key-only proxy serves a direct play from a token the core minted: the
// exact bytes, a strong entity tag that does not change, a 206 resume
// validated by If-Range, and the delivery reaches the core in the proxy's
// report, which acknowledges it so the next report does not carry it again.
// The proxy holds no shared secret in its configuration.
func TestKeyOnlyDirectPlayAndResume(t *testing.T) {
	c := newCluster(t, clusterOptions{})
	want, err := os.ReadFile(c.media)
	if err != nil {
		t.Fatal(err)
	}
	p := c.startProxy(t)
	if secret := p.remote.Config().Auth.JWTSecret; secret != "" {
		t.Fatalf("the key-only proxy's configuration carries the shared secret %q", secret)
	}
	const session = "play-direct"
	url := p.url() + "/stream/direct/" + c.mintToken(c.directClaims(session, proxyID), time.Hour)

	status, header, body := do(t, newRequest(t, http.MethodGet, url, nil))
	etag := header.Get("ETag")
	if status != http.StatusOK || len(body) != len(want) || string(body) != string(want) {
		t.Fatalf("direct play = %d, %d bytes (want %d)", status, len(body), len(want))
	}
	if etag == "" || etag[0] != '"' {
		t.Fatalf("ETag = %q, want a strong entity tag", etag)
	}
	if status, header, _ := do(t, newRequest(t, http.MethodHead, url, nil)); status != http.StatusOK || header.Get("ETag") != etag {
		t.Fatalf("HEAD = %d with ETag %q, want 200 with %q", status, header.Get("ETag"), etag)
	}

	const from = 1 << 20
	resume := newRequest(t, http.MethodGet, url, nil)
	resume.Header.Set("Range", "bytes="+strconv.Itoa(from)+"-")
	resume.Header.Set("If-Range", etag)
	status, header, body = do(t, resume)
	if status != http.StatusPartialContent || string(body) != string(want[from:]) {
		t.Fatalf("resume = %d, %d bytes (want 206, %d)", status, len(body), len(want)-from)
	}
	if got, wantRange := header.Get("Content-Range"), "bytes "+strconv.Itoa(from)+"-"+strconv.Itoa(len(want)-1)+"/"+strconv.Itoa(len(want)); got != wantRange {
		t.Fatalf("Content-Range = %q, want %q", got, wantRange)
	}
	stale := newRequest(t, http.MethodGet, url, nil)
	stale.Header.Set("Range", "bytes="+strconv.Itoa(from)+"-")
	stale.Header.Set("If-Range", `"another-version"`)
	if status, _, body := do(t, stale); status != http.StatusOK || len(body) != len(want) {
		t.Fatalf("resume against another version = %d, %d bytes; want the whole file", status, len(body))
	}

	if at := c.recentDelivery(session); !at.IsZero() {
		t.Fatalf("the core recorded a delivery at %v before any report", at)
	}
	c.reconcile(t)
	if report, _ := p.poster.last(t); !carriesDelivery(report, session) {
		t.Fatalf("the report carried no delivery of %s: %+v", session, report.Deliveries)
	}
	if at := c.recentDelivery(session); at.IsZero() {
		t.Fatal("the core has no delivery record after the proxy's report")
	}
	c.reconcile(t)
	if report, _ := p.poster.last(t); carriesDelivery(report, session) {
		t.Fatal("the next report carried the acknowledged delivery again")
	}
}

// A proxy's delivery records survive a report the core failed, are written
// once the core accepts one, are not written again by a replay of that
// report, which the fence refuses; and a sibling proxy cannot extend the
// session's activity by reporting it, with or without the first proxy's
// delivery proof.
func TestReportRetryFenceAndForeignDelivery(t *testing.T) {
	c := newCluster(t, clusterOptions{})
	a := c.startProxy(t)
	b := c.startProxyAs(t, otherProxyID, 0)
	const session = "play-fenced"
	c.putGrant(c.directCard(session, proxyID))
	access := c.accessToken(userID, defaultLogin)
	if status, _, body := do(t, grantRequest(t, http.MethodGet, a.url()+"/stream/v3/"+session, access)); status != http.StatusOK || len(body) != mediaSize {
		t.Fatalf("grant direct play = %d, %d bytes", status, len(body))
	}

	// A report the core fails keeps its records for the next one.
	c.calls.failPath(nodecontrol.PathReport, http.StatusServiceUnavailable)
	if err := a.reporter.Flush(t.Context()); err == nil {
		t.Fatal("a report the core failed returned no error")
	}
	if at := c.recentDelivery(session); !at.IsZero() {
		t.Fatal("a failed report wrote a delivery record")
	}
	c.calls.failPath(nodecontrol.PathReport, 0)
	if err := a.reporter.Flush(t.Context()); err != nil {
		t.Fatalf("report after the core recovered: %v", err)
	}
	accepted, raw := a.poster.last(t)
	if !carriesDelivery(accepted, session) || c.recentDelivery(session).IsZero() {
		t.Fatalf("the retried report did not deliver the record: %+v", accepted.Deliveries)
	}
	for _, s := range accepted.Sessions {
		if s.SessionID == session && s.DeliveryProof == "" {
			t.Fatal("the report lists the grant's session without its delivery proof")
		}
	}

	// A replay of the accepted report is refused by the fence.
	if err := a.client.PostReport(t.Context(), raw); nodecontrol.Status(err) != http.StatusConflict {
		t.Fatalf("replayed report = %v, want 409", err)
	}

	// Age the record on the core's Redis clock, then let the sibling report
	// the session as its own.
	c.mr.FastForward(20 * time.Second)
	aged := c.recentDelivery(session)
	if time.Since(aged) < 15*time.Second {
		t.Fatalf("delivery recorded %v ago, want about 20s", time.Since(aged))
	}
	stolenProof, err := c.tokens.DeliveryProof(proxyID, session, time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	reportOf := func(p *keyOnlyProxy, seq uint64, proof string) []byte {
		return mustJSON(t, nodecontrol.Report{
			BootID: strconv.FormatInt(time.Now().UnixNano(), 10), Seq: seq,
			Sessions: []nodesessions.SessionInfo{{
				SessionID: session, NodeURL: p.url(), NodeName: "proxy-" + strconv.Itoa(p.id), Type: "direct_play",
				StartedAt: time.Now().UTC().Format(time.RFC3339), DeliveryProof: proof,
			}},
			Deliveries: []nodesessions.DeliveryRecord{{SessionID: session, Kind: nodesessions.DeliveryKindMedia}},
		})
	}
	for i, proof := range []string{"", stolenProof} {
		if err := b.client.PostReport(t.Context(), reportOf(b, uint64(i+1), proof)); err != nil {
			t.Fatalf("sibling's report %d: %v", i, err)
		}
		if got := c.recentDelivery(session); got.After(aged.Add(time.Second)) {
			t.Fatalf("sibling's report %d moved the session's last delivery from %v to %v", i, aged, got)
		}
	}

	// The same report from the proxy the session was assigned to, with its
	// own proof, does extend it: the sibling's was refused for whose it was.
	if err := a.client.PostReport(t.Context(), reportOf(a, 1, stolenProof)); err != nil {
		t.Fatal(err)
	}
	if got := c.recentDelivery(session); !got.After(aged.Add(5 * time.Second)) {
		t.Fatalf("the assigned proxy's report left the last delivery at %v", got)
	}
}
