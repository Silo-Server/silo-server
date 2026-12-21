package nodepool

import (
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
)

// Plan is the result of a node selection for one playback session.
// Either field may be nil when no suitable node exists.
type Plan struct {
	TranscodeNode *Node
	ProxyNode     *Node
	// ReusesTranscode permits reads of a published job only. No capacity
	// for a new transcode was reserved.
	ReusesTranscode bool
	// A concurrent request has already reserved this session's worker.
	StartInProgress bool
	// Reservation is the capacity reservation this selection made, if any.
	Reservation Reservation
}

// Reservation identifies one reservation a selection made. A later selection
// for the same session replaces the stored reservation with a new one, so a
// caller that gives back what it reserved releases only its own, even when the
// newer reservation charges the same node. The zero value identifies none.
type Reservation struct {
	owner     *Planner
	sessionID string
	held      *reservation
	// Restore the prior route if this reader abandons its selection.
	restore bool
}

// Even an older handle may update a pending rollback. Only its planner
// and session can release it, under the lock that owns that history.
func (r Reservation) belongsTo(p *Planner, sessionID string) bool {
	return p != nil && r.owner == p && r.sessionID == sessionID && r.held != nil
}

// WorkerReplaced reports whether another start reserved a newer job for
// this session. A redirect can change without replacing its worker.
func (r Reservation) WorkerReplaced() bool {
	if r.owner == nil {
		return false
	}
	r.owner.mu.Lock()
	defer r.owner.mu.Unlock()
	current := r.owner.reserved[r.sessionID].workerReservation()
	return current != nil && current != r.held.workerReservation()
}

// RouteRequest describes the exact node topology a higher-level routing
// decision needs. Nodepool does not infer playback workload or fallback: it
// reserves only the requested transcode and proxy halves.
type RouteRequest struct {
	SessionID           string
	CurrentTranscodeURL string
	// ReadCurrentTranscode allows a published job on CurrentTranscodeURL
	// to serve another reader even when it fills the reported job cap.
	ReadCurrentTranscode bool
	// An initial manifest request may not replace a sibling's worker.
	ExclusiveStart       bool
	EstimatedBitrateKbps int
	NeedsTranscode       bool
	NeedsProxy           bool
	TranscodeEligible    func(*Node) bool
	ProxyEligible        func(*Node) bool
	// JobKind is the kind of work the transcode half runs. Transcode
	// selection balances jobs of this kind across nodes before it balances
	// the total; empty balances the total only.
	JobKind JobKind
	// Unreachable holds the URLs of nodes the caller found not answering
	// during this request. They count as unhealthy, so they are never selected
	// and they degrade their co-location group just as a failed health check
	// would, without waiting for the next sweep.
	Unreachable map[string]struct{}
}

// RoutePlanner selects and provisionally reserves exactly the nodes requested
// by one legal playback route shape.
type RoutePlanner interface {
	PlanRoute(request RouteRequest) Plan
}

// SessionPlanner selects transcode and proxy nodes for playback sessions.
// Implemented by *Planner; defined as an interface so handlers can be tested
// without a real pool.
type SessionPlanner interface {
	PlanSession(sessionID, currentTranscodeURL string, needsTranscode bool, estBitrateKbps int) Plan
}

// DownloadPlanner selects proxy nodes for unbounded file delivery. Downloads
// have no predictable bitrate, so implementations must not admit them onto a
// proxy with a configured bandwidth cap.
type DownloadPlanner interface {
	PlanDownloadWith(sessionID string, eligible func(*Node) bool, preferredGroup ...string) Plan
	ReleaseSession(sessionID string)
}

// TranscodeWorkPlanner reserves capacity for non-streaming GPU work such as a
// prepared download. The returned release function must be called after the
// remote operation ends or falls back locally.
type TranscodeWorkPlanner interface {
	ReserveTranscodeWork(workID string, kind JobKind) (*Node, func())
	TranscodeNode(nodeID int) (*Node, bool)
}

// reservation bridges the gap between assigning a session to a node and the
// node's health reports reflecting that session.
//
// The job count stops counting toward a node's effective load as soon as the
// node delivers a health report newer than the reservation (the node's own
// count then includes the session), or after maxReservationAge as a safety
// net. The bandwidth estimate instead counts for a fixed bandwidthBridgeAge
// regardless of health freshness: a proxy's measured egress is a rolling
// average that only converges on the new stream's rate gradually, so an
// early health report would otherwise drop the estimate before the meter
// reflects it.
type reservation struct {
	transcodeURL string
	proxyURL     string
	kind         JobKind // the transcode half's job kind; empty when unknown
	kbps         int     // estimated stream bitrate, counted against the proxy
	createdAt    time.Time
	// A redirect shares the original job's identity and start time.
	// Keep only its first reservation, never the whole redirect history.
	worker *reservation
	// Only in-flight redirects retain a rollback link. A cancellation
	// unlinks its reservation, and a successful redirect ends the chain.
	proxyPending bool
	rollback     *reservation
}

const (
	maxReservationAge  = 90 * time.Second
	bandwidthBridgeAge = 60 * time.Second // matches the proxy egress meter window
)

// Planner makes group- and capacity-aware node selections on top of the
// existing pools.
//
// Grouping: nodes sharing a group label are co-located (same host/LAN). A
// group is eligible only while every enabled member is healthy. A transcode
// node from group G is always paired with a proxy from G so transcoded bytes
// never cross the LAN twice (round-robin when G has several proxies).
// Ungrouped nodes keep the historical behavior: least-connections transcode
// selection and global round-robin proxy selection.
//
// Capacity: a node with MaxJobs set is skipped once its effective load
// (health-reported active jobs plus unexpired reservations) reaches the cap.
// A proxy with MaxBandwidthKbps set is skipped once its measured egress plus
// the estimated bitrate of recently admitted streams would exceed the cap.
type Planner struct {
	proxies    *ProxyPool
	transcodes *TranscodePool

	mu       sync.Mutex
	rr       map[string]int          // per-group round-robin cursor; "" = global
	reserved map[string]*reservation // keyed by playback session ID
	now      func() time.Time        // overridable for tests
	// scratchPressed latches, by node id, which nodes were under scratch
	// pressure the last time a transcode selection looked. It exists only to
	// make the operator warning fire once per transition into pressure: the
	// eligibility path runs on every session start and every quality switch, so
	// logging there unlatched would produce a line per playback event for as
	// long as a disk stays full. Guarded by mu, which every selection path
	// already holds. Entries are pruned as nodes leave the pool.
	scratchPressed map[int]bool
	// scratchGuardDropped latches whether the last transcode selection had to
	// ignore the scratch guard because every eligible candidate was pressured.
	// Latched for the same reason as scratchPressed, and separately from it
	// because a cluster reaches "no headroom anywhere" on its own schedule.
	// Guarded by mu.
	scratchGuardDropped bool
	// unreachable, when set, takes MarkTranscodeNodeUnreachable reports so the
	// health checker can recheck the node and tell other API servers. Without
	// it a report only marks the pool.
	unreachable atomic.Pointer[func(nodeURL string) bool]
	// atCapacity records, by normalized URL, when a transcode node last
	// refused new work at its own job cap. Guarded by mu. See
	// ReportAtCapacity.
	atCapacity map[string]time.Time
}

// NewPlanner creates a planner over the given pools.
func NewPlanner(proxies *ProxyPool, transcodes *TranscodePool) *Planner {
	return &Planner{
		proxies:        proxies,
		transcodes:     transcodes,
		rr:             make(map[string]int),
		reserved:       make(map[string]*reservation),
		now:            time.Now,
		scratchPressed: make(map[int]bool),
	}
}

// PlanSession picks the nodes serving one playback session.
//
// When needsTranscode is true it selects a transcode node (soft affinity to
// currentTranscodeURL, matching the historical quality-switch behavior) and a
// proxy from the same group. When false (direct play / proxy-side remux) it
// selects only a proxy. estBitrateKbps is the expected stream bitrate (target
// bitrate for transcodes, source bitrate otherwise; 0 = unknown), used for
// bandwidth-cap admission. Re-planning the same session replaces its previous
// reservation, so quality switches don't double-count.
func (p *Planner) PlanSession(sessionID, currentTranscodeURL string, needsTranscode bool, estBitrateKbps int) Plan {
	return p.PlanSessionWith(sessionID, currentTranscodeURL, needsTranscode, estBitrateKbps, nil)
}

// TranscodeNode returns the current pool record for a persistent node id. It
// lets durable artifact locators follow an administrator-edited node URL/group.
func (p *Planner) TranscodeNode(nodeID int) (*Node, bool) {
	if p == nil || p.transcodes == nil || nodeID == 0 {
		return nil, false
	}
	for _, node := range p.transcodes.Nodes() {
		if node != nil && node.ID == nodeID && node.Enabled {
			return node, true
		}
	}
	return nil, false
}

// TranscodeNodeByURL returns the pooled record for a transcode node URL. It
// gives a dispatch path that node's own acceleration override, from the URL it
// is about to send a job to. Enabled or not: a caller holding the URL has
// already selected it.
func (p *Planner) TranscodeNodeByURL(nodeURL string) (*Node, bool) {
	if p == nil || p.transcodes == nil || nodeURL == "" {
		return nil, false
	}
	node := p.transcodes.FindByURL(normalizeNodeURL(nodeURL))
	if node == nil {
		return nil, false
	}
	return node, true
}

// ProxyNodeByURL returns the pooled record for a proxy node URL, under the
// same contract as TranscodeNodeByURL. Capability-budget pricing needs it:
// a proxy's stored report and overrides say how long its own cold probe may
// take, and a caller that can only resolve transcode nodes prices every proxy
// from the cluster policy instead.
func (p *Planner) ProxyNodeByURL(nodeURL string) (*Node, bool) {
	if p == nil || p.proxies == nil || nodeURL == "" {
		return nil, false
	}
	node := p.proxies.FindByURL(normalizeNodeURL(nodeURL))
	if node == nil {
		return nil, false
	}
	return node, true
}

// TranscodeNodeHealthy reports whether the pooled transcode node serving a URL
// is currently healthy, enabled, and has a key to sign requests to it with.
// Remote-start adoption gates its redirect on this: a recipe another API
// server published is only trustworthy while its node still serves. A dead-node
// move asks it too, and a node nothing can sign for serves nothing.
func (p *Planner) TranscodeNodeHealthy(nodeURL string) bool {
	if p == nil || p.transcodes == nil || nodeURL == "" {
		return false
	}
	node := p.transcodes.FindByURL(normalizeNodeURL(nodeURL))
	return node != nil && node.Healthy && node.Enabled && p.transcodes.HasKey(node)
}

// PlanDownload picks a healthy proxy for an unbounded file transfer. A
// configured proxy bandwidth cap cannot be reserved accurately without a known
// transfer rate, so capped proxies are excluded instead of being oversubscribed
// during the egress meter's convergence window.
func (p *Planner) PlanDownload(sessionID string, preferredGroup ...string) Plan {
	return p.PlanDownloadWith(sessionID, nil, preferredGroup...)
}

// PlanDownloadWith restricts selection to eligible proxies before applying
// group preferences and reserving capacity. The predicate runs under the
// planner lock and must be cheap and non-blocking; nil accepts every proxy.
func (p *Planner) PlanDownloadWith(sessionID string, eligible func(*Node) bool, preferredGroup ...string) Plan {
	if p == nil || p.proxies == nil || sessionID == "" {
		return Plan{}
	}
	p.mu.Lock()
	defer p.mu.Unlock()

	now := p.now()
	p.pruneReservations(now)
	delete(p.reserved, sessionID)

	group := ""
	if len(preferredGroup) > 0 {
		group = preferredGroup[0]
	}
	var candidates, fallback []*Node
	for _, node := range p.proxies.Nodes() {
		if node != nil && eligible != nil && !eligible(node) {
			continue
		}
		if node == nil || !node.Enabled || !node.Healthy || !p.underCap(node, now) {
			continue
		}
		if node.MaxBandwidthKbps != nil && *node.MaxBandwidthKbps > 0 {
			continue
		}
		fallback = append(fallback, node)
		if group != "" && node.Group != nil && *node.Group == group {
			candidates = append(candidates, node)
		}
	}
	if group == "" || len(candidates) == 0 {
		candidates = fallback
	}
	if len(candidates) == 0 {
		return Plan{}
	}
	rrKey := "download:" + group
	proxy := candidates[p.rr[rrKey]%len(candidates)]
	p.rr[rrKey]++
	p.reserved[sessionID] = &reservation{proxyURL: proxy.URL, createdAt: now}
	return Plan{ProxyNode: proxy}
}

// PlanSessionWith behaves like PlanSession but restricts transcode-node
// selection to nodes accepted by eligible (nil accepts every node). Capability
// -aware playback planning uses it so a recipe that only some pooled nodes
// can execute is never load-balanced onto a node that cannot. The predicate
// runs under the planner lock and must be cheap and non-blocking (a set
// lookup, never a network call). Group health is still computed over the
// full pool: eligibility narrows selection, not co-location semantics.
func (p *Planner) PlanSessionWith(sessionID, currentTranscodeURL string, needsTranscode bool, estBitrateKbps int, eligible func(*Node) bool) Plan {
	if p == nil {
		return Plan{}
	}
	p.mu.Lock()
	defer p.mu.Unlock()

	now := p.now()
	p.pruneReservations(now)
	// Drop this session's own reservation before computing loads so a
	// re-plan doesn't count the session against its current node.
	delete(p.reserved, sessionID)
	if estBitrateKbps < 0 {
		estBitrateKbps = 0
	}
	proxies := p.proxies.Nodes()
	pooledTranscodes := p.transcodes.Nodes()
	transcodes := pooledTranscodes
	groupHealthy := groupHealth(proxies, pooledTranscodes)

	var plan Plan
	if needsTranscode {
		if eligible != nil {
			transcodes = filterNodes(transcodes, eligible)
		}
		plan.TranscodeNode = p.pickTranscode(transcodes, pooledTranscodes, proxies, groupHealthy,
			currentTranscodeURL, "", estBitrateKbps, now)
		if plan.TranscodeNode != nil {
			plan.ProxyNode = p.pickProxy(proxies, groupHealthy, plan.TranscodeNode.Group, estBitrateKbps, now)
		}
	} else {
		// A proxy-only plan has no transcode node, so the predicate applies to
		// the proxy: it is the node that will execute the recipe. Filtering
		// before selection means a capability mismatch skips to a capable
		// sibling instead of abandoning the pool after one round-robin pick.
		if eligible != nil {
			proxies = filterNodes(proxies, eligible)
		}
		plan.ProxyNode = p.pickProxy(proxies, groupHealthy, nil, estBitrateKbps, now)
	}
	if plan.TranscodeNode != nil || plan.ProxyNode != nil {
		res := &reservation{createdAt: now}
		if plan.TranscodeNode != nil {
			res.transcodeURL = plan.TranscodeNode.URL
		}
		if plan.ProxyNode != nil {
			res.proxyURL = plan.ProxyNode.URL
			res.kbps = estBitrateKbps
		}
		p.reserved[sessionID] = res
		plan.Reservation = Reservation{owner: p, sessionID: sessionID, held: res}
	}
	return plan
}

// PlanRoute selects and reserves the exact route requested. Group health is
// scoped to the pools the route uses: a transcode+API route is independent of
// proxy health, while a transcode+proxy route preserves strict co-location.
func (p *Planner) PlanRoute(request RouteRequest) Plan {
	if p == nil {
		return Plan{}
	}
	p.mu.Lock()
	defer p.mu.Unlock()

	now := p.now()
	p.pruneReservations(now)
	if request.EstimatedBitrateKbps < 0 {
		request.EstimatedBitrateKbps = 0
	}
	var proxies, pooledTranscodes []*Node
	if request.NeedsProxy && p.proxies != nil {
		proxies = p.proxies.Nodes()
	}
	if request.NeedsTranscode && p.transcodes != nil {
		pooledTranscodes = p.transcodes.Nodes()
	}
	transcodes := pooledTranscodes
	// Group health is computed over the full pool before any narrowing:
	// eligibility restricts what may be selected, not co-location semantics.
	// Shared-GPU load is summed over the same full pool, for the same reason.
	groupHealthy := groupHealth(proxies, pooledTranscodes)
	if len(request.Unreachable) > 0 {
		for _, nodes := range [][]*Node{proxies, pooledTranscodes} {
			for _, n := range nodes {
				if _, down := request.Unreachable[n.URL]; down && n.Group != nil {
					groupHealthy[*n.Group] = false
				}
			}
		}
		reachable := func(n *Node) bool {
			_, down := request.Unreachable[n.URL]
			return !down
		}
		proxies = filterNodes(proxies, reachable)
		transcodes = filterNodes(transcodes, reachable)
	}

	var plan Plan
	if request.TranscodeEligible != nil {
		transcodes = filterNodes(transcodes, request.TranscodeEligible)
	}
	if request.ProxyEligible != nil {
		all := proxies
		proxies = filterNodes(proxies, request.ProxyEligible)
		if request.NeedsTranscode && len(proxies) != len(all) {
			restrictProxyGroups(groupHealthy, all, proxies)
		}
	}
	if request.ReadCurrentTranscode && request.NeedsTranscode && request.SessionID != "" && request.CurrentTranscodeURL != "" {
		return p.planCurrentRead(request, transcodes, proxies, groupHealthy, now)
	}
	if request.ExclusiveStart && request.NeedsTranscode {
		if previous := p.reserved[request.SessionID]; previous != nil && previous.transcodeURL != "" {
			return Plan{StartInProgress: true}
		}
	}
	// A new plan replaces this session's outstanding reservation.
	delete(p.reserved, request.SessionID)
	switch {
	case request.NeedsTranscode && request.NeedsProxy:
		plan.TranscodeNode = p.pickTranscode(transcodes, pooledTranscodes, proxies, groupHealthy,
			request.CurrentTranscodeURL, request.JobKind, request.EstimatedBitrateKbps, now)
		if plan.TranscodeNode != nil {
			plan.ProxyNode = p.pickProxy(proxies, groupHealthy, plan.TranscodeNode.Group, request.EstimatedBitrateKbps, now)
			if plan.ProxyNode == nil {
				plan.TranscodeNode = nil
			}
		}
	case request.NeedsTranscode:
		plan.TranscodeNode = p.pickLocalEgressTranscode(transcodes, pooledTranscodes, groupHealthy,
			request.CurrentTranscodeURL, request.JobKind, now)
	case request.NeedsProxy:
		plan.ProxyNode = p.pickProxy(proxies, groupHealthy, nil, request.EstimatedBitrateKbps, now)
	}
	if plan.TranscodeNode != nil || plan.ProxyNode != nil {
		res := &reservation{createdAt: now}
		if plan.TranscodeNode != nil {
			res.transcodeURL = plan.TranscodeNode.URL
			res.kind = request.JobKind
		}
		if plan.ProxyNode != nil {
			res.proxyURL = plan.ProxyNode.URL
			res.kbps = request.EstimatedBitrateKbps
			res.proxyPending = request.ExclusiveStart
		}
		p.reserved[request.SessionID] = res
		plan.Reservation = Reservation{owner: p, sessionID: request.SessionID, held: res}
	}
	return plan
}

// A worker with a configured proxy in its group must stay in that group.
// If the client cannot reach any of those proxies, try another route.
func restrictProxyGroups(healthy map[string]bool, all, reachable []*Node) {
	available := make(map[string]bool)
	for _, n := range reachable {
		if n.Group != nil {
			available[*n.Group] = true
		}
	}
	for _, n := range all {
		if n.Group != nil && !available[*n.Group] {
			healthy[*n.Group] = false
		}
	}
}

// A read stays on its published worker. If its group has no usable
// proxy, let the resolver try API egress without reserving a new job.
func (p *Planner) planCurrentRead(request RouteRequest, transcodes, proxies []*Node, groupHealthy map[string]bool, now time.Time) Plan {
	for _, n := range transcodes {
		if !sameNodeURL(n.URL, request.CurrentTranscodeURL) || !admitsSession(n, request.CurrentTranscodeURL) ||
			!p.transcodeRoutable(n, nil, groupHealthy, 0, now) {
			continue
		}
		previous := p.reserved[request.SessionID]
		plan := Plan{TranscodeNode: n, ReusesTranscode: true}
		if !request.NeedsProxy {
			// A published worker can outlive its reservation. Keep the
			// session identity so even that reader can detect a new start.
			plan.Reservation = Reservation{owner: p, sessionID: request.SessionID}
			if previous != nil && (previous.transcodeURL == "" || sameNodeURL(previous.transcodeURL, n.URL)) {
				plan.Reservation.held = previous
			}
			return plan
		}
		// Count neither this session's proxy slot nor its bandwidth twice.
		delete(p.reserved, request.SessionID)
		proxy := p.pickProxy(proxies, groupHealthy, n.Group, request.EstimatedBitrateKbps, now)
		if proxy == nil {
			if previous != nil {
				p.reserved[request.SessionID] = previous
			}
			return Plan{}
		}
		res := &reservation{proxyURL: proxy.URL, kbps: request.EstimatedBitrateKbps, createdAt: now,
			proxyPending: true, rollback: previous}
		// An unreported job may already have moved to another worker.
		if previous != nil && previous.transcodeURL != "" {
			res.transcodeURL, res.kind = previous.transcodeURL, previous.kind
			res.worker = previous.workerReservation()
		}
		p.reserved[request.SessionID] = res
		plan.ProxyNode = proxy
		plan.Reservation = Reservation{owner: p, sessionID: request.SessionID, held: res, restore: true}
		return plan
	}
	return Plan{}
}

// PlanTranscodeSessionWithLocalEgress selects and reserves only a transcode
// node. The API server remains the client-facing media endpoint and relays the
// selected node's manifest and segments, so no proxy node is needed or charged
// against its job/bandwidth budget. This is intentionally separate from
// PlanSessionWith: its normal grouped-node policy assumes the client talks to a
// selected proxy directly.
func (p *Planner) PlanTranscodeSessionWithLocalEgress(sessionID, currentTranscodeURL string, eligible func(*Node) bool) Plan {
	return p.PlanRoute(RouteRequest{
		SessionID:           sessionID,
		CurrentTranscodeURL: currentTranscodeURL,
		NeedsTranscode:      true,
		TranscodeEligible:   eligible,
	})
}

// filterNodes returns the nodes accepted by keep, preserving pool order so
// round-robin cursors stay meaningful across selections.
func filterNodes(nodes []*Node, keep func(*Node) bool) []*Node {
	filtered := make([]*Node, 0, len(nodes))
	for _, node := range nodes {
		if keep(node) {
			filtered = append(filtered, node)
		}
	}
	return filtered
}

// ProxyNodeURLs lists the URLs of every enabled pooled proxy node, healthy or
// not, mirroring TranscodeNodeURLs. Capability planning wants the deployment's
// toolchain; an unreachable node excludes itself when its capability fetch
// fails.
func (p *Planner) ProxyNodeURLs() []string {
	if p == nil || p.proxies == nil {
		return nil
	}
	nodes := p.proxies.Nodes()
	urls := make([]string, 0, len(nodes))
	for _, node := range nodes {
		if node != nil && node.URL != "" {
			urls = append(urls, node.URL)
		}
	}
	return urls
}

// TranscodeNodeURLs lists the URLs of every enabled pooled transcode node,
// healthy or not: capability planning wants the deployment's toolchain, and
// an unreachable node excludes itself when its capability fetch fails. An
// empty slice means no nodes are pooled.
func (p *Planner) TranscodeNodeURLs() []string {
	if p == nil || p.transcodes == nil {
		return nil
	}
	nodes := p.transcodes.Nodes()
	urls := make([]string, 0, len(nodes))
	for _, node := range nodes {
		if node != nil && node.URL != "" {
			urls = append(urls, node.URL)
		}
	}
	return urls
}

// ReleaseSession removes a provisional node reservation when playback setup
// fails or falls back locally before a node health report can account for it.
func (p *Planner) ReleaseSession(sessionID string) {
	if p == nil {
		return
	}
	p.mu.Lock()
	delete(p.reserved, sessionID)
	p.mu.Unlock()
}

// ReleaseReservation removes a session's reservation only while it is still
// the one held identifies. A caller that reserved a node and then lost the
// session to a concurrent replan uses it: the replan's selection replaced the
// reservation under the same session id, and that one must stand.
func (p *Planner) ReleaseReservation(sessionID string, held Reservation) {
	if !held.belongsTo(p, sessionID) {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	var previous *reservation
	if held.restore {
		previous = held.held.rollback
	}
	current := p.reserved[sessionID]
	if current != held.held {
		// A relay can fail while a redirect commits. Release that job
		// even if its proxy changed, but never a replacement on the same node.
		if !held.restore && held.held.transcodeURL != "" && current.workerReservation() == held.held.workerReservation() {
			delete(p.reserved, sessionID)
			return
		}
		// A newer reader may still roll back. Remove the canceled
		// reservation without disturbing the readers ahead of it.
		for next := current; next != nil; next = next.rollback {
			if next.rollback == held.held {
				next.rollback = previous
				break
			}
		}
		return
	}
	if previous != nil {
		p.reserved[sessionID] = previous
	} else {
		delete(p.reserved, sessionID)
	}
}

// ReleaseSessionProxy drops only the proxy half of a session's reservation,
// leaving its transcode node charged. A start that selected both nodes but ends
// up publishing a URL the proxy does not serve (its egress grant could not be
// written, or the attempt fell back to the API-relayed manifest) would otherwise
// keep charging that proxy's job slot and estimated bandwidth for a stream no
// byte will cross it — enough grant-store failures and a healthy proxy looks
// saturated. The transcode node is still running the job, so its half stands.
func (p *Planner) ReleaseSessionProxy(sessionID string) {
	p.releaseSessionProxy(sessionID, nil)
}

// CommitReservationEgress records the route that reached a manifest reader.
// A simultaneous API read replaces the last committed proxy, leaving pending
// redirects charged until they commit or roll back.
func (p *Planner) CommitReservationEgress(sessionID string, selected Reservation, proxy bool) {
	if !selected.belongsTo(p, sessionID) {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	res := selected.held
	if proxy {
		res.proxyPending, res.rollback = false, nil
		return
	}
	for res != nil && res.proxyPending {
		res = res.rollback
	}
	p.clearProxy(sessionID, res)
}

// ReleaseReservationProxy returns an unused proxy reservation without
// releasing a started worker or a concurrent request's replacement.
func (p *Planner) ReleaseReservationProxy(sessionID string, selected Reservation) {
	if selected.belongsTo(p, sessionID) {
		p.releaseSessionProxy(sessionID, selected.held)
	}
}

func (p *Planner) releaseSessionProxy(sessionID string, selected *reservation) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	res := selected
	if res == nil {
		res = p.reserved[sessionID]
	}
	p.clearProxy(sessionID, res)
}

func (p *Planner) clearProxy(sessionID string, res *reservation) {
	if res == nil {
		return
	}
	// A newer read can still restore this reservation when canceled.
	res.proxyURL = ""
	res.kbps = 0
	if res.transcodeURL == "" && p.reserved[sessionID] == res {
		// Nothing left to bridge; drop the entry rather than wait out its age.
		delete(p.reserved, sessionID)
	}
}

// ReserveTranscodeWork selects the least-loaded healthy transcode node while
// sharing the same health-bridging reservation accounting as playback. Unlike
// a playback session it does not require a proxy partner: the completed file
// is written to the configured shared artifact store and served later. kind
// is the work's JobKind, balanced across nodes the way playback balances it.
func (p *Planner) ReserveTranscodeWork(workID string, kind JobKind) (*Node, func()) {
	return p.ReserveTranscodeWorkWith(workID, kind, nil)
}

// ReserveTranscodeWorkWith is ReserveTranscodeWork with an optional
// capability predicate. The predicate runs under the planner lock and must not
// perform I/O.
func (p *Planner) ReserveTranscodeWorkWith(workID string, kind JobKind, eligible func(*Node) bool) (*Node, func()) {
	if p == nil || p.transcodes == nil || workID == "" {
		return nil, func() {}
	}
	p.mu.Lock()
	now := p.now()
	p.pruneReservations(now)
	reservationID := workID + "-" + uuid.NewString()

	best := p.pickNode(p.transcodes.Nodes(), "", now, func(node *Node) bool {
		return node.TakesNewWork() && p.transcodes.HasKey(node) && p.underCap(node, now) &&
			(eligible == nil || eligible(node))
	}, kind, nil)
	if best != nil {
		p.reserved[reservationID] = &reservation{transcodeURL: best.URL, kind: kind, createdAt: now}
	}
	p.mu.Unlock()
	if best == nil {
		return nil, func() {}
	}

	var once sync.Once
	return best, func() {
		once.Do(func() { p.ReleaseSession(reservationID) })
	}
}

// TranscodeWorkAvailableWith reports whether a healthy, under-cap transcode
// node satisfies eligible without creating a provisional reservation.
func (p *Planner) TranscodeWorkAvailableWith(eligible func(*Node) bool) bool {
	if p == nil || p.transcodes == nil {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.now()
	for _, node := range p.transcodes.Nodes() {
		if !node.TakesNewWork() || !p.transcodes.HasKey(node) || !p.underCap(node, now) {
			continue
		}
		if eligible == nil || eligible(node) {
			return true
		}
	}
	return false
}

// TranscodeNodeWith reports whether a healthy transcode node satisfies
// eligible, at its job cap or not: a node that may take the work once it has
// room.
func (p *Planner) TranscodeNodeWith(eligible func(*Node) bool) bool {
	if p == nil || p.transcodes == nil {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, node := range p.transcodes.Nodes() {
		if node.TakesNewWork() && p.transcodes.HasKey(node) && (eligible == nil || eligible(node)) {
			return true
		}
	}
	return false
}

// groupHealth reports, for every group label present in either pool, whether
// all of its enabled members are healthy. Pools only hold enabled nodes, so
// disabled nodes never count against a group.
func groupHealth(proxies, transcodes []*Node) map[string]bool {
	health := make(map[string]bool)
	for _, nodes := range [][]*Node{proxies, transcodes} {
		for _, n := range nodes {
			if n.Group == nil {
				continue
			}
			healthy, seen := health[*n.Group]
			if !seen {
				healthy = true
			}
			health[*n.Group] = healthy && n.Healthy
		}
	}
	return health
}

// pickNode returns the eligible node with the least load, keeping the session
// on currentURL unless a candidate's load is at least two jobs lower (the
// historical soft-affinity rule). Shared by every transcode selection, which
// differ only in their eligibility predicate.
//
// Load is the node's effective jobs of the requested kind, then its effective
// jobs of every kind (see jobLoads). Each kind of work therefore spreads evenly
// across the candidates on its own: video encodes even out between GPUs however
// many cheap remuxes either node also runs. The affinity rule compares the
// first of the two.
//
// tieBreak, when non-nil, scores candidates that are level on both; the lower
// score wins. It never overrides the job counts or the affinity rule, so a
// caller that passes nil and no kind gets exactly the historical selection.
func (p *Planner) pickNode(nodes []*Node, currentURL string, now time.Time, eligible func(*Node) bool, kind JobKind, tieBreak func(*Node) int) *Node {
	candidates := make([]*Node, 0, len(nodes))
	for _, n := range nodes {
		if eligible(n) {
			candidates = append(candidates, n)
		}
	}
	loads := p.jobLoads(candidates, kind, now)
	var best, current *Node
	for _, n := range candidates {
		if n.URL == currentURL {
			current = n
		}
		switch load := loads[n]; {
		case best == nil, load.less(loads[best]):
			best = n
		case load == loads[best] && tieBreak != nil && tieBreak(n) < tieBreak(best):
			best = n
		}
	}
	if current == nil || best == nil || current == best {
		return best
	}
	if loads[best].kind+2 <= loads[current].kind {
		return best
	}
	return current
}

// jobLoad is what transcode selection compares between nodes: effective jobs
// of the requested kind, then effective jobs of every kind.
type jobLoad struct {
	kind  int
	total int
}

func (l jobLoad) less(other jobLoad) bool {
	if l.kind != other.kind {
		return l.kind < other.kind
	}
	return l.total < other.total
}

// jobLoads computes every candidate's jobLoad once per pick.
//
// The kind count is the node's last reported jobs of that kind plus this
// planner's reservations of that kind the report does not include yet. It is
// used only when kind is set and every candidate reported its jobs by kind;
// otherwise the kind count is the total, which is the historical least-jobs
// selection. One node that cannot say (a build from before job kinds, during a
// rolling upgrade) must not read as idle next to nodes that can.
//
// Callers must hold mu.
func (p *Planner) jobLoads(candidates []*Node, kind JobKind, now time.Time) map[*Node]jobLoad {
	var reported map[*Node]map[JobKind]int
	if kind != "" {
		reported = make(map[*Node]map[JobKind]int, len(candidates))
		for _, n := range candidates {
			jobs, ok := reportedJobsByKind(n)
			if !ok {
				reported = nil
				break
			}
			reported[n] = jobs
		}
	}
	loads := make(map[*Node]jobLoad, len(candidates))
	for _, n := range candidates {
		total := p.effectiveJobs(n, now)
		load := jobLoad{kind: total, total: total}
		if reported != nil {
			load.kind = max(reported[n][kind], 0) + p.pendingTranscodeReservations(n, kind, now)
		}
		loads[n] = load
	}
	return loads
}

// pickTranscode returns the eligible transcode node with the least load of the
// requested kind (see pickNode), keeping the session on currentURL unless a
// candidate has at least two fewer such jobs (the historical soft-affinity
// rule). Candidates level on job counts are separated by the load on the
// physical GPU behind them: two pooled nodes can be two containers on one card,
// and spreading jobs across node records that share silicon does not spread the
// work.
//
// pool is the full transcode pool the candidates were drawn from; shared-GPU
// load is summed over all of it, since a job on a node this plan may not select
// still occupies the same GPU.
func (p *Planner) pickTranscode(transcodes, pool, proxies []*Node, groupHealthy map[string]bool, currentURL string, kind JobKind, estKbps int, now time.Time) *Node {
	return p.pickWithScratchGuard(transcodes, pool, currentURL, now, func(n *Node) bool {
		return admitsSession(n, currentURL) && p.transcodeEligible(n, proxies, groupHealthy, estKbps, now)
	}, kind, p.physicalGPULoadScore(pool, now))
}

// pickWithScratchGuard is pickNode with the scratch-pressure exclusion applied
// as a *soft* filter: a node whose transcode scratch volume is at or past
// scratchPressureFillPercent is skipped, unless skipping leaves no candidate at
// all, in which case the guard is ignored and the ordinary pick stands.
//
// Soft is the whole point. The guard's job is to steer sessions away from a node
// that will die mid-stream while a healthy sibling exists; it is not a license
// to refuse playback. A cluster whose scratch volumes have all filled — one shared
// NFS export, a retention setting that is too generous everywhere — would
// otherwise go from degraded to dark on a threshold nobody chose for that
// purpose. Degraded service beats no service, and the WARN below is what tells
// an operator which it is.
//
// pool is the full transcode pool the candidates were drawn from; it scopes the
// warning latch, which tracks disks rather than the narrowed candidate set.
//
// Callers must hold mu.
func (p *Planner) pickWithScratchGuard(nodes, pool []*Node, currentURL string, now time.Time, eligible func(*Node) bool, kind JobKind, tieBreak func(*Node) int) *Node {
	excluded := false
	guarded := func(n *Node) bool {
		if !eligible(n) {
			return false
		}
		if scratchPressured(n) {
			excluded = true
			return false
		}
		return true
	}
	picked := p.pickNode(nodes, currentURL, now, guarded, kind, tieBreak)
	guardDropped := false
	if picked == nil && excluded {
		// Without an exclusion the unguarded pick would return the same nil:
		// nothing was eligible in the first place.
		picked = p.pickNode(nodes, currentURL, now, eligible, kind, tieBreak)
		guardDropped = picked != nil
	}
	// Logged after the fallback decides, because what an operator needs to know
	// is whether the pressured node was actually kept out of selection.
	p.noteScratchPressure(pool, guardDropped)
	return picked
}

// noteScratchPressure logs each pooled node's transition into and out of
// scratch pressure exactly once, and separately latches the cluster-wide state
// where the guard had to give way.
//
// guardDropped reports that this pick found every eligible candidate pressured
// and admitted one anyway. It has to reach the log, because the two states the
// guard can be in are opposites for an operator: "sessions are being steered
// away from this disk" is a warning, while "sessions are landing on a disk that
// is about to fail mid-stream because nothing else is eligible" is an outage in
// progress. One invariant message asserting an exclusion cannot say which, and
// the pressure latch alone would keep asserting the exclusion long after the
// fallback started ignoring it.
//
// There is no context to log against: selection is synchronous inside
// PlanSession and friends, which take no ctx because they are called from
// several request paths and from reservation code that has none. The latch,
// not a context, is what keeps this out of the hot path's log volume — the
// eligibility check runs on every session start and every quality switch.
//
// Callers must hold mu.
func (p *Planner) noteScratchPressure(pool []*Node, guardDropped bool) {
	seen := make(map[int]struct{}, len(pool))
	for _, n := range pool {
		if n == nil {
			continue
		}
		seen[n.ID] = struct{}{}
		pressured := scratchPressured(n)
		if pressured == p.scratchPressed[n.ID] {
			continue
		}
		if pressured {
			pct, _ := scratchDiskFillPercent(n)
			attrs := []any{
				"component", "nodepool", "id", n.ID, "name", n.Name, "url", n.URL,
				"scratch_fill_pct", pct, "threshold_pct", scratchPressureFillPercent,
				"scratch_guard_dropped", guardDropped,
			}
			if guardDropped {
				slog.Warn("transcode node scratch volume nearly full, still selected because no eligible node has scratch headroom", attrs...)
			} else {
				slog.Warn("transcode node scratch volume nearly full, excluded from selection", attrs...)
			}
			p.scratchPressed[n.ID] = true
			continue
		}
		slog.Info("transcode node scratch volume recovered", "component", "nodepool",
			"id", n.ID, "name", n.Name, "url", n.URL)
		delete(p.scratchPressed, n.ID)
	}
	// A node that left the pool must not keep a latch entry: it would suppress
	// the warning if the same id came back still full.
	for id := range p.scratchPressed {
		if _, ok := seen[id]; !ok {
			delete(p.scratchPressed, id)
		}
	}
	p.noteScratchGuardDropped(guardDropped)
}

// noteScratchGuardDropped reports the transition into and out of the state where
// the scratch guard has nothing left to steer towards.
//
// It is latched separately from the per-node pressure warnings because the two
// move independently: a cluster can cross into "no headroom anywhere" long after
// its nodes' pressure transitions were logged, and without this the operator's
// only signal would be an exclusion message written before the exclusion stopped
// happening.
//
// Callers must hold mu.
func (p *Planner) noteScratchGuardDropped(dropped bool) {
	if dropped == p.scratchGuardDropped {
		return
	}
	p.scratchGuardDropped = dropped
	if dropped {
		slog.Warn("transcode scratch guard ignored: every eligible node is over the scratch threshold",
			"component", "nodepool", "threshold_pct", scratchPressureFillPercent)
		return
	}
	slog.Info("transcode scratch guard back in force: an eligible node has scratch headroom again",
		"component", "nodepool")
}

// physicalGPULoadScore precomputes, once per pick, the total effective jobs
// running on each pooled node's physical GPU group: itself plus every pooled
// node sharing at least one GPU identity with it, healthy or not, because a job
// occupies a card regardless of whether the node running it may take another. A
// node with no derived identities is a group of one.
//
// Pools only hold enabled nodes, so a node disabled while its transcodes are
// still running leaves the pool and stops counting against its group — the same
// blind spot the primary least-jobs rule already has. A draining node does not
// have it: it stays pooled, so its jobs keep counting until they finish.
//
// Job counts only. Live GPU utilization is a richer signal but a much worse
// tie-breaker: it lags a newly admitted job by a sampling interval, so a burst
// of starts would all see the same idle card.
func (p *Planner) physicalGPULoadScore(pool []*Node, now time.Time) func(*Node) int {
	jobs := make(map[*Node]int, len(pool))
	byKey := make(map[string][]*Node)
	for _, n := range pool {
		if n == nil {
			continue
		}
		jobs[n] = p.effectiveJobs(n, now)
		for _, key := range n.PhysicalGPUKeys {
			byKey[key] = append(byKey[key], n)
		}
	}

	loads := make(map[*Node]int, len(pool))
	for _, n := range pool {
		if n == nil {
			continue
		}
		total := jobs[n]
		counted := map[*Node]struct{}{n: {}}
		for _, key := range n.PhysicalGPUKeys {
			for _, peer := range byKey[key] {
				// A peer sharing several keys with n must only be counted once.
				if _, seen := counted[peer]; seen {
					continue
				}
				counted[peer] = struct{}{}
				total += jobs[peer]
			}
		}
		loads[n] = total
	}

	return func(n *Node) int {
		if load, ok := loads[n]; ok {
			return load
		}
		// A candidate the pool snapshot does not contain (a concurrent pool
		// swap) scores as its own load, which is the no-sharing answer.
		return p.effectiveJobs(n, now)
	}
}

// pickLocalEgressTranscode applies the transcode half of normal session
// admission without requiring a healthy proxy partner. The API server is the
// egress hop for this route, so unrelated proxy health and capacity must not
// suppress an otherwise healthy transcode executor. Passing nil proxies to
// transcodeEligible reduces it to exactly that: healthy, enabled, under cap,
// and group-healthy, with no proxy partner required.
func (p *Planner) pickLocalEgressTranscode(transcodes, pool []*Node, groupHealthy map[string]bool, currentURL string, kind JobKind, now time.Time) *Node {
	return p.pickWithScratchGuard(transcodes, pool, currentURL, now, func(n *Node) bool {
		return admitsSession(n, currentURL) && p.transcodeEligible(n, nil, groupHealthy, 0, now)
	}, kind, p.physicalGPULoadScore(pool, now))
}

// transcodeEligible reports whether a transcode node may take a new session:
// it must be healthy, have a key, and be under cap, and a grouped node additionally requires
// its whole group healthy and — when the group contains proxies — at least
// one of them with job and bandwidth headroom (a group's capacity is bounded
// by its proxies).
//
// Scratch-volume pressure is deliberately *not* checked here. It is a soft
// exclusion applied by pickWithScratchGuard, which can drop it when it would
// empty the candidate set; a hard predicate could not. Callers that use this
// directly (ReserveTranscodeWorkWith's non-streaming reservations) intentionally
// keep the historical behavior.
func (p *Planner) transcodeEligible(n *Node, proxies []*Node, groupHealthy map[string]bool, estKbps int, now time.Time) bool {
	return p.underCap(n, now) && p.transcodeRoutable(n, proxies, groupHealthy, estKbps, now)
}

// transcodeRoutable checks the requirements shared by new jobs and reads
// of a job the node already runs.
func (p *Planner) transcodeRoutable(n *Node, proxies []*Node, groupHealthy map[string]bool, estKbps int, now time.Time) bool {
	if !n.Healthy || !n.Enabled || !p.transcodes.HasKey(n) {
		return false
	}
	if n.Group == nil {
		return true
	}
	if !groupHealthy[*n.Group] {
		return false
	}
	groupHasProxy := false
	for _, proxy := range proxies {
		if proxy.Group == nil || *proxy.Group != *n.Group {
			continue
		}
		groupHasProxy = true
		if proxy.Healthy && proxy.Enabled && p.underCap(proxy, now) && p.underBandwidthCap(proxy, estKbps, now) {
			return true
		}
	}
	// A group without proxies pins nothing; its transcode nodes fall back
	// to global proxy selection.
	return !groupHasProxy
}

// pickProxy selects a proxy round-robin. When group is set and contains
// proxies, only that group's proxies are considered (keeping transcoded
// traffic on the group's LAN); otherwise any healthy proxy qualifies.
func (p *Planner) pickProxy(proxies []*Node, groupHealthy map[string]bool, group *string, estKbps int, now time.Time) *Node {
	var candidates []*Node
	rrKey := ""
	if group != nil {
		for _, n := range proxies {
			if n.Group != nil && *n.Group == *group && n.Healthy && n.Enabled &&
				groupHealthy[*group] && p.underCap(n, now) && p.underBandwidthCap(n, estKbps, now) {
				candidates = append(candidates, n)
			}
		}
		rrKey = *group
	}
	if len(candidates) == 0 {
		if group != nil {
			groupHasProxy := false
			for _, n := range proxies {
				if n.Group != nil && *n.Group == *group {
					groupHasProxy = true
					break
				}
			}
			// Strict pinning: a group that has proxies but none usable
			// never spills onto other LANs. (Unreachable from PlanSession
			// for transcode plans — transcodeEligible already requires a
			// usable group proxy — but enforced here for safety.)
			if groupHasProxy {
				return nil
			}
		}
		rrKey = ""
		for _, n := range proxies {
			if n.Healthy && n.Enabled && p.underCap(n, now) && p.underBandwidthCap(n, estKbps, now) {
				candidates = append(candidates, n)
			}
		}
	}
	if len(candidates) == 0 {
		return nil
	}
	idx := p.rr[rrKey] % len(candidates)
	p.rr[rrKey]++
	return candidates[idx]
}

// underCap reports whether a node can take one more job.
// A node that refused new work at its own cap is not, until its next health
// check (ReportAtCapacity).
func (p *Planner) underCap(n *Node, now time.Time) bool {
	if p.heldAtCapacity(n, now) {
		return false
	}
	return n.MaxJobs == nil || p.effectiveJobs(n, now) < *n.MaxJobs
}

// underBandwidthCap reports whether a proxy has bandwidth headroom for a
// stream of the given estimated bitrate. With an unknown bitrate (0) the
// node only needs to be below its cap.
func (p *Planner) underBandwidthCap(n *Node, estKbps int, now time.Time) bool {
	if n.MaxBandwidthKbps == nil {
		return true
	}
	egress := p.effectiveEgressKbps(n, now)
	if estKbps <= 0 {
		return egress < *n.MaxBandwidthKbps
	}
	return egress+estKbps <= *n.MaxBandwidthKbps
}

// effectiveEgressKbps is the node's health-reported egress plus the estimated
// bitrate of streams admitted within the bandwidth bridge window, which the
// rolling egress average doesn't fully reflect yet.
func (p *Planner) effectiveEgressKbps(n *Node, now time.Time) int {
	egress := n.EgressKbps
	for _, res := range p.reserved {
		if res.proxyURL != n.URL || res.kbps <= 0 {
			continue
		}
		if now.Sub(res.createdAt) >= bandwidthBridgeAge {
			continue
		}
		egress += res.kbps
	}
	return egress
}

// effectiveJobs is the node's health-reported job count plus reservations the
// health checker hasn't had a chance to observe yet.
func (p *Planner) effectiveJobs(n *Node, now time.Time) int {
	return n.ActiveJobs + p.pendingReservations(n, now, func(res *reservation) bool {
		return res.transcodeURL == n.URL || res.proxyURL == n.URL
	})
}

// pendingTranscodeReservations counts this planner's reservations of kind on
// transcode node n that its last health report does not include yet.
func (p *Planner) pendingTranscodeReservations(n *Node, kind JobKind, now time.Time) int {
	return p.pendingReservations(n, now, func(res *reservation) bool {
		return res.transcodeURL == n.URL && res.kind == kind
	})
}

func (r *reservation) workerReservation() *reservation {
	if r == nil || r.transcodeURL == "" {
		return nil
	}
	if r.worker != nil {
		return r.worker
	}
	return r
}

// pendingReservations counts the unexpired reservations on n that match and
// that n's last health report does not include yet.
func (p *Planner) pendingReservations(n *Node, now time.Time, match func(*reservation) bool) int {
	pending := 0
	for _, res := range p.reserved {
		if !match(res) {
			continue
		}
		at := res.createdAt
		if res.transcodeURL == n.URL && res.worker != nil {
			at = res.worker.createdAt
		}
		if now.Sub(at) > maxReservationAge {
			continue
		}
		if n.LastHealthCheck != nil && n.LastHealthCheck.After(at) {
			continue // a newer health report already reflects this session
		}
		pending++
	}
	return pending
}

func (p *Planner) pruneReservations(now time.Time) {
	for id, res := range p.reserved {
		if now.Sub(res.createdAt) > maxReservationAge {
			delete(p.reserved, id)
		}
	}
	p.pruneAtCapacity(now)
}
