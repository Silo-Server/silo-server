package nodepool

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

// A start reserved while a health check is on its way back is not in that
// check's report when the node answered first. The check counts from when it
// was asked, so the reservation keeps counting against the node until a
// later report can include it (#5447).
func TestReservationMadeDuringAHealthCheckKeepsCounting(t *testing.T) {
	body, err := json.Marshal(healthResponse{Status: "ok", ActiveJobs: 0, NodeControlVersion: NodeControlVersion})
	if err != nil {
		t.Fatal(err)
	}
	asked, answer := make(chan struct{}), make(chan struct{})
	var once sync.Once
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		once.Do(func() { close(asked) })
		select {
		case <-answer:
		case <-r.Context().Done(): // the test failed early; let Close return
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
	}))
	t.Cleanup(node.Close)

	pool := newKeyedTranscodePool()
	pool.SetNodes([]*Node{{ID: 1, Name: "gpu", Type: NodeTypeTranscode, URL: node.URL, Enabled: true, Healthy: true}})
	planner := NewPlanner(NewProxyPool(), pool)
	checker := NewHealthChecker(NewProxyPool(), pool, nil)

	checked := make(chan struct{})
	go func() {
		defer close(checked)
		checker.checkAll(context.Background())
	}()
	<-asked
	// The node has answered the check, but the answer hasn't arrived.
	if route := planner.PlanRoute(RouteRequest{SessionID: "s1", NeedsTranscode: true, JobKind: JobKindVideoTranscode}); route.TranscodeNode == nil {
		t.Fatal("no transcode node reserved")
	}
	close(answer)
	<-checked

	n := pool.Nodes()[0]
	if n.LastHealthCheck == nil || n.ActiveJobs != 0 {
		t.Fatalf("health not applied: %+v", n)
	}
	planner.mu.Lock()
	jobs := planner.effectiveJobs(n, planner.now())
	planner.mu.Unlock()
	if jobs != 1 {
		t.Fatalf("node load after a report without the start = %d jobs, want the reservation's 1", jobs)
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
