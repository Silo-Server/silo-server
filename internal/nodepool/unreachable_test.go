package nodepool

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// closedNodeURL returns the address of a port that was listening a moment ago
// and no longer is, so connecting to it is refused.
func closedNodeURL(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	address := listener.Addr().String()
	_ = listener.Close()
	return "http://" + address
}

func refusedConnectError(t *testing.T) error {
	t.Helper()
	resp, err := http.Get(closedNodeURL(t) + "/api/v1/health")
	if err == nil {
		_ = resp.Body.Close()
		t.Fatal("request to a closed port succeeded")
	}
	return err
}

func TestIsConnectFailure(t *testing.T) {
	timeout := &net.OpError{Op: dialOp, Net: "tcp", Err: os.ErrDeadlineExceeded}
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{name: "refused", err: refusedConnectError(t), want: true},
		{name: "dial timeout", err: &url.Error{Op: "Post", URL: "http://node", Err: timeout}, want: true},
		{name: "no route", err: &net.OpError{Op: dialOp, Net: "tcp", Err: os.NewSyscallError("connect", syscall.EHOSTUNREACH)}, want: true},
		{name: "name does not resolve", err: &net.OpError{Op: dialOp, Net: "tcp", Err: &net.DNSError{Err: "no such host", Name: "node", IsNotFound: true}}, want: true},
		{name: "nil", err: nil, want: false},
		{name: "caller gave up", err: &url.Error{Op: "Get", URL: "http://node", Err: &net.OpError{Op: dialOp, Net: "tcp", Err: context.Canceled}}, want: false},
		{name: "local descriptors exhausted", err: &net.OpError{Op: dialOp, Net: "tcp", Err: os.NewSyscallError("socket", syscall.EMFILE)}, want: false},
		{name: "local ports exhausted", err: &net.OpError{Op: dialOp, Net: "tcp", Err: os.NewSyscallError("connect", syscall.EADDRNOTAVAIL)}, want: false},
		{name: "reset after connecting", err: &net.OpError{Op: "read", Net: "tcp", Err: syscall.ECONNRESET}, want: false},
		{name: "node stopped acknowledging", err: &url.Error{Op: "Post", URL: "http://node", Err: &net.OpError{Op: "read", Net: "tcp", Err: os.NewSyscallError("read", syscall.ETIMEDOUT)}}, want: true},
		{name: "caller deadline after connecting", err: &net.OpError{Op: "read", Net: "tcp", Err: os.ErrDeadlineExceeded}, want: false},
		{name: "plain error", err: errors.New("node returned 503"), want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := IsConnectFailure(tt.err); got != tt.want {
				t.Fatalf("IsConnectFailure(%v) = %v, want %v", tt.err, got, tt.want)
			}
		})
	}
}

func TestPlannerSkipsTranscodeNodeMarkedUnreachable(t *testing.T) {
	dead := &Node{ID: 1, URL: "http://dead:8080", Type: NodeTypeTranscode, Enabled: true, Healthy: true}
	live := &Node{ID: 2, URL: "http://live:8080", Type: NodeTypeTranscode, Enabled: true, Healthy: true, ActiveJobs: 3}
	transcodes := newKeyedTranscodePool()
	transcodes.SetNodes([]*Node{dead, live})
	planner := NewPlanner(NewProxyPool(), transcodes)

	if got := planner.PlanSession("before", "", true, 0).TranscodeNode; got == nil || got.URL != dead.URL {
		t.Fatalf("before the mark the least-loaded node should win, got %+v", got)
	}
	if !ReportConnectFailure(planner, dead.URL+"/", refusedConnectError(t)) {
		t.Fatal("a refused connect did not mark a healthy node")
	}
	if planner.TranscodeNodeHealthy(dead.URL) {
		t.Fatal("marked node still reported healthy")
	}
	if got := planner.PlanSession("after", "", true, 0).TranscodeNode; got == nil || got.URL != live.URL {
		t.Fatalf("planner chose %+v, want the live node", got)
	}
	if ReportConnectFailure(planner, live.URL, errors.New("node returned 503")) {
		t.Fatal("an HTTP-level failure marked a node")
	}
	unresolved := &net.OpError{Op: dialOp, Net: "tcp", Err: &net.DNSError{Err: "i/o timeout", Name: "live", IsTimeout: true}}
	if ReportConnectFailure(planner, live.URL, unresolved) || !planner.TranscodeNodeHealthy(live.URL) {
		t.Fatal("a failed name lookup marked a node")
	}
}

// flakyHealthNode answers /health with 503 until it has refused failures
// requests, then with 200.
func flakyHealthNode(t *testing.T, failures int32) (string, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/health" {
			http.NotFound(w, r)
			return
		}
		if calls.Add(1) <= failures {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_ = json.NewEncoder(w).Encode(healthResponse{Status: "ok", ActiveJobs: 1, NodeControlVersion: NodeControlVersion})
	}))
	t.Cleanup(server.Close)
	return server.URL, &calls
}

type unreachableFixture struct {
	checker    *HealthChecker
	planner    *Planner
	pool       *TranscodePool
	broadcasts atomic.Int32
	announced  atomic.Value // last broadcast payload
}

func newUnreachableFixture(t *testing.T, nodeURL string) *unreachableFixture {
	t.Helper()
	pool := newKeyedTranscodePool()
	pool.SetNodes([]*Node{{ID: 7, Name: "worker", URL: nodeURL, Type: NodeTypeTranscode, Enabled: true, Healthy: true}})
	f := &unreachableFixture{pool: pool, planner: NewPlanner(NewProxyPool(), pool)}
	f.checker = NewHealthChecker(NewProxyPool(), pool, nil)
	f.checker.recheckInterval = 10 * time.Millisecond
	f.checker.SetUnreachableBroadcast(func(payload string) {
		f.broadcasts.Add(1)
		f.announced.Store(payload)
	})
	f.planner.SetUnreachableHandler(f.checker.ReportUnreachable)
	return f
}

func TestUnreachableNodeStaysOutUntilAHealthCheckSucceeds(t *testing.T) {
	nodeURL, calls := flakyHealthNode(t, unreachableRecheckAttempts)
	f := newUnreachableFixture(t, nodeURL)

	f.planner.MarkTranscodeNodeUnreachable(nodeURL)
	// A second report while the node is still out must not start another
	// recheck or announce it again.
	if f.planner.MarkTranscodeNodeUnreachable(nodeURL) {
		t.Fatal("an already unhealthy node was marked again")
	}
	f.checker.rechecks.Wait()

	if f.planner.TranscodeNodeHealthy(nodeURL) {
		t.Fatal("node came back without answering a health check")
	}
	if got := calls.Load(); got != unreachableRecheckAttempts {
		t.Fatalf("recheck sent %d health requests, want %d", got, unreachableRecheckAttempts)
	}
	if got := f.broadcasts.Load(); got != 1 {
		t.Fatalf("broadcast %d times, want 1", got)
	}

	f.checker.checkAll(context.Background())
	if !f.planner.TranscodeNodeHealthy(nodeURL) {
		t.Fatal("the next sweep did not restore a node that answered it")
	}
}

// The node configuration reconciliation replaces the pool with database rows
// every few seconds, and those carry the last sweep's verdict.
func TestUnreachableMarkSurvivesPoolReload(t *testing.T) {
	row := func() []*Node {
		return []*Node{{ID: 3, URL: "http://node:8080/", Type: NodeTypeTranscode, Enabled: true, Healthy: true}}
	}
	pool := newKeyedTranscodePool()
	pool.SetNodes(row())
	planner := NewPlanner(NewProxyPool(), pool)

	if !pool.MarkUnreachable("http://node:8080") {
		t.Fatal("mark did not flip a healthy node")
	}
	pool.SetNodes(row())
	if planner.TranscodeNodeHealthy("http://node:8080") {
		t.Fatal("a pool reload from stale rows undid the mark")
	}

	pool.ApplyHealthReport(3, "http://node:8080", HealthReport{Healthy: true}, time.Now())
	pool.SetNodes(row())
	if !planner.TranscodeNodeHealthy("http://node:8080") {
		t.Fatal("a successful health check did not clear the mark")
	}

	pool.MarkUnreachable("http://node:8080")
	pool.SetNodes(nil)
	pool.SetNodes(row())
	if !planner.TranscodeNodeHealthy("http://node:8080") {
		t.Fatal("the mark outlived the node leaving the pool")
	}
}

// A connection failure is newer evidence than a health request already in
// flight. That older answer must not put the failed node back into placement.
func TestHealthAskedBeforeUnreachableMarkDoesNotRestoreNode(t *testing.T) {
	body, err := json.Marshal(healthResponse{Status: "ok", NodeControlVersion: NodeControlVersion})
	if err != nil {
		t.Fatal(err)
	}
	asked, answer := make(chan struct{}), make(chan struct{})
	var once sync.Once
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		once.Do(func() {
			close(asked)
			select {
			case <-answer:
			case <-r.Context().Done():
				return
			}
		})
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
	}))
	t.Cleanup(node.Close)

	pool := newKeyedTranscodePool()
	pool.SetNodes([]*Node{{ID: 1, Name: "gpu", Type: NodeTypeTranscode, URL: node.URL, Enabled: true, Healthy: true}})
	checker := NewHealthChecker(NewProxyPool(), pool, nil)

	checked := make(chan struct{})
	go func() {
		defer close(checked)
		checker.checkAll(context.Background())
	}()
	<-asked
	if !pool.MarkUnreachable(node.URL) {
		t.Fatal("connection failure did not mark the node unreachable")
	}
	close(answer)
	<-checked

	if got := pool.FindByURL(node.URL); got == nil || got.Healthy {
		t.Fatalf("health result asked before the failure restored the node: %+v", got)
	}

	checker.checkAll(context.Background())
	if got := pool.FindByURL(node.URL); got == nil || !got.Healthy {
		t.Fatalf("health result asked after the failure did not restore the node: %+v", got)
	}
}

// A rejected health answer must also stay rejected in this server's remembered
// verdict, so a healthy stored row still asks the server to check for recovery.
func TestRejectedHealthAnswerDoesNotBecomeOwnHealthVerdict(t *testing.T) {
	nodeURL := newStatsHealthNodeFunc(t, func() string {
		return `{"status":"ok","node_control_version":1,"node_key_auth":true}`
	})
	pool := newKeyedTranscodePool()
	checker := NewHealthChecker(NewProxyPool(), pool, nil)
	askedAt := time.Now()
	pool.SetNodes(storedNode(NodeTypeTranscode, nodeURL, true, askedAt))
	checker.checkAll(context.Background())

	if !pool.MarkUnreachable(nodeURL) {
		t.Fatal("connection failure did not mark the node unreachable")
	}
	pool.SetNodes(storedNode(NodeTypeTranscode, nodeURL, true, askedAt))
	if pool.Acquire() != nil {
		t.Fatal("a previously remembered healthy verdict bypassed the newer mark")
	}

	pool.ApplyHealthReport(1, nodeURL, HealthReport{Healthy: true}, askedAt)
	if pool.Acquire() != nil {
		t.Fatal("a stale health answer bypassed the newer mark")
	}

	checker.watchStoredVerdicts(context.Background())
	pool.SetNodes(storedNode(NodeTypeTranscode, nodeURL, true, time.Now()))
	checker.rechecks.Wait()
	if pool.Acquire() == nil {
		t.Fatal("a healthy stored row did not prompt a fresh local check and recovery")
	}
}

// Two rows may name the same endpoint. Recovering one row must not discard the
// timestamp that still fences an older in-flight result for the other row.
func TestFreshHealthForDuplicateURLDoesNotUnfenceOtherNode(t *testing.T) {
	const nodeURL = "http://transcode"
	pool := newKeyedTranscodePool()
	pool.SetNodes([]*Node{
		{ID: 1, Name: "gpu-a", Type: NodeTypeTranscode, URL: nodeURL, Enabled: true, Healthy: true},
		{ID: 2, Name: "gpu-b", Type: NodeTypeTranscode, URL: nodeURL + "/", Enabled: true, Healthy: true},
	})

	staleAt := time.Now().Add(-time.Minute)
	if !pool.MarkUnreachable(nodeURL) {
		t.Fatal("connection failure did not mark the duplicate nodes unreachable")
	}
	freshAt := time.Now().Add(time.Minute)
	pool.ApplyHealthReport(1, nodeURL, HealthReport{Healthy: true}, freshAt)
	pool.ApplyHealthReport(2, nodeURL, HealthReport{Healthy: true}, staleAt)

	nodes := pool.Nodes()
	if !nodes[0].Healthy {
		t.Fatalf("fresh health did not restore the first node: %+v", nodes[0])
	}
	if nodes[1].Healthy {
		t.Fatalf("fresh health for the first node unfenced a stale result for the second: %+v", nodes[1])
	}

	pool.ApplyHealthReport(2, nodeURL, HealthReport{Healthy: true}, freshAt)
	if got := pool.Nodes()[1]; !got.Healthy {
		t.Fatalf("fresh health did not restore the second node: %+v", got)
	}
}

func TestHealthyRecheckRejectedByANewerMarkIsRetried(t *testing.T) {
	asked, answer := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			close(asked)
			select {
			case <-answer:
			case <-r.Context().Done():
				return
			}
		}
		_ = json.NewEncoder(w).Encode(healthResponse{Status: "ok", NodeControlVersion: NodeControlVersion})
	}))
	t.Cleanup(server.Close)
	f := newUnreachableFixture(t, server.URL)

	if !f.planner.MarkTranscodeNodeUnreachable(server.URL) {
		t.Fatal("first mark did not flip the healthy node")
	}
	<-asked
	if f.pool.MarkUnreachable(server.URL) {
		t.Fatal("second mark reported an already unhealthy node as newly marked")
	}
	close(answer)
	f.checker.rechecks.Wait()

	if !f.planner.TranscodeNodeHealthy(server.URL) {
		t.Fatal("node stayed out after a newer recheck answered")
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("health requests = %d, want the rejected check and one newer recheck", got)
	}
}

func TestUnreachableRecheckRestoresPendingSiblingAfterFirstRecovers(t *testing.T) {
	nodeURL, calls := flakyHealthNode(t, 0)
	f := newUnreachableFixture(t, nodeURL)
	f.pool.SetNodes([]*Node{
		{ID: 1, URL: nodeURL, Type: NodeTypeTranscode, Enabled: true, Healthy: true},
		{ID: 2, URL: nodeURL + "/", Type: NodeTypeTranscode, Enabled: true, Healthy: true},
	})
	if !f.pool.MarkUnreachable(nodeURL) {
		t.Fatal("mark did not remove the nodes from selection")
	}

	// The first identity recovered through another check before the queued
	// endpoint recheck could start. The second still needs fresh evidence.
	f.pool.ApplyHealthReport(1, nodeURL, HealthReport{Healthy: true}, time.Now())
	if nodes := f.pool.Nodes(); !nodes[0].Healthy || nodes[1].Healthy {
		t.Fatal("expected only the first identity to have recovered")
	}

	f.checker.recheckUnreachable(context.Background(), nodeURL)
	f.checker.rechecks.Wait()
	if nodes := f.pool.Nodes(); !nodes[1].Healthy {
		t.Fatal("pending sibling did not recover from its recheck")
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("health requests = %d, want one for the pending identity", got)
	}
}

func TestUnreachableSiblingRecheckRejectedByANewerMarkIsRetried(t *testing.T) {
	asked, answer := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 2 {
			close(asked)
			select {
			case <-answer:
			case <-r.Context().Done():
				return
			}
		}
		_ = json.NewEncoder(w).Encode(healthResponse{Status: "ok", NodeControlVersion: NodeControlVersion})
	}))
	t.Cleanup(server.Close)
	f := newUnreachableFixture(t, server.URL)
	sibling := func() *Node {
		return &Node{ID: 2, URL: server.URL + "/", Type: NodeTypeTranscode, Enabled: true, Healthy: true}
	}
	f.pool.SetNodes([]*Node{
		{ID: 1, URL: server.URL, Type: NodeTypeTranscode, Enabled: true, Healthy: true},
		sibling(),
	})
	if !f.planner.MarkTranscodeNodeUnreachable(server.URL) {
		t.Fatal("first mark did not remove the nodes from selection")
	}
	<-asked

	// The lead has recovered and the sibling's check is in flight. Removing
	// the lead leaves only an unhealthy row, so the newer mark starts no
	// recheck of its own.
	f.pool.SetNodes([]*Node{sibling()})
	if f.planner.MarkTranscodeNodeUnreachable(server.URL) {
		t.Fatal("second mark reported an already unhealthy node as newly marked")
	}
	close(answer)
	f.checker.rechecks.Wait()

	if !f.planner.TranscodeNodeHealthy(server.URL) {
		t.Fatal("sibling stayed out after a newer recheck could answer")
	}
	if got := calls.Load(); got != 3 {
		t.Fatalf("health requests = %d, want the lead, rejected sibling, and newer recheck", got)
	}
}

func TestNodeAddedAtUnreachableEndpointInheritsMark(t *testing.T) {
	const nodeURL = "http://node:8080"
	pool := newKeyedTranscodePool()
	pool.SetNodes([]*Node{{ID: 1, URL: nodeURL, Type: NodeTypeTranscode, Enabled: true, Healthy: true}})
	if !pool.MarkUnreachable(nodeURL) {
		t.Fatal("mark did not flip the healthy node")
	}

	pool.SetNodes([]*Node{
		{ID: 1, URL: nodeURL, Type: NodeTypeTranscode, Enabled: true, Healthy: true},
		{ID: 2, URL: nodeURL + "/", Type: NodeTypeTranscode, Enabled: true, Healthy: true},
	})
	for _, n := range pool.Nodes() {
		if n.Healthy {
			t.Fatalf("node %d at the marked endpoint became healthy before a fresh check", n.ID)
		}
	}
}
