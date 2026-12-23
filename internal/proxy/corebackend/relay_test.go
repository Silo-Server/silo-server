package corebackend

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/nodeauth"
	"github.com/Silo-Server/silo-server/internal/nodecontrol"
	"github.com/Silo-Server/silo-server/internal/nodepool"
	"github.com/Silo-Server/silo-server/internal/proxy"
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
