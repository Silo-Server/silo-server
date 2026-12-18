package directconn

import (
	"context"
	"net/netip"
	"strings"
	"time"

	"github.com/darthShadow/shunpike/coordination/protocol"
	"github.com/darthShadow/shunpike/coordination/server"
	"github.com/darthShadow/shunpike/engine"
)

// A device's engine counts its path to the API host as direct once its own
// ping gets a direct pong back. The API host counts the same path as direct only
// once its own ping does, and its engine pings each peer every 500 ms, so the
// host's view can trail the device's by up to one probe period plus the round
// trip. A device that asks for the direct transport in that window would be
// planned as regular, or get 421 on its first media request, although the path
// works. These waits close the window.
const (
	// pathSettleBudget bounds a wait: one probe period of the engine (500 ms)
	// plus headroom for the round trip and the store write that publishes the
	// host's confirmation. The engine probes 32 peers at a time with a 500 ms
	// timeout, so on a host with more peers that do not answer a round takes
	// longer, and a wait can run out before the host's ping reaches the device;
	// the request is then answered as it was before these waits.
	pathSettleBudget = 750 * time.Millisecond
	// pathSettleRecheck is how often a wait reads the engine again between the
	// wakes a published confirmation gives it.
	pathSettleRecheck = 100 * time.Millisecond
	// pathSettleBackoff is how long a wait that ran out is not repeated for the
	// same claim. A registration can claim the path for as long as the device's
	// own pongs keep arriving, and each request would otherwise pay the whole
	// budget again.
	pathSettleBackoff = 30 * time.Second
)

// settleKey names what a wait waited for, so a wait that ran out suppresses
// only waits for the same claim against the same host engine. The claim is what
// the device registered: its endpoints and, for the planner, the endpoint of the
// host its confirmation names. The listener's claim is the peer cache entry's
// endpoints. A registration whose content changes, as when the device's network
// or its view of the host changes, is a new claim; a routine re-registration of
// the same content is not. The key holds no expiry: the Redis store rebases a
// registration's presence expiry on every read.
type settleKey struct {
	device      protocol.NodeKey
	deviceDisco protocol.DiscoKey
	hostDisco   protocol.DiscoKey
	claim       string
	listener    bool
}

// claimOf joins a device's registered endpoints and, when set, the endpoint of
// the host its confirmation names.
func claimOf(endpoints []netip.AddrPort, host netip.AddrPort) string {
	var b strings.Builder
	for _, ep := range endpoints {
		b.WriteString(ep.String())
		b.WriteByte(',')
	}
	if host.IsValid() {
		b.WriteString("host=")
		b.WriteString(host.String())
	}
	return b.String()
}

// Each claim has one probe deadline and one poller. The requests themselves
// read the ticker, so canceling the first caller needs no worker handoff.
type pathWait struct {
	until   time.Time
	recheck *time.Ticker
	done    chan struct{}
	users   int
}

type settleEntry struct {
	wait       *pathWait
	retryAfter time.Time // only set for a completed miss
}

// beginSettle atomically checks backoff and joins or opens a wait. Only the
// claims of this device need inspection, even on a busy host.
func (t *pathTracker) beginSettle(key settleKey) *pathWait {
	t.mu.Lock()
	defer t.mu.Unlock()
	claims := t.settles[key.device]
	if claims == nil {
		claims = make(map[settleKey]settleEntry)
		t.settles[key.device] = claims
	}
	now := t.clock()
	if entry, ok := claims[key]; ok {
		if entry.wait != nil {
			entry.wait.users++
			return entry.wait
		}
		if now.Before(entry.retryAfter) {
			return nil
		}
	}
	for k, entry := range claims {
		if entry.wait == nil && !now.Before(entry.retryAfter) {
			delete(claims, k)
		}
	}
	w := &pathWait{until: time.Now().Add(pathSettleBudget), recheck: time.NewTicker(pathSettleRecheck), done: make(chan struct{}), users: 1}
	claims[key] = settleEntry{wait: w}
	return w
}

// finishSettle retires the wait on success, timeout or the last cancellation.
// A publisher or a peer change may already have retired it. An old timeout
// must never put a newly confirmed or re-enrolled device into backoff.
func (t *pathTracker) finishSettle(key settleKey, w *pathWait, outcome settleOutcome) {
	t.mu.Lock()
	defer t.mu.Unlock()
	claims := t.settles[key.device]
	if claims[key].wait != w {
		return
	}
	w.users--
	if (outcome == settleCanceled || outcome == settleLimited) && w.users > 0 {
		return
	}
	w.recheck.Stop()
	close(w.done)
	if outcome == settleRanOut {
		claims[key] = settleEntry{retryAfter: t.clock().Add(pathSettleBackoff)}
		return
	}
	delete(claims, key)
	if len(claims) == 0 {
		delete(t.settles, key.device)
	}
}

func (t *pathTracker) forgetSettlesLocked(k protocol.NodeKey) {
	for _, entry := range t.settles[k] {
		if w := entry.wait; w != nil {
			w.recheck.Stop()
			close(w.done)
		}
	}
	delete(t.settles, k)
}

type settleOutcome string

const (
	settleReady    settleOutcome = "ready"
	settleRanOut   settleOutcome = "timed_out"
	settleCanceled settleOutcome = "canceled"
	settleRetired  settleOutcome = "retired"
	settleLimited  settleOutcome = "request_budget_exhausted"
)

// A direct probe can reach both the listener and the receipt check. Carry
// the end of the listener's budget without putting a deadline on the stream.
type settleDeadlineKey struct{}

// settle checks again after joining, on a shared tick, and when the wait
// ends. Every caller reads its own current path and policy, even if a
// different caller saw the change. No engine call holds the tracker lock.
func settle[T any](ctx context.Context, s *Service, paths *pathTracker, key settleKey, initial T, check func() (T, bool)) T {
	start := time.Now()
	if ctx.Err() != nil {
		return initial
	}
	w := paths.beginSettle(key)
	if w == nil {
		return initial
	}
	outcome := settleCanceled
	defer func() {
		paths.finishSettle(key, w, outcome)
		s.logSettle(ctx, key.listener, time.Since(start), outcome)
	}()
	until := w.until
	limit, limited := ctx.Value(settleDeadlineKey{}).(time.Time)
	if limited && limit.Before(until) {
		until = limit
	}
	budget := time.NewTimer(time.Until(until))
	defer budget.Stop()
	for {
		got, ready := check()
		if ready {
			outcome = settleReady
			return got
		}
		select {
		case <-ctx.Done():
			return got
		case <-w.recheck.C:
			continue
		case <-w.done:
			outcome = settleRetired
		case <-budget.C:
			// A receipt with only part of a budget left cannot declare
			// a miss for another request that still has time to wait.
			switch {
			case ctx.Err() != nil:
				outcome = settleCanceled
			case until.Before(w.until):
				outcome = settleLimited
			default:
				outcome = settleRanOut
			}
		}
		got, ready = check()
		if ready {
			outcome = settleReady
		}
		return got
	}
}

// AwaitDevice implements DirectState. It answers as Device does, except when the
// device's own registration says it holds a direct path to this replica's engine
// that the engine has not confirmed yet: then it waits up to pathSettleBudget for
// the engine's confirmation. It reads the store once.
func (s *Service) AwaitDevice(ctx context.Context, userID int, deviceID string) (DeviceDirect, bool, error) {
	device, out, ok, err := s.device(ctx, userID, deviceID)
	if err != nil || !ok || out.APIReady {
		return out, ok, err
	}
	_, paths := s.coordination()
	key, expected := s.expectsPath(device)
	if !expected {
		return out, true, nil
	}
	out = settle(ctx, s, paths, key, out, func() (DeviceDirect, bool) {
		d := s.deviceDirect(device, paths)
		return d, d.APIReady
	})
	return out, true, nil
}

// expectsPath reports whether a device's registration says it has a direct path
// to this replica's engine: the registration confirms the engine's node key and
// disco key, and the engine holds the device as a peer. The store gives a
// registration only while its presence lasts. It returns the key a wait for that
// claim is remembered under. A replica that does not run the engine expects
// nothing; it never serves the direct path.
func (s *Service) expectsPath(device server.Device) (settleKey, bool) {
	reg := device.Registration
	if reg == nil || len(reg.Confirmations) == 0 {
		return settleKey{}, false
	}
	l := s.lifecycle
	l.mu.Lock()
	e := l.current
	l.mu.Unlock()
	if e == nil || !e.IsPeer(device.NodeKey) {
		return settleKey{}, false
	}
	// Registration would copy endpoints and sort every peer's confirmation.
	node, disco := e.PublicKey(), e.DiscoKey()
	for _, c := range reg.Confirmations {
		if c.Peer == node && c.DiscoKey == disco {
			return settleKey{device: device.NodeKey, deviceDisco: reg.DiscoKey, hostDisco: disco, claim: claimOf(reg.Endpoints, c.Endpoint)}, true
		}
	}
	return settleKey{}, false
}

// pathReader is the part of an engine the listener's wait reads.
type pathReader interface {
	Path(protocol.NodeKey) engine.PathStatus
	IsPeer(protocol.NodeKey) bool
}

// awaitPeerPath is the direct listener's wait. A request from a peer reached the
// listener over the direct path, so the path works, but the engine has no direct
// evidence of its own yet. When the peer cache holds the peer and the engine
// holds it as a peer, it waits up to pathSettleBudget for the engine's path to
// turn direct, and returns the path it read last. hostDisco is the engine's own
// disco key.
func (s *Service) awaitPeerPath(ctx context.Context, e pathReader, hostDisco protocol.DiscoKey, lookup func(context.Context, protocol.NodeKey) (server.PeerEntry, bool), peer protocol.NodeKey, status engine.PathStatus) engine.PathStatus {
	_, paths := s.coordination()
	if paths == nil {
		return status
	}
	entry, held := lookup(ctx, peer)
	if !held || !e.IsPeer(peer) {
		return status
	}
	key := settleKey{device: peer, deviceDisco: entry.DiscoKey, hostDisco: hostDisco, claim: claimOf(entry.Endpoints, netip.AddrPort{}), listener: true}
	return settle(ctx, s, paths, key, status, func() (engine.PathStatus, bool) {
		st := e.Path(peer)
		return st, st.Class == engine.PathDirect
	})
}

// logSettle records one wait at Debug: where it ran, how long it took and how it
// ended. It names no device or account.
func (s *Service) logSettle(ctx context.Context, listener bool, waited time.Duration, outcome settleOutcome) {
	where := "plan"
	if listener {
		where = "listener"
	}
	s.cfg.Logger.DebugContext(ctx, "direct connections: waited for the API host's direct path", "component", "directconn",
		"wait", where, "waited_ms", waited.Milliseconds(), "outcome", string(outcome))
}
