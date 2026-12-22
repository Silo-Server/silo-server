package nodepool

import (
	"context"
	"sync/atomic"
	"testing"
	"time"
)

// storedNode is a stream_nodes row as another API server's check left it.
func storedNode(kind, url string, healthy bool, checkedAt time.Time) []*Node {
	return []*Node{{ID: 1, Type: kind, URL: url, Enabled: true, Healthy: healthy, LastHealthCheck: &checkedAt}}
}

// Every API server stores its verdict in the same row and rebuilds its pools
// from it. A server that cannot reach a node must not take it from the servers
// that can, and must not take it back from them; a node that really died has to
// leave without waiting for each server's next sweep.
func TestPoolReloadKeepsThisServersOwnHealthVerdict(t *testing.T) {
	const answer = `{"status":"draining","active_jobs":3,"node_control_version":1,"node_key_auth":true}`
	type pool interface {
		SetNodes(nodes []*Node)
		Nodes() []*Node
	}
	for _, kind := range []string{NodeTypeProxy, NodeTypeTranscode} {
		t.Run(kind, func(t *testing.T) {
			var body atomic.Value
			var requests atomic.Int32
			body.Store(answer)
			url := newStatsHealthNodeFunc(t, func() string {
				requests.Add(1)
				return body.Load().(string)
			})
			proxies, transcodes := NewProxyPool(), newKeyedTranscodePool()
			checker := NewHealthChecker(proxies, transcodes, nil)
			checker.watchStoredVerdicts(context.Background())
			nodes := pool(transcodes)
			if kind == NodeTypeProxy {
				nodes = proxies
			}
			start := time.Now()

			// Not checked here yet: the stored verdict counts.
			nodes.SetNodes(storedNode(kind, url, true, start))
			if !nodes.Nodes()[0].Healthy {
				t.Fatal("a node this server has not checked lost its stored verdict")
			}
			checker.checkAll(context.Background())

			// Another server fails to reach the node: it stays, with its load and
			// drain state, and one check confirms it however often the row is read.
			failedAt := start.Add(time.Minute)
			for range 2 {
				nodes.SetNodes(storedNode(kind, url, false, failedAt))
				if n := nodes.Nodes()[0]; !n.Healthy || n.ActiveJobs != 3 || n.DrainState != DrainStateDraining || n.AdvertisedCapabilitiesHash == nil {
					t.Fatalf("after another server's failed check: healthy=%v jobs=%d drain=%q capability hash=%v", n.Healthy, n.ActiveJobs, n.DrainState, n.AdvertisedCapabilitiesHash)
				} else if n.LastHealthCheck.Equal(failedAt) {
					t.Fatal("the kept load took the failed check's time, which would drop newer reservations")
				}
				checker.rechecks.Wait()
			}
			if got := requests.Load(); got != 2 {
				t.Fatalf("health requests = %d, want the sweep's and one recheck", got)
			}

			// The node dies and another server notices first.
			body.Store("")
			nodes.SetNodes(storedNode(kind, url, false, failedAt.Add(time.Minute)))
			checker.rechecks.Wait()
			if nodes.Nodes()[0].Healthy {
				t.Fatal("a dead node another server reported stayed in placement")
			}

			// Another server reaches it and this one still cannot. That failure
			// stays here: published, it would contradict the other server again.
			reachedAt := failedAt.Add(2 * time.Minute)
			nodes.SetNodes(storedNode(kind, url, true, reachedAt))
			checker.rechecks.Wait()
			if n := nodes.Nodes()[0]; n.Healthy {
				t.Fatal("this server took back a node it cannot reach")
			} else if !n.LastHealthCheck.Equal(reachedAt) {
				t.Fatal("this server published another failure of a node the other server reaches")
			}

			// It answers here too by the time another server stores a new result.
			body.Store(answer)
			nodes.SetNodes(storedNode(kind, url, true, failedAt.Add(3*time.Minute)))
			checker.rechecks.Wait()
			if !nodes.Nodes()[0].Healthy {
				t.Fatal("a node that answers this server again stayed out")
			}

			// A verdict belongs to the address it was reached at.
			nodes.SetNodes(storedNode(kind, "http://replacement", false, failedAt.Add(4*time.Minute)))
			if nodes.Nodes()[0].Healthy {
				t.Fatal("the replacement node inherited the previous node's verdict")
			}
		})
	}
}

// A server that cannot reach a node waits out each check, while every server
// that can stores a new result. Rechecks that queued up behind the node's check
// lock would hold back this server's sweep, which waits for every node.
func TestContestedRechecksOfOneNodeDoNotQueueUp(t *testing.T) {
	var requests atomic.Int32
	url := newStatsHealthNodeFunc(t, func() string {
		requests.Add(1)
		return ""
	})
	transcodes := newKeyedTranscodePool()
	checker := NewHealthChecker(NewProxyPool(), transcodes, nil)
	checker.watchStoredVerdicts(context.Background())
	start := time.Now()
	transcodes.SetNodes(storedNode(NodeTypeTranscode, url, true, start))
	checker.checkAll(context.Background())
	requests.Store(0)

	// Another check of the node is still running while five results arrive.
	unlock := checker.lockNodeCheck(1)
	for i := range 5 {
		transcodes.SetNodes(storedNode(NodeTypeTranscode, url, true, start.Add(time.Duration(i+1)*time.Second)))
	}
	unlock()
	checker.rechecks.Wait()
	if got := requests.Load(); got != 1 {
		t.Fatalf("health requests = %d, want one recheck for all the results stored while it waited", got)
	}

	// The next result still gets a recheck of its own.
	transcodes.SetNodes(storedNode(NodeTypeTranscode, url, true, start.Add(time.Minute)))
	checker.rechecks.Wait()
	if got := requests.Load(); got != 2 {
		t.Fatalf("health requests = %d, want a recheck for the result stored after it", got)
	}
}
