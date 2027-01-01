package nodepool

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"syscall"
	"time"
)

// A transcode node that dies between health sweeps keeps winning selection
// until the next sweep, up to 30 seconds later, and every playback start sent
// to it in that window fails. A caller that cannot open a connection to a node
// therefore reports it here. The node is marked unhealthy in this process's
// pool at once and rechecked right away and a few times more. A node that
// answers a recheck or the next sweep is healthy again, so one transient
// connect error costs a node a moment of selection, not a sweep interval.
const (
	unreachableRecheckAttempts = 3
	unreachableRecheckInterval = 5 * time.Second
)

// dialOp is the net.OpError operation for opening a connection.
const dialOp = "dial"

// ErrNodeNotAnswering reports a node that left a call waiting and then did not
// answer a health probe either: its process is hung while its host still
// accepts connections. transcodeproxy.DoNode returns it.
var ErrNodeNotAnswering = errors.New("transcode node stopped answering")

// IsConnectFailure reports whether err means the node could not be reached: a
// connection could not be opened (refused, timed out, no route, or a name that
// does not resolve), or an open connection failed because the node stopped
// acknowledging what was sent to it (ETIMEDOUT; see controlNodeSocket), or the
// node stopped answering both the call and a health probe
// (ErrNodeNotAnswering). Other errors after the connection opened, an HTTP
// error status, and the caller giving up are not connect failures. Neither is
// running out of local sockets or file descriptors, which says nothing about
// the node.
func IsConnectFailure(err error) bool {
	if errors.Is(err, ErrNodeNotAnswering) {
		return true
	}
	if err == nil || errors.Is(err, context.Canceled) {
		return false
	}
	if IsLocalSocketFailure(err) {
		return false
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) && opErr.Op == dialOp {
		return true
	}
	return errors.Is(err, syscall.ETIMEDOUT)
}

// IsLocalSocketFailure reports a call that failed on this host's own
// resources: out of file descriptors or socket buffers, or no local address.
// It says nothing about the node.
func IsLocalSocketFailure(err error) bool {
	for _, local := range []error{syscall.EMFILE, syscall.ENFILE, syscall.EADDRNOTAVAIL, syscall.ENOBUFS} {
		if errors.Is(err, local) {
			return true
		}
	}
	return false
}

// unreachableMarker is implemented by *Planner.
type unreachableMarker interface {
	MarkTranscodeNodeUnreachable(nodeURL string) bool
}

// ReportConnectFailure marks the transcode node at nodeURL unreachable when err
// is a connect failure and planner can mark nodes. Reports whether a healthy
// node was marked.
//
// A name that fails to resolve is left to the sweep: the lookup runs against
// this server's resolver, and a resolver having a bad moment would otherwise
// mark every node it is asked about, on every API server.
func ReportConnectFailure(planner SessionPlanner, nodeURL string, err error) bool {
	marker, ok := planner.(unreachableMarker)
	if !ok || !IsConnectFailure(err) {
		return false
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return false
	}
	return marker.MarkTranscodeNodeUnreachable(nodeURL)
}

// MarkTranscodeNodeUnreachable stops selecting the transcode node at nodeURL
// until it answers a health check again. Reports whether a healthy node was
// marked.
func (p *Planner) MarkTranscodeNodeUnreachable(nodeURL string) bool {
	if p == nil || p.transcodes == nil || nodeURL == "" {
		return false
	}
	if handler := p.unreachable.Load(); handler != nil {
		return (*handler)(nodeURL)
	}
	return p.transcodes.MarkUnreachable(nodeURL)
}

// SetUnreachableHandler routes MarkTranscodeNodeUnreachable to fn, normally
// HealthChecker.ReportUnreachable.
func (p *Planner) SetUnreachableHandler(fn func(nodeURL string) bool) {
	if p == nil || fn == nil {
		return
	}
	p.unreachable.Store(&fn)
}

// MarkUnreachable publishes the node at url as unhealthy until a health check
// finds it answering, across pool reloads. Reports whether a healthy node was
// marked.
func (p *TranscodePool) MarkUnreachable(url string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	url = normalizeNodeURL(url)
	markedAt := time.Now()
	// Every entry is checked: two rows can name one endpoint, with and
	// without a trailing slash.
	marked := false
	var mark *unreachableMark
	for i, n := range p.nodes {
		if n == nil || !sameNodeURL(n.URL, url) {
			continue
		}
		if mark == nil {
			if p.unreachable == nil {
				p.unreachable = make(map[string]*unreachableMark)
			}
			mark = &unreachableMark{markedAt: markedAt, members: make(map[unreachableIdentity]bool)}
			p.unreachable[url] = mark
		}
		mark.members[unreachableIdentity{id: n.ID, url: n.URL}] = true
		if !n.Healthy {
			continue
		}
		clone := *n
		clone.Healthy = false
		p.nodes[i] = &clone
		marked = true
	}
	return marked
}

// pendingUnreachableNodes returns the current identities at an endpoint that
// still need a check sent after its last unreachable mark.
func (p *TranscodePool) pendingUnreachableNodes(url string) []*Node {
	p.mu.RLock()
	defer p.mu.RUnlock()
	mark := p.unreachable[normalizeNodeURL(url)]
	if mark == nil {
		return nil
	}
	var pending []*Node
	for _, n := range p.nodes {
		if n != nil && mark.members[unreachableIdentity{id: n.ID, url: n.URL}] {
			pending = append(pending, n)
		}
	}
	return pending
}

// unreachablePending reports whether this identity still needs a fresh check.
func (p *TranscodePool) unreachablePending(id int, url string) bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	url = normalizeNodeURL(url)
	mark := p.unreachable[url]
	return mark != nil && mark.members[unreachableIdentity{id: id, url: url}]
}

// unreachableAnnouncement is the payload of an unreachable-node event. Origin
// identifies the announcing process, so it can ignore the event bus's echo of
// its own announcement and still act on a later report from a peer.
type unreachableAnnouncement struct {
	Origin string `json:"origin"`
	URL    string `json:"url"`
}

// SetUnreachableBroadcast wires how a node this process could not connect to is
// announced to the other API servers. fn receives the event payload, which
// ApplyUnreachableAnnouncement decodes on the receiving side.
func (hc *HealthChecker) SetUnreachableBroadcast(fn func(payload string)) {
	if hc == nil {
		return
	}
	hc.mu.Lock()
	defer hc.mu.Unlock()
	hc.broadcastUnreachable = fn
}

// ReportUnreachable marks a transcode node this process could not connect to,
// rechecks it, and announces it to the other API servers. Reports whether a
// healthy node was marked.
func (hc *HealthChecker) ReportUnreachable(nodeURL string) bool {
	return hc.markUnreachable(nodeURL, true)
}

// ApplyUnreachableAnnouncement marks a transcode node another API server could
// not connect to. This process rechecks it on its own, so a node that answers
// here is back in selection within one health request. The event bus also
// delivers this process's own announcements back to it; those are ignored, as
// the process already marked the node and its recheck is the newer evidence.
func (hc *HealthChecker) ApplyUnreachableAnnouncement(payload string) {
	if hc == nil {
		return
	}
	var announcement unreachableAnnouncement
	if err := json.Unmarshal([]byte(payload), &announcement); err != nil || announcement.URL == "" || announcement.Origin == hc.origin {
		return
	}
	hc.markUnreachable(announcement.URL, false)
}

func (hc *HealthChecker) markUnreachable(nodeURL string, local bool) bool {
	if hc == nil || hc.transcodePool == nil || nodeURL == "" {
		return false
	}
	nodeURL = normalizeNodeURL(nodeURL)
	if !hc.transcodePool.MarkUnreachable(nodeURL) {
		return false
	}
	hc.mu.RLock()
	ctx, broadcast := hc.ctx, hc.broadcastUnreachable
	hc.mu.RUnlock()
	if ctx == nil {
		ctx = context.Background()
	}
	source := "peer"
	if local {
		source = "connect_failure"
	}
	slog.WarnContext(ctx, "stream node marked unhealthy until it answers a health check", "component", "nodepool",
		"url", nodeURL, "source", source)
	hc.recheckUnreachable(ctx, nodeURL)
	if local && broadcast != nil {
		if payload, err := json.Marshal(unreachableAnnouncement{Origin: hc.origin, URL: nodeURL}); err == nil {
			broadcast(string(payload))
		}
	}
	return true
}

// recheckUnreachable probes an endpoint with pending unreachable identities,
// up to unreachableRecheckAttempts times. It stops when none remain or the
// last attempt fails, leaving recovery to the regular sweep.
func (hc *HealthChecker) recheckUnreachable(ctx context.Context, nodeURL string) {
	if _, running := hc.recheckInFlight.LoadOrStore(nodeURL, struct{}{}); running {
		return
	}
	hc.rechecks.Go(func() {
		// The slot is released before the node is published healthy, so a
		// report that lands right after starts a recheck of its own. Released
		// once only: by then a newer recheck may hold the slot.
		released := false
		release := func() {
			if !released {
				released = true
				hc.recheckInFlight.Delete(nodeURL)
			}
		}
		defer release()
		for attempt := range unreachableRecheckAttempts {
			if attempt > 0 {
				select {
				case <-ctx.Done():
					return
				case <-time.After(hc.recheckInterval):
				}
			}
			pending := hc.transcodePool.pendingUnreachableNodes(nodeURL)
			if len(pending) == 0 {
				// A mark that landed after that read found the slot still
				// held and started nothing, so look once more after letting
				// the slot go.
				release()
				if len(hc.transcodePool.pendingUnreachableNodes(nodeURL)) > 0 {
					hc.recheckUnreachable(ctx, nodeURL)
				}
				return
			}
			n := pending[0]
			answered, restored := hc.recheckOne(ctx, n, release)
			if !answered {
				continue
			}
			if !restored {
				// A newer unreachable mark rejected this answer while the slot
				// was held. Start a new recheck now that release freed it.
				hc.recheckUnreachable(ctx, nodeURL)
				return
			}
			// Two rows can name this endpoint. Check any identity still pending.
			retry := false
			for _, entry := range hc.transcodePool.pendingUnreachableNodes(nodeURL) {
				if entry.ID != n.ID {
					answered := hc.checkOne(ctx, entry, hc.transcodePool.ApplyHealthReport, hc.transcodePool.ApplyCapabilities)
					if answered && hc.transcodePool.unreachablePending(entry.ID, entry.URL) {
						retry = true
					}
				}
			}
			if retry {
				// A sibling's answer can also be rejected by a newer mark.
				hc.recheckUnreachable(ctx, nodeURL)
			}
			return
		}
	})
}

// recheckOne checks n under its check lock, as the sweep does, so the result
// cannot overwrite a newer check of the node. Only an answer is published, and
// release lets go of the recheck slot first. Reports whether n answered and
// whether that answer restored its current pool identity.
func (hc *HealthChecker) recheckOne(ctx context.Context, n *Node, release func()) (answered, restored bool) {
	unlock := hc.lockNodeCheck(n.ID)
	defer unlock()
	report := CheckNodeReport(ctx, n)
	if !report.Healthy {
		return false, false
	}
	release()
	hc.publishHealth(ctx, n, report, hc.transcodePool.ApplyHealthReport, hc.transcodePool.ApplyCapabilities)
	for _, latest := range hc.transcodePool.Nodes() {
		if latest != nil && latest.ID == n.ID && sameNodeURL(latest.URL, n.URL) {
			return true, latest.Healthy
		}
	}
	return true, false
}
