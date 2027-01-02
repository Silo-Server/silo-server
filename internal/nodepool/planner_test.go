package nodepool

import (
	"testing"
	"time"
)

func strPtr(s string) *string { return &s }
func intPtr(i int) *int       { return &i }

type plannerFixture struct {
	planner    *Planner
	proxies    *ProxyPool
	transcodes *TranscodePool
	now        time.Time
}

func newFixture(proxies, transcodes []*Node) *plannerFixture {
	pp := NewProxyPool()
	pp.SetNodes(proxies)
	tp := newKeyedTranscodePool()
	tp.SetNodes(transcodes)
	f := &plannerFixture{
		planner:    NewPlanner(pp, tp),
		proxies:    pp,
		transcodes: tp,
		now:        time.Date(2026, 6, 10, 12, 0, 0, 0, time.UTC),
	}
	f.planner.now = func() time.Time { return f.now }
	return f
}

func proxyNode(id int, url string, group *string) *Node {
	return &Node{ID: id, Name: url, Type: NodeTypeProxy, URL: url, Enabled: true, Healthy: true, Group: group}
}

func transcodeNode(id int, url string, group *string, activeJobs int) *Node {
	return &Node{ID: id, Name: url, Type: NodeTypeTranscode, URL: url, Enabled: true, Healthy: true, Group: group, ActiveJobs: activeJobs}
}

func TestBandwidthReservationsCountDuringBridge(t *testing.T) {
	capped := proxyNode(1, "http://proxy-1", nil)
	capped.MaxBandwidthKbps = intPtr(10_000)
	f := newFixture([]*Node{capped}, []*Node{})

	// Two 4 Mbps admissions fit; the third would exceed the 10 Mbps cap
	// because the first two are still bridged as reservations.
	if f.planner.PlanSession("s1", "", false, 4_000).ProxyNode == nil {
		t.Fatal("first stream should be admitted")
	}
	if f.planner.PlanSession("s2", "", false, 4_000).ProxyNode == nil {
		t.Fatal("second stream should be admitted")
	}
	if got := f.planner.PlanSession("s3", "", false, 4_000).ProxyNode; got != nil {
		t.Fatalf("third stream should be rejected, got %+v", got)
	}

	// Unlike job reservations, bandwidth bridges ignore health freshness —
	// a report right after admission would not reflect the streams yet.
	newer := f.now.Add(5 * time.Second)
	f.proxies.ApplyHealth(1, f.proxies.Nodes()[0].URL, true, 0, 0, "", nil, nil, newer)
	f.now = f.now.Add(10 * time.Second)
	if got := f.planner.PlanSession("s4", "", false, 4_000).ProxyNode; got != nil {
		t.Fatalf("stream should still be rejected during bridge window, got %+v", got)
	}

	// After the bridge window the measured egress is authoritative. The
	// meter now reports 8 Mbps, so one more 4 Mbps stream still won't fit,
	// but a 2 Mbps one will.
	f.now = f.now.Add(bandwidthBridgeAge)
	f.proxies.ApplyHealth(1, f.proxies.Nodes()[0].URL, true, 0, 8_000, "", nil, nil, f.now)
	if got := f.planner.PlanSession("s5", "", false, 4_000).ProxyNode; got != nil {
		t.Fatalf("4 Mbps stream should not fit at 8/10 Mbps, got %+v", got)
	}
	if f.planner.PlanSession("s6", "", false, 2_000).ProxyNode == nil {
		t.Fatal("2 Mbps stream should fit at 8/10 Mbps")
	}
}

func TestReserveTranscodeWorkOverlappingAttemptsReleaseOnlyTheirOwnReservation(t *testing.T) {
	capTwo := 2
	transcodes := newKeyedTranscodePool()
	transcodes.SetNodes([]*Node{{URL: "http://transcode-a", Enabled: true, Healthy: true, MaxJobs: &capTwo}})
	planner := NewPlanner(NewProxyPool(), transcodes)

	first, releaseFirst := planner.ReserveTranscodeWork("same-artifact", JobKindVideoTranscode)
	second, releaseSecond := planner.ReserveTranscodeWork("same-artifact", JobKindVideoTranscode)
	if first == nil || second == nil {
		t.Fatalf("overlapping reservations = first %+v second %+v", first, second)
	}
	if third, _ := planner.ReserveTranscodeWork("third-attempt", JobKindVideoTranscode); third != nil {
		t.Fatalf("third reservation = %+v, want full node", third)
	}

	releaseFirst()
	third, releaseThird := planner.ReserveTranscodeWork("third-attempt", JobKindVideoTranscode)
	if third == nil {
		t.Fatal("first release did not free its own reservation")
	}
	if fourth, _ := planner.ReserveTranscodeWork("fourth-attempt", JobKindVideoTranscode); fourth != nil {
		t.Fatalf("second overlapping reservation was lost: fourth = %+v", fourth)
	}

	releaseSecond()
	releaseThird()
}

// A node the caller found unreachable counts as unhealthy for the request: it
// is not selected and it degrades its group, so a group whose only proxy died
// moves the route to another group instead of crossing LANs.
func TestPlanRouteUnreachableNodeDegradesItsGroup(t *testing.T) {
	deadProxyA := map[string]struct{}{"http://proxy-a": {}}
	f := newFixture(
		[]*Node{proxyNode(1, "http://proxy-a", strPtr("rack-a")), proxyNode(2, "http://proxy-b", strPtr("rack-b"))},
		[]*Node{
			transcodeNode(3, "http://tc-a", strPtr("rack-a"), 0),
			transcodeNode(4, "http://tc-b", strPtr("rack-b"), 0),
		},
	)
	plan := f.planner.PlanRoute(RouteRequest{
		SessionID: "s1", CurrentTranscodeURL: "http://tc-a",
		NeedsTranscode: true, NeedsProxy: true, Unreachable: deadProxyA,
	})
	if plan.TranscodeNode == nil || plan.TranscodeNode.URL != "http://tc-b" ||
		plan.ProxyNode == nil || plan.ProxyNode.URL != "http://proxy-b" {
		t.Fatalf("plan = %+v / %+v, want rack-b's tc-b and proxy-b", plan.TranscodeNode, plan.ProxyNode)
	}

	// With only rack-a and an ungrouped proxy, tc-a is never paired with the
	// ungrouped proxy while its own group's proxy is down.
	g := newFixture(
		[]*Node{proxyNode(1, "http://proxy-a", strPtr("rack-a")), proxyNode(2, "http://proxy-1", nil)},
		[]*Node{transcodeNode(3, "http://tc-a", strPtr("rack-a"), 0)},
	)
	plan = g.planner.PlanRoute(RouteRequest{
		SessionID: "s2", CurrentTranscodeURL: "http://tc-a",
		NeedsTranscode: true, NeedsProxy: true, Unreachable: deadProxyA,
	})
	if plan.TranscodeNode != nil || plan.ProxyNode != nil {
		t.Fatalf("plan = %+v / %+v, want no proxy route for rack-a without its proxy", plan.TranscodeNode, plan.ProxyNode)
	}

	// An unreachable transcode node degrades its group on the API-egress route too.
	h := newFixture(nil, []*Node{
		transcodeNode(3, "http://tc-a1", strPtr("rack-a"), 0),
		transcodeNode(4, "http://tc-a2", strPtr("rack-a"), 0),
		transcodeNode(5, "http://tc-1", nil, 3),
	})
	plan = h.planner.PlanRoute(RouteRequest{
		SessionID: "s3", CurrentTranscodeURL: "http://tc-a1",
		NeedsTranscode: true, Unreachable: map[string]struct{}{"http://tc-a1": {}},
	})
	if plan.TranscodeNode == nil || plan.TranscodeNode.URL != "http://tc-1" {
		t.Fatalf("plan = %+v, want ungrouped tc-1 while rack-a is degraded", plan.TranscodeNode)
	}
}

// newKeyedTranscodePool is a transcode pool in which every node has a key, so
// a fixture need not issue one before the node can take work.
func newKeyedTranscodePool() *TranscodePool {
	pool := NewTranscodePool()
	pool.SetKeyCheck(func(int) bool { return true })
	return pool
}

// A transcode node nothing can sign for stays pooled and listed but takes no
// work: not a session, not background work, and not a move off a dead node,
// even as the least loaded node. Without a key check the pool falls back to
// the row's KeyIssued.
func TestPlannerSkipsTranscodeNodesWithoutAKey(t *testing.T) {
	keyless := transcodeNode(1, "http://keyless", nil, 0)
	keyed := transcodeNode(2, "http://keyed", nil, 3)
	f := newFixture(nil, []*Node{keyless, keyed})
	f.transcodes.SetKeyCheck(func(id int) bool { return id == keyed.ID })

	if plan := f.planner.PlanRoute(RouteRequest{SessionID: "s1", NeedsTranscode: true}); plan.TranscodeNode == nil || plan.TranscodeNode.ID != keyed.ID {
		t.Fatalf("PlanRoute picked %+v, want the keyed node", plan.TranscodeNode)
	}
	// A move off the keyed node, reported unreachable, has nowhere to go.
	if plan := f.planner.PlanRoute(RouteRequest{SessionID: "s2", NeedsTranscode: true, Unreachable: map[string]struct{}{keyed.URL: {}}}); plan.TranscodeNode != nil {
		t.Fatalf("a move off the keyed node landed on %s", plan.TranscodeNode.URL)
	}
	if node, release := f.planner.ReserveTranscodeWork("job", JobKindVideoTranscode); node == nil || node.ID != keyed.ID {
		t.Fatalf("ReserveTranscodeWork = %+v, want the keyed node", node)
	} else {
		release()
	}
	if f.planner.TranscodeNodeHealthy(keyless.URL) {
		t.Fatal("a keyless node reports as serving")
	}
	if got := f.planner.TranscodeNodeURLsForNewWork(); len(got) != 1 || got[0] != keyed.URL {
		t.Fatalf("TranscodeNodeURLsForNewWork = %v, want only the keyed node", got)
	}
	if got := f.transcodes.Acquire(); got == nil || got.ID != keyed.ID {
		t.Fatalf("Acquire = %+v, want the keyed node", got)
	}
	if len(f.transcodes.Nodes()) != 2 {
		t.Fatal("the keyless node left the pool")
	}

	unchecked := NewTranscodePool()
	unchecked.SetNodes([]*Node{transcodeNode(3, "http://unissued", nil, 0)})
	if unchecked.Acquire() != nil {
		t.Fatal("a pool without a key check placed work on a node with no issued key")
	}
}

// A node that refused new work at its own job cap takes none from this
// process until a health check newer than the refusal, or the hold's end,
// even while the row's cap says it has room.
func TestNodeAtCapacityIsHeldUntilItsNextHealthCheck(t *testing.T) {
	transcodes := newKeyedTranscodePool()
	transcodes.SetNodes([]*Node{{ID: 1, URL: "http://transcode-a", Enabled: true, Healthy: true}})
	planner := NewPlanner(NewProxyPool(), transcodes)
	now := time.Unix(1_000, 0)
	planner.now = func() time.Time { return now }

	ReportAtCapacity(planner, "http://transcode-a/")
	if planner.TranscodeWorkAvailableWith(nil) {
		t.Fatal("a node that refused at its cap still takes work")
	}
	transcodes.ApplyHealth(1, "http://transcode-a", true, 1, 0, "", nil, nil, now.Add(time.Second))
	if !planner.TranscodeWorkAvailableWith(nil) {
		t.Fatal("a health check after the refusal did not lift the hold")
	}
	// A refusal newer than the last health check holds the node again, and
	// then only time lifts it.
	now = now.Add(2 * time.Second)
	ReportAtCapacity(planner, "http://transcode-a")
	if planner.TranscodeWorkAvailableWith(nil) {
		t.Fatal("a refusal after the last health check did not hold the node")
	}
	now = now.Add(atCapacityHold)
	if !planner.TranscodeWorkAvailableWith(nil) {
		t.Fatal("the hold outlasted atCapacityHold")
	}
}

// A running transcode that changes proxy before the worker has reported it
// must keep the worker's only slot, whether or not a proxy is found.
func TestPlanRouteForRunningTranscodeKeepsItsSlot(t *testing.T) {
	worker, proxy := transcodeNode(1, "http://worker", nil, 0), proxyNode(2, "http://proxy", nil)
	worker.MaxJobs, proxy.MaxJobs = new(1), new(1)
	f := newFixture([]*Node{proxy}, []*Node{worker})
	start := RouteRequest{SessionID: "stream", NeedsTranscode: true}
	if f.planner.PlanRoute(start).TranscodeNode == nil {
		t.Fatal("the worker refused its first stream")
	}
	for _, usable := range []bool{false, true} {
		egress := RouteRequest{SessionID: "stream", RunningTranscodeURL: worker.URL, NeedsProxy: true,
			ProxyEligible: func(*Node) bool { return usable }}
		if got := f.planner.PlanRoute(egress).ProxyNode != nil; got != usable {
			t.Fatalf("proxy selected = %t, want %t", got, usable)
		}
		if f.planner.PlanRoute(RouteRequest{SessionID: "other", NeedsTranscode: true}).TranscodeNode != nil {
			t.Fatalf("another stream took the running one's slot (proxy selected = %t)", usable)
		}
	}
}
