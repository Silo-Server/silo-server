package nodepool

import (
	"context"
	"log/slog"
	"time"
)

// ownHealth holds this process's own last health verdict on each node of one
// pool. Every API server writes its verdict to the same stream_nodes row, and
// every pool is rebuilt from those rows every few seconds. Taking the verdict
// from the row would let one server that cannot reach a node take it out of
// placement on all of them, and return it to placement on that server.
//
// The pool that holds it guards it with the pool's lock. The zero value is ready
// to use.
type ownHealth struct {
	verdicts map[int]ownVerdict
	// recheck, when set, checks a node whose stored verdict contradicts this
	// process's own. Called without the pool's lock; must not block.
	recheck func(contestedNode)
}

type ownVerdict struct {
	url     string
	healthy bool
	// contestedAt is the check time of the last stored result that contradicted
	// this verdict, so one stored result asks for one recheck however often the
	// row is read. Compared only for equality: it comes from another server's
	// clock.
	contestedAt time.Time
}

// contestedRecheck names the waiting recheck of one node against one stored
// verdict; see HealthChecker.contestedWaiting.
type contestedRecheck struct {
	nodeID        int
	url           string
	storedHealthy bool
}

// contestedNode is a pooled node whose stored verdict, storedHealthy, is the
// opposite of this process's own.
type contestedNode struct {
	node          *Node
	storedHealthy bool
}

// record notes the verdict of a health check this process ran.
func (o *ownHealth) record(id int, checkedURL string, healthy bool) {
	verdict := ownVerdict{url: normalizeNodeURL(checkedURL), healthy: healthy}
	if last, ok := o.verdicts[id]; ok && last.url == verdict.url {
		verdict.contestedAt = last.contestedAt
	}
	if o.verdicts == nil {
		o.verdicts = make(map[int]ownVerdict)
	}
	o.verdicts[id] = verdict
}

// keep puts this process's own verdicts onto next, the rows about to replace
// previous, and returns the nodes to recheck because the row says otherwise. A
// node this process has not checked at its current URL keeps the row's
// verdict. Verdicts on nodes that are not in next, or changed URL, are dropped.
func (o *ownHealth) keep(previous, next []*Node) []contestedNode {
	if len(o.verdicts) == 0 {
		return nil
	}
	pooled := make(map[int]*Node, len(previous))
	for _, n := range previous {
		if n != nil {
			pooled[n.ID] = n
		}
	}
	kept := make(map[int]ownVerdict, len(next))
	var contested []contestedNode
	for _, n := range next {
		if n == nil {
			continue
		}
		verdict, ok := o.verdicts[n.ID]
		if !ok || !sameNodeURL(verdict.url, n.URL) {
			continue
		}
		if n.Healthy == verdict.healthy {
			kept[n.ID] = verdict
			continue
		}
		if storedAt := checkTime(n); !storedAt.Equal(verdict.contestedAt) {
			verdict.contestedAt = storedAt
			contested = append(contested, contestedNode{node: n, storedHealthy: n.Healthy})
		}
		kept[n.ID] = verdict
		n.Healthy = verdict.healthy
		if last := pooled[n.ID]; verdict.healthy && last != nil {
			keepLastAnswer(n, last)
		}
	}
	o.verdicts = kept
	return contested
}

// checkTime is when n's row was last health-checked; zero if it never was.
func checkTime(n *Node) time.Time {
	if n.LastHealthCheck == nil {
		return time.Time{}
	}
	return *n.LastHealthCheck
}

// keepLastAnswer carries what a node last answered from the pooled copy last
// onto n, whose row holds a failed check: no jobs, no egress, no drain, no
// network access origins, no capability hash. A busy or draining node would
// otherwise look idle, and one whose stored report is out of date would look
// current.
// The check time goes with the answer, because the planner drops reservations
// a later check covers.
func keepLastAnswer(n, last *Node) {
	n.ActiveJobs = last.ActiveJobs
	n.EgressKbps = last.EgressKbps
	n.LastStats = last.LastStats
	n.NetworkAccess = last.NetworkAccess
	n.DrainState = last.DrainState
	n.AdvertisedCapabilitiesHash = last.AdvertisedCapabilitiesHash
	n.LastHealthCheck = last.LastHealthCheck
}

// recheckContested runs each contested node through recheck, if one is set.
func recheckContested(recheck func(contestedNode), contested []contestedNode) {
	if recheck == nil {
		return
	}
	for _, c := range contested {
		recheck(c)
	}
}

// watchStoredVerdicts makes both pools recheck a node at once when another API
// server stored the opposite verdict: a node that died leaves this server's
// placement, and one that recovered returns to it, without waiting for this
// server's next sweep.
func (hc *HealthChecker) watchStoredVerdicts(ctx context.Context) {
	if p := hc.proxyPool; p != nil {
		p.mu.Lock()
		p.own.recheck = func(c contestedNode) {
			hc.recheckContestedNode(ctx, c, p.Nodes, p.ApplyHealthReport, p.ApplyCapabilities)
		}
		p.mu.Unlock()
	}
	if p := hc.transcodePool; p != nil {
		p.mu.Lock()
		p.own.recheck = func(c contestedNode) {
			hc.recheckContestedNode(ctx, c, p.Nodes, p.ApplyHealthReport, p.ApplyCapabilities)
		}
		p.mu.Unlock()
	}
}

// recheckContestedNode checks c's node in the background, unless a check that
// finished meanwhile already settled it. When the stored verdict was healthy,
// only an answer is published: storing one more failure would contradict the
// server that reaches the node, and the two would go on answering each other.
//
// A recheck still waiting for the node's check lock covers later contests with
// the same stored verdict, so a node that never answers here cannot queue up
// checks faster than they time out.
func (hc *HealthChecker) recheckContestedNode(ctx context.Context, c contestedNode, nodes func() []*Node, applyHealth applyHealthFunc, applyCapabilities applyCapabilitiesFunc) {
	key := contestedRecheck{nodeID: c.node.ID, url: normalizeNodeURL(c.node.URL), storedHealthy: c.storedHealthy}
	if _, waiting := hc.contestedWaiting.LoadOrStore(key, struct{}{}); waiting {
		return
	}
	hc.rechecks.Go(func() {
		unlock := hc.lockNodeCheck(c.node.ID)
		defer unlock()
		// Released before the check is sent: a result stored from here on may
		// be newer than its answer.
		hc.contestedWaiting.Delete(key)
		for _, n := range nodes() {
			if n == nil || n.ID != c.node.ID || !sameNodeURL(n.URL, c.node.URL) {
				continue
			}
			if n.Healthy == c.storedHealthy {
				return
			}
			report := hc.checkNode(ctx, n)
			if ctx.Err() != nil {
				return // This server is stopping; the check says nothing about the node.
			}
			if report.Healthy || !c.storedHealthy {
				hc.publishHealth(ctx, n, report, applyHealth, applyCapabilities)
				return
			}
			// Said once per outage. A node that was already unhealthy when this
			// process first checked it has no other warning, and the admin node
			// list shows the stored result.
			if warned, _ := hc.contestedWarned.Swap(n.ID, n.URL); warned != n.URL {
				slog.WarnContext(ctx, "stream node unhealthy for this server while its stored result is healthy", "component", "nodepool",
					"id", n.ID, "name", n.Name, "url", n.URL, "reason", report.Reason, "detail", unhealthyDetail(report.Reason))
			}
			return
		}
	})
}
