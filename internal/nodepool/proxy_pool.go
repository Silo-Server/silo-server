package nodepool

import (
	"sync"
	"sync/atomic"
	"time"

	"github.com/Silo-Server/silo-server/internal/netaccess"
)

// ProxyPool manages proxy nodes with round-robin selection.
// Thread-safe for concurrent use.
type ProxyPool struct {
	nodes   []*Node
	mu      sync.RWMutex
	nextIdx atomic.Uint64
	// own keeps this process's health verdicts across SetNodes.
	own ownHealth
}

// NewProxyPool creates an empty proxy pool.
func NewProxyPool() *ProxyPool {
	return &ProxyPool{}
}

// SetNodes replaces the node list. Called on startup and when admin changes
// nodes. The rows carry whichever API server's health verdict was stored last;
// a node this process has checked keeps this process's own (see ownHealth).
// Physical GPU identities are derived from each node's stored capability
// report here, so they exist from the first load rather than only after a
// capability refetch.
func (p *ProxyPool) SetNodes(nodes []*Node) {
	recheck, contested := p.setNodes(nodes)
	recheckContested(recheck, contested)
}

func (p *ProxyPool) setNodes(nodes []*Node) (func(contestedNode), []contestedNode) {
	p.mu.Lock()
	defer p.mu.Unlock()
	contested := p.own.keep(p.nodes, nodes)
	for _, n := range nodes {
		if n != nil {
			// Same rule as the transcode pool: URLs are normalized where they
			// enter the pool and where lookups are made, so a URL stored with
			// a trailing slash still matches FindByURL's exact comparison.
			n.URL = normalizeNodeURL(n.URL)
			applyPhysicalGPUKeys(n)
		}
	}
	p.nodes = nodes
	return p.own.recheck, contested
}

// Pick returns a healthy node using round-robin selection.
// Returns nil if no healthy nodes are available.
func (p *ProxyPool) Pick() *Node {
	p.mu.RLock()
	defer p.mu.RUnlock()

	n := len(p.nodes)
	if n == 0 {
		return nil
	}
	start := int(p.nextIdx.Add(1) - 1)
	for i := range n {
		node := p.nodes[(start+i)%n]
		if node.Healthy && node.Enabled {
			return node
		}
	}
	return nil
}

// FindByURL returns the node with the given URL, or nil if not found. Same
// contract as the transcode pool's: the caller has already selected the URL,
// so enabled and healthy are not filtered here.
func (p *ProxyPool) FindByURL(url string) *Node {
	p.mu.RLock()
	defer p.mu.RUnlock()
	for _, n := range p.nodes {
		if n.URL == url {
			return n
		}
	}
	return nil
}

// Nodes returns a copy of the current node list.
func (p *ProxyPool) Nodes() []*Node {
	p.mu.RLock()
	defer p.mu.RUnlock()
	cp := make([]*Node, len(p.nodes))
	copy(cp, p.nodes)
	return cp
}

// ApplyHealth records a health check result by swapping the node for an
// updated copy, keeping published *Node values immutable.
func (p *ProxyPool) ApplyHealth(id int, checkedURL string, healthy bool, activeJobs, egressKbps int, advertisedHash string, lastStats []byte, networkAccess netaccess.NodeNetworkAccess, checkedAt time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if applyNodeHealth(p.nodes, id, checkedURL, healthy, activeJobs, egressKbps, advertisedHash, lastStats, networkAccess, nil, checkedAt) {
		p.own.record(id, checkedURL, healthy)
	}
}

// ApplyHealthReport is ApplyHealth for a whole report, drain state included.
func (p *ProxyPool) ApplyHealthReport(id int, checkedURL string, report HealthReport, checkedAt time.Time) {
	drainState := report.DrainState.normalized()
	p.mu.Lock()
	defer p.mu.Unlock()
	if applyNodeHealth(p.nodes, id, checkedURL, report.Healthy, report.ActiveJobs, report.EgressKbps, report.CapabilitiesHash, report.LastStats, report.NetworkAccess, &drainState, checkedAt) {
		p.own.record(id, checkedURL, report.Healthy)
	}
}

// ApplyCapabilities records a freshly fetched capability report by swapping the
// node for an updated copy, keeping published *Node values immutable.
func (p *ProxyPool) ApplyCapabilities(id int, fetchedFrom string, capabilities []byte, hash string, refreshedAt time.Time, drift *string, driftBaseline []byte) {
	p.mu.Lock()
	defer p.mu.Unlock()
	applyNodeCapabilities(p.nodes, id, fetchedFrom, capabilities, hash, refreshedAt, drift, driftBaseline)
}
