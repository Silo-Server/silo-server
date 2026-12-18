package corebackend

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/nodeauth"
	"github.com/Silo-Server/silo-server/internal/nodecontrol"
	"github.com/Silo-Server/silo-server/internal/nodepool"
	"github.com/Silo-Server/silo-server/internal/proxy"
	"github.com/Silo-Server/silo-server/internal/transcodeproxy"
)

const relayTestProxyID = 21

// permitCore is the core's relay-permits route: it mints real permits with
// the node keys it holds, and wraps them for the proxy.
type permitCore struct {
	t        *testing.T
	proxyKey string
	// nodes are the keys and ids of the transcode nodes, by URL.
	nodes map[string]permitNode

	mu sync.Mutex
	// nodeURL is the node the next answers name; moveTo the node a request
	// with failed nodes is answered with.
	nodeURL, moveTo string
	validMillis     int
	forwardToken    string
	err             error
	requests        []nodecontrol.RelayPermitRequest
	calls           atomic.Int32
	// hold, when set, blocks every call until it is closed.
	hold chan struct{}
}

type permitNode struct {
	id  int
	key string
}

func newPermitCore(t *testing.T) *permitCore {
	t.Helper()
	key := func(id int) string {
		generated, err := nodepool.GenerateNodeKey(id)
		if err != nil {
			t.Fatal(err)
		}
		return generated
	}
	return &permitCore{
		t: t, proxyKey: key(relayTestProxyID),
		nodes: map[string]permitNode{
			"http://gpu-a:8080": {31, key(31)},
			"http://gpu-b:8080": {32, key(32)},
		},
		nodeURL: "http://gpu-a:8080", validMillis: 30000,
	}
}

func (c *permitCore) RelayPermit(ctx context.Context, req nodecontrol.RelayPermitRequest) (*nodecontrol.RelayPermitResponse, error) {
	c.calls.Add(1)
	c.mu.Lock()
	hold := c.hold
	c.requests = append(c.requests, req)
	nodeURL, validMillis, forward, err := c.nodeURL, c.validMillis, c.forwardToken, c.err
	if len(req.FailedNodes) > 0 && c.moveTo != "" {
		nodeURL = c.moveTo
		c.nodeURL = c.moveTo
	}
	c.mu.Unlock()
	if hold != nil {
		select {
		case <-hold:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if err != nil {
		return nil, err
	}
	node := c.nodes[nodeURL]
	permit := nodeauth.RelayPermit{ProxyID: relayTestProxyID, NodeID: node.id, Exp: nodeauth.RelayPermitExpiry(time.Now())}
	if req.ArtifactID != "" {
		permit.Artifact, permit.Ops = req.ArtifactID, []string{nodeauth.RelayOpArtifact}
	} else {
		permit.Transport = req.TransportID
		permit.Ops = []string{nodeauth.RelayOpManifest, nodeauth.RelayOpSegment, nodeauth.RelayOpSegmentAck, nodeauth.RelayOpRemux}
	}
	encoded, signingKey, err := nodeauth.MintRelayPermit(node.key, permit)
	if err != nil {
		return nil, err
	}
	wrapped, err := nodeauth.WrapRelayKey(c.proxyKey, encoded, signingKey)
	if err != nil {
		return nil, err
	}
	return &nodecontrol.RelayPermitResponse{
		NodeID: node.id, NodeURL: nodeURL, Permit: encoded, WrappedKey: wrapped,
		ForwardToken: forward, ExpiresAt: permit.Exp, ValidMillis: validMillis,
	}, nil
}

func (c *permitCore) set(change func(c *permitCore)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	change(c)
}

func (c *permitCore) sent() []nodecontrol.RelayPermitRequest {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.requests)
}

// relayClock is a clock a test moves.
type relayClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *relayClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *relayClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func newTestRelay(core *permitCore) (*Relay, *relayClock) {
	clock := &relayClock{now: time.Now()}
	relay := NewRelay(core, RelayOptions{
		ProxyID: func() (int, bool) { return relayTestProxyID, true },
		OwnKey:  func() string { return core.proxyKey },
		Now:     clock.Now,
	})
	return relay, clock
}

func hlsTarget(transport string) proxy.RelayTarget {
	return proxy.RelayTarget{
		TransportID: transport, PlaybackSessionID: "play-" + transport,
		StreamToken: "client-token-" + transport, TokenNode: "http://gpu-a:8080",
	}
}

// signedBy signs a request for path on the prepared relay's node and returns
// the permit the node would verify it under, or the signing error.
func signedBy(t *testing.T, core *permitCore, prepared proxy.PreparedRelay, method, path string) (*nodeauth.RelayPermit, error) {
	t.Helper()
	req := httptest.NewRequest(method, prepared.NodeURL+path, nil)
	if err := nodeauth.SignTranscode(req, prepared.NodeURL, prepared.Keys); err != nil {
		return nil, err
	}
	node := core.nodes[prepared.NodeURL]
	// The node sees the path without its own base URL.
	received := httptest.NewRequest(method, path, nil)
	received.Header = req.Header.Clone()
	permit, err := nodeauth.VerifyRelay(received, node.key, node.id)
	if err != nil {
		t.Fatalf("the node refuses the relay's signature for %s %s: %v", method, path, err)
	}
	return permit, nil
}

// waitForRelay waits for cond, which observes what a background refresh
// changes.
func waitForRelay(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond) //nolint:forbidigo // polls the relay cache, the observable state a background refresh changes
	}
}

// A relay asks the core once for its target, sends it the client's token and
// the node the token names, relays where the core says, and signs under the
// permit: the node accepts the request, and nothing can read a key out of
// the relay's keyring.
func TestRelayAsksTheCoreOncePerTargetAndSignsUnderThePermit(t *testing.T) {
	core := newPermitCore(t)
	core.forwardToken = "core-minted-forward-token"
	relay, _ := newTestRelay(core)
	target := hlsTarget("transport-1")
	target.RelayProof = "relay-proof"

	var prepared proxy.PreparedRelay
	for range 3 {
		var err error
		if prepared, err = relay.Prepare(t.Context(), target); err != nil {
			t.Fatal(err)
		}
	}
	if got := core.calls.Load(); got != 1 {
		t.Fatalf("core calls = %d, want 1 for one target", got)
	}
	sent := core.sent()[0]
	if sent.TransportID != "transport-1" || sent.PlaybackSessionID != "play-transport-1" || sent.StreamToken != target.StreamToken ||
		sent.RelayProof != "relay-proof" || sent.TokenNode != target.TokenNode || len(sent.FailedNodes) != 0 {
		t.Fatalf("request = %+v, want the target's authority as presented", sent)
	}
	if prepared.NodeURL != "http://gpu-a:8080" || prepared.ForwardToken != "core-minted-forward-token" {
		t.Fatalf("prepared = %s, forward token %q; want the core's node and its forward token", prepared.NodeURL, prepared.ForwardToken)
	}
	permit, err := signedBy(t, core, prepared, http.MethodGet, "/transcode/transport-1/master.m3u8")
	if err != nil {
		t.Fatal(err)
	}
	if permit.Transport != "transport-1" || permit.ProxyID != relayTestProxyID || permit.NodeID != 31 {
		t.Fatalf("signed under %+v", permit)
	}
	if key, err := prepared.Keys.KeyFor(nodeauth.TargetTranscode, prepared.NodeURL); err == nil || key != "" {
		t.Fatalf("the relay's keyring handed out a key: %q, %v", key, err)
	}
	// A request to another node, or for another transport, is not signed.
	other := httptest.NewRequest(http.MethodGet, "http://gpu-b:8080/transcode/transport-1/master.m3u8", nil)
	if err := nodeauth.SignTranscode(other, "http://gpu-b:8080", prepared.Keys); !transcodeproxy.NodeUnsignable(err) {
		t.Fatalf("signing for another node = %v, want it refused as unsignable", err)
	}
	if _, err := signedBy(t, core, prepared, http.MethodGet, "/transcode/transport-2/master.m3u8"); !transcodeproxy.NodeUnsignable(err) {
		t.Fatalf("signing for another transport = %v, want it refused as unsignable", err)
	}
}

// Relays of different targets run at once and each signs under its own
// permit; concurrent relays of one target share one call to the core.
func TestConcurrentRelaysNeverShareTargetCredentials(t *testing.T) {
	core := newPermitCore(t)
	relay, _ := newTestRelay(core)
	targets := []proxy.RelayTarget{
		hlsTarget("transport-1"), hlsTarget("transport-2"),
		{ArtifactID: "artifact-1", StreamToken: "download-token", TokenNode: "http://gpu-a:8080"},
	}
	paths := []string{"/transcode/transport-1/segment/seg_00001.ts", "/transcode/transport-2/segment/seg_00001.ts", "/downloads/artifacts/artifact-1"}

	var wg sync.WaitGroup
	for range 16 {
		for i, target := range targets {
			wg.Go(func() {
				prepared, err := relay.Prepare(t.Context(), target)
				if err != nil {
					t.Errorf("prepare %d: %v", i, err)
					return
				}
				permit, err := signedBy(t, core, prepared, http.MethodGet, paths[i])
				if err != nil {
					t.Errorf("relay %d could not sign its own request: %v", i, err)
					return
				}
				if permit.Transport != target.TransportID || permit.Artifact != target.ArtifactID {
					t.Errorf("relay %d signed under a permit for %q/%q", i, permit.Transport, permit.Artifact)
				}
				for j, path := range paths {
					if j == i {
						continue
					}
					req := httptest.NewRequest(http.MethodGet, prepared.NodeURL+path, nil)
					if err := nodeauth.SignTranscode(req, prepared.NodeURL, prepared.Keys); err == nil {
						t.Errorf("relay %d signed target %d's request", i, j)
					}
				}
			})
		}
	}
	wg.Wait()
	if got := core.calls.Load(); got != int32(len(targets)) {
		t.Fatalf("core calls = %d, want one per target (%d)", got, len(targets))
	}
	if relay.Len() != len(targets) {
		t.Fatalf("cache holds %d targets, want %d", relay.Len(), len(targets))
	}
}

// A credential is replaced at half its lifetime, in the background, while
// the old one still serves; a store-backed transport is asked about every
// five seconds; and a relay never starts with a credential about to lapse.
func TestRelayRefreshesBeforeExpiry(t *testing.T) {
	core := newPermitCore(t)
	relay, clock := newTestRelay(core)
	target := hlsTarget("transport-1")
	first, err := relay.Prepare(t.Context(), target)
	if err != nil {
		t.Fatal(err)
	}
	permitOf := func(prepared proxy.PreparedRelay) int64 {
		permit, err := signedBy(t, core, prepared, http.MethodGet, "/transcode/"+target.TransportID+"/master.m3u8")
		if err != nil {
			t.Fatal(err)
		}
		return permit.Exp
	}

	clock.advance(14 * time.Second)
	if _, err := relay.Prepare(t.Context(), target); err != nil || core.calls.Load() != 1 {
		t.Fatalf("before half the lifetime: %v, %d core calls; want the cached credential", err, core.calls.Load())
	}

	// Past half: the request is served at once with what it has, and the
	// replacement arrives behind it. The core is held so the order shows.
	hold := make(chan struct{})
	core.set(func(c *permitCore) { c.hold = hold })
	clock.advance(2 * time.Second)
	for range 4 {
		served, err := relay.Prepare(t.Context(), target)
		if err != nil || permitOf(served) != permitOf(first) {
			t.Fatalf("a request during the refresh: %v; want the old credential, still valid", err)
		}
	}
	waitForRelay(t, "the refresh to reach the core", func() bool { return core.calls.Load() == 2 })
	core.set(func(c *permitCore) { c.hold = nil })
	close(hold)
	waitForRelay(t, "the refreshed credential", func() bool {
		entry := relay.current(keyOf(target))
		return entry != nil && entry.signer != first.Keys.(*relayKeys).cred.Load().signer
	})
	if got := core.calls.Load(); got != 2 {
		t.Fatalf("core calls = %d, want exactly one refresh", got)
	}

	// A core that cannot be asked leaves the credential in use, and is not
	// asked again by every request.
	core.set(func(c *permitCore) { c.err = &nodecontrol.StatusError{Status: http.StatusServiceUnavailable} })
	clock.advance(16 * time.Second)
	if _, err := relay.Prepare(t.Context(), target); err != nil {
		t.Fatalf("with the core away and a valid credential: %v", err)
	}
	waitForRelay(t, "the failed refresh", func() bool { return core.calls.Load() == 3 })
	waitForRelay(t, "the failed refresh to settle", func() bool {
		relay.mu.Lock()
		defer relay.mu.Unlock()
		return !relay.entries[keyOf(target)].refreshing
	})
	for range 5 {
		if _, err := relay.Prepare(t.Context(), target); err != nil {
			t.Fatal(err)
		}
	}
	if got := core.calls.Load(); got != 3 {
		t.Fatalf("core calls = %d, want no retry within a second of a failed refresh", got)
	}

	// Past the credential's own end nothing is left to serve with: the
	// request asks the core itself and gets its answer.
	clock.advance(15 * time.Second)
	_, err = relay.Prepare(t.Context(), target)
	if refusal, ok := errors.AsType[*proxy.RelayError](err); !ok || refusal.Status != http.StatusServiceUnavailable || refusal.RetryAfter <= 0 {
		t.Fatalf("with a lapsed credential and the core away: %v, want a 503 with Retry-After", err)
	}

	// A store-backed transport is re-asked every five seconds, as a proxy
	// that reads the record re-reads it.
	core.set(func(c *permitCore) { c.err = nil })
	moving := hlsTarget("compat-1")
	moving.StoreBacked = true
	if _, err := relay.Prepare(t.Context(), moving); err != nil {
		t.Fatal(err)
	}
	before := core.calls.Load()
	clock.advance(4 * time.Second)
	if _, err := relay.Prepare(t.Context(), moving); err != nil || core.calls.Load() != before {
		t.Fatalf("store-backed transport re-asked after 4 s: %v, %d calls", err, core.calls.Load()-before)
	}
	clock.advance(2 * time.Second)
	if _, err := relay.Prepare(t.Context(), moving); err != nil {
		t.Fatal(err)
	}
	waitForRelay(t, "the store-backed recheck", func() bool { return core.calls.Load() == before+1 })
}

// A refresh the core refuses ends the credential: the next request asks
// again and answers what the core answers.
func TestRelayDropsACredentialTheCoreNoLongerStandsBehind(t *testing.T) {
	core := newPermitCore(t)
	relay, clock := newTestRelay(core)
	target := hlsTarget("transport-1")
	if _, err := relay.Prepare(t.Context(), target); err != nil {
		t.Fatal(err)
	}
	core.set(func(c *permitCore) {
		c.err = &nodecontrol.StatusError{Status: http.StatusGone, Reason: nodecontrol.ProxyRefusalDenied}
	})
	clock.advance(16 * time.Second)
	if _, err := relay.Prepare(t.Context(), target); err != nil {
		t.Fatalf("the request that noticed is served with what it has: %v", err)
	}
	waitForRelay(t, "the refused refresh", func() bool { return relay.current(keyOf(target)) == nil })
	_, err := relay.Prepare(t.Context(), target)
	if refusal, ok := errors.AsType[*proxy.RelayError](err); !ok || refusal.Status != http.StatusGone {
		t.Fatalf("after the core denied the session: %v, want a 410", err)
	}
}

// A segment acknowledgement is signed when the segment has been delivered,
// which can be after the relay's permit lapsed. The relay's keyring then
// signs under a fresh permit for the same node, and the node accepts it.
func TestLateAcknowledgementSignsWithAFreshPermit(t *testing.T) {
	core := newPermitCore(t)
	var acknowledged atomic.Int32
	var nodeURL string
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := core.nodes[nodeURL]
		permit, err := nodeauth.VerifyRelay(r, key.key, key.id)
		if err != nil || r.Header.Get(transcodeproxy.GenerationHeader) != "generation-7" {
			t.Errorf("node refuses the acknowledgement: %v", err)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if !slices.Contains(permit.Ops, nodeauth.RelayOpSegmentAck) {
			t.Errorf("acknowledged under %+v", permit)
		}
		acknowledged.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer node.Close()
	nodeURL = node.URL
	core.nodes[nodeURL] = permitNode{id: 41, key: core.nodes["http://gpu-a:8080"].key}
	// The first permit lives a moment; every later one the full lifetime.
	core.set(func(c *permitCore) { c.nodeURL, c.validMillis = nodeURL, 60 })
	relay := NewRelay(core, RelayOptions{
		ProxyID: func() (int, bool) { return relayTestProxyID, true },
		OwnKey:  func() string { return core.proxyKey },
	})
	target := hlsTarget("transport-1")
	prepared, err := relay.Prepare(t.Context(), target)
	if err != nil {
		t.Fatal(err)
	}
	core.set(func(c *permitCore) { c.validMillis = 30000 })
	signer := prepared.Keys.(*relayKeys).cred.Load().signer
	waitForRelay(t, "the relay's permit to lapse", signer.Expired)

	path := "/transcode/transport-1/segment/seg_00007.ts"
	if err := transcodeproxy.Acknowledge(t.Context(), node.Client(), nodeURL, path, prepared.Keys, "generation-7"); err != nil {
		t.Fatalf("late acknowledgement: %v", err)
	}
	if acknowledged.Load() != 1 || core.calls.Load() != 2 {
		t.Fatalf("acknowledged %d times with %d core calls; want 1 under a second permit", acknowledged.Load(), core.calls.Load())
	}
	// The relay keeps its fresh permit: another request of it asks nobody.
	if err := transcodeproxy.Acknowledge(t.Context(), node.Client(), nodeURL, path, prepared.Keys, "generation-7"); err != nil || core.calls.Load() != 2 {
		t.Fatalf("second acknowledgement: %v, %d core calls", err, core.calls.Load())
	}

	// A relay whose transport has since moved cannot sign for the node it
	// left, and sends that node nothing.
	stale := hlsTarget("transport-2")
	core.set(func(c *permitCore) { c.validMillis = 60 })
	left, err := relay.Prepare(t.Context(), stale)
	if err != nil {
		t.Fatal(err)
	}
	core.set(func(c *permitCore) { c.nodeURL, c.validMillis = "http://gpu-b:8080", 30000 })
	waitForRelay(t, "the second relay's permit to lapse", left.Keys.(*relayKeys).cred.Load().signer.Expired)
	err = transcodeproxy.Acknowledge(t.Context(), node.Client(), nodeURL, "/transcode/transport-2/segment/seg_00007.ts", left.Keys, "generation-7")
	if !transcodeproxy.NodeUnsignable(err) || acknowledged.Load() != 2 {
		t.Fatalf("acknowledgement to a node the transport left: %v (node saw %d), want it unsigned and unsent", err, acknowledged.Load())
	}
}

// A node's 401 does not say whether the permit or the forwarded token was
// refused. The first one drops the credential, so a rotated node key heals
// with the next relay; refusals that keep coming do not become a call to the
// core each.
func TestRelayBoundsRemintingOnNode401(t *testing.T) {
	core := newPermitCore(t)
	relay, clock := newTestRelay(core)
	target := hlsTarget("remux-1")

	prepared, err := relay.Prepare(t.Context(), target)
	if err != nil {
		t.Fatal(err)
	}
	transcodeproxy.WarnNodeRefusedRelay(t.Context(), "proxy", prepared.NodeURL, http.StatusUnauthorized, prepared.Keys)
	if prepared, err = relay.Prepare(t.Context(), target); err != nil || core.calls.Load() != 2 {
		t.Fatalf("after the first 401: %v, %d core calls; want a fresh permit", err, core.calls.Load())
	}
	for range 50 {
		transcodeproxy.WarnNodeRefusedRelay(t.Context(), "proxy", prepared.NodeURL, http.StatusUnauthorized, prepared.Keys)
		if prepared, err = relay.Prepare(t.Context(), target); err != nil {
			t.Fatal(err)
		}
	}
	if got := core.calls.Load(); got != 2 {
		t.Fatalf("50 more 401s made %d more core calls, want none inside %s", got-2, relayRefusedRemint)
	}
	clock.advance(relayRefusedRemint)
	transcodeproxy.WarnNodeRefusedRelay(t.Context(), "proxy", prepared.NodeURL, http.StatusUnauthorized, prepared.Keys)
	if prepared, err = relay.Prepare(t.Context(), target); err != nil || core.calls.Load() != 3 {
		t.Fatalf("after the bound: %v, %d core calls; want one more permit", err, core.calls.Load())
	}

	// A refusal reported by a relay that still holds an older credential
	// does not drop the current one.
	old := prepared
	clock.advance(16 * time.Second)
	if _, err = relay.Prepare(t.Context(), target); err != nil {
		t.Fatal(err)
	}
	waitForRelay(t, "the refresh past half the lifetime", func() bool { return core.calls.Load() == 4 })
	waitForRelay(t, "the refreshed credential", func() bool {
		current := relay.current(keyOf(target))
		return current != nil && current != old.Keys.(*relayKeys).cred.Load()
	})
	transcodeproxy.WarnNodeRefusedRelay(t.Context(), "proxy", old.NodeURL, http.StatusUnauthorized, old.Keys)
	if _, err = relay.Prepare(t.Context(), target); err != nil || core.calls.Load() != 4 {
		t.Fatalf("a stale relay's 401 dropped the current credential: %v, %d core calls", err, core.calls.Load())
	}
}

// When a store-backed transport's node does not answer, the relay tells the
// core which nodes failed and relays to the node the core answers with, under
// a permit for that node. Later relays go straight there.
func TestStoreBackedRelayFollowsAMoveThroughTheCore(t *testing.T) {
	core := newPermitCore(t)
	relay, _ := newTestRelay(core)
	target := hlsTarget("compat-1")
	target.StoreBacked = true
	first, err := relay.Prepare(t.Context(), target)
	if err != nil || first.NodeURL != "http://gpu-a:8080" {
		t.Fatalf("prepare = %s, %v", first.NodeURL, err)
	}

	core.set(func(c *permitCore) { c.moveTo = "http://gpu-b:8080" })
	target.FailedNodes = []string{"http://gpu-old:8080"}
	moved, ok := relay.Moved(t.Context(), target, "http://gpu-a:8080")
	if !ok || moved.NodeURL != "http://gpu-b:8080" {
		t.Fatalf("moved = %s, %v; want the core's new node", moved.NodeURL, ok)
	}
	sent := core.sent()
	if got := sent[len(sent)-1].FailedNodes; !slices.Equal(got, []string{"http://gpu-old:8080", "http://gpu-a:8080"}) {
		t.Fatalf("failed_nodes = %v, want every node this request could not reach", got)
	}
	permit, err := signedBy(t, core, moved, http.MethodGet, "/transcode/compat-1/segment/seg_00003.ts")
	if err != nil || permit.NodeID != 32 {
		t.Fatalf("after the move signed under %+v, %v; want a permit for the new node", permit, err)
	}
	calls := core.calls.Load()
	target.FailedNodes = nil
	if next, err := relay.Prepare(t.Context(), target); err != nil || next.NodeURL != "http://gpu-b:8080" || core.calls.Load() != calls {
		t.Fatalf("next relay = %s, %v, %d more core calls; want the new node from the cache", next.NodeURL, err, core.calls.Load()-calls)
	}

	// The core has nowhere to move it: no relay, and nothing to retry with.
	core.set(func(c *permitCore) {
		c.err = &nodecontrol.StatusError{Status: http.StatusConflict, Reason: nodecontrol.ProxyRefusalNodeUnavailable}
	})
	if _, ok := relay.Moved(t.Context(), target, "http://gpu-b:8080"); ok {
		t.Fatal("followed a move the core refused")
	}
	// The core still names the node that failed.
	core.set(func(c *permitCore) { c.err, c.moveTo = nil, "http://gpu-b:8080" })
	if _, ok := relay.Moved(t.Context(), target, "http://gpu-b:8080/"); ok {
		t.Fatal("followed a move back to the node that did not answer")
	}

	// A transport that is not store-backed never moves, and nobody is asked.
	calls = core.calls.Load()
	native := hlsTarget("transport-1")
	if _, ok := relay.Moved(t.Context(), native, "http://gpu-a:8080"); ok || core.calls.Load() != calls {
		t.Fatalf("a token-carried transport asked for a move (%d core calls)", core.calls.Load()-calls)
	}
}

// What the core answers picks what the client is told: the session ended
// (410), the transport is gone (404), the core cannot be asked (503 with
// Retry-After), and everything about this proxy or the node is a 502 like
// any node the proxy cannot sign for. A 401 from the core, which is about
// the proxy's own key, never reaches the client as one.
func TestRelayMapsCoreRefusalsToClientStatuses(t *testing.T) {
	status := func(code int, reason string, retry time.Duration) error {
		return &nodecontrol.StatusError{Path: nodecontrol.PathProxyRelayPermits, Status: code, Reason: reason, RetryAfter: retry}
	}
	for _, tc := range []struct {
		name       string
		err        error
		wantStatus int // 0: a plain error, answered 502
		wantRetry  int
	}{
		{"denied", status(http.StatusGone, nodecontrol.ProxyRefusalDenied, 0), http.StatusGone, 0},
		{"transport gone", status(http.StatusNotFound, nodecontrol.ProxyRefusalNotFound, 0), http.StatusNotFound, 0},
		{"another proxy's token", status(http.StatusForbidden, nodecontrol.ProxyRefusalWrongProxy, 0), 0, 0},
		{"token the core calls invalid", status(http.StatusForbidden, nodecontrol.ProxyRefusalInvalidToken, 0), 0, 0},
		{"no keyed node runs the transport", status(http.StatusConflict, nodecontrol.ProxyRefusalNodeUnavailable, 0), 0, 0},
		{"budget", status(http.StatusTooManyRequests, "", 3*time.Second), http.StatusServiceUnavailable, 3},
		{"core unavailable", status(http.StatusServiceUnavailable, "", time.Second), http.StatusServiceUnavailable, 1},
		{"core from before the route", status(http.StatusNotFound, "", 0), http.StatusServiceUnavailable, 1},
		{"route not served", status(http.StatusNotImplemented, "", 0), http.StatusServiceUnavailable, 1},
		{"own key rejected", status(http.StatusUnauthorized, "", 0), http.StatusServiceUnavailable, 1},
		{"core unreachable", errors.New("dial tcp: connection refused"), http.StatusServiceUnavailable, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			core := newPermitCore(t)
			core.err = tc.err
			relay, _ := newTestRelay(core)
			_, err := relay.Prepare(t.Context(), hlsTarget("transport-1"))
			if err == nil {
				t.Fatal("prepared a relay the core refused")
			}
			refusal, isRefusal := errors.AsType[*proxy.RelayError](err)
			if tc.wantStatus == 0 {
				if isRefusal {
					t.Fatalf("error = %v, want a plain error (502)", err)
				}
				return
			}
			if !isRefusal || refusal.Status != tc.wantStatus || refusal.RetryAfter != tc.wantRetry {
				t.Fatalf("error = %v, want status %d with Retry-After %d", err, tc.wantStatus, tc.wantRetry)
			}
			if refusal.Status == http.StatusUnauthorized {
				t.Fatal("a 401 reached the client")
			}
		})
	}

	t.Run("no identity yet", func(t *testing.T) {
		core := newPermitCore(t)
		relay := NewRelay(core, RelayOptions{ProxyID: func() (int, bool) { return 0, false }, OwnKey: func() string { return core.proxyKey }})
		_, err := relay.Prepare(t.Context(), hlsTarget("transport-1"))
		if refusal, ok := errors.AsType[*proxy.RelayError](err); !ok || refusal.Status != http.StatusServiceUnavailable || core.calls.Load() != 0 {
			t.Fatalf("error = %v with %d core calls, want a 503 and no call", err, core.calls.Load())
		}
	})
	t.Run("nothing to show the core", func(t *testing.T) {
		core := newPermitCore(t)
		relay, _ := newTestRelay(core)
		_, err := relay.Prepare(t.Context(), proxy.RelayTarget{TransportID: "transport-1", TokenNode: "http://gpu-a:8080"})
		if _, ok := errors.AsType[*proxy.RelayError](err); err == nil || ok || core.calls.Load() != 0 {
			t.Fatalf("error = %v with %d core calls, want a plain error and no call", err, core.calls.Load())
		}
	})
	t.Run("a credential for another proxy", func(t *testing.T) {
		core := newPermitCore(t)
		relay := NewRelay(core, RelayOptions{
			ProxyID: func() (int, bool) { return relayTestProxyID, true },
			OwnKey:  func() string { return core.nodes["http://gpu-b:8080"].key },
		})
		_, err := relay.Prepare(t.Context(), hlsTarget("transport-1"))
		if _, ok := errors.AsType[*proxy.RelayError](err); err == nil || ok {
			t.Fatalf("error = %v, want a plain error: the wrapped key does not open", err)
		}
	})
}

// A player retrying a relay the core refused must not ask the core on every
// retry: the refusal is answered again for relayRefusalTTL, for the same
// target and client credential. Another token is asked about at once, a
// failure to reach the core is never kept, and once the refusal lapses the
// core is asked again.
func TestRelayKeepsACoreRefusalBriefly(t *testing.T) {
	for _, code := range []int{http.StatusForbidden, http.StatusNotFound, http.StatusConflict, http.StatusGone} {
		t.Run(http.StatusText(code), func(t *testing.T) {
			core := newPermitCore(t)
			core.err = &nodecontrol.StatusError{Path: nodecontrol.PathProxyRelayPermits, Status: code, Reason: nodecontrol.ProxyRefusalNotFound}
			relay, clock := newTestRelay(core)
			target := hlsTarget("transport-1")
			for range 5 {
				if _, err := relay.Prepare(t.Context(), target); err == nil {
					t.Fatal("prepared a refused relay")
				}
			}
			if n := core.calls.Load(); n != 1 {
				t.Fatalf("%d core calls for five retries, want 1", n)
			}
			other := target
			other.StreamToken = "another-token"
			if _, err := relay.Prepare(t.Context(), other); err == nil || core.calls.Load() != 2 {
				t.Fatalf("another token: %v after %d calls, want the core asked", err, core.calls.Load())
			}
			clock.advance(relayRefusalTTL)
			core.set(func(c *permitCore) { c.err = nil })
			if _, err := relay.Prepare(t.Context(), target); err != nil || core.calls.Load() != 3 {
				t.Fatalf("after the refusal lapsed: %v after %d calls", err, core.calls.Load())
			}
		})
	}
	t.Run("core unavailable", func(t *testing.T) {
		core := newPermitCore(t)
		core.err = &nodecontrol.StatusError{Path: nodecontrol.PathProxyRelayPermits, Status: http.StatusServiceUnavailable}
		relay, _ := newTestRelay(core)
		for range 3 {
			_, _ = relay.Prepare(t.Context(), hlsTarget("transport-1"))
		}
		if n := core.calls.Load(); n != 3 {
			t.Fatalf("%d core calls, want every request to ask while the core is unavailable", n)
		}
	})
}
