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

// wakeFor returns a channel that closes when the host next publishes its
// confirmation of device k.
func (t *pathTracker) wakeFor(k protocol.NodeKey) <-chan struct{} {
	t.mu.Lock()
	defer t.mu.Unlock()
	ch, ok := t.wakes[k]
	if !ok {
		ch = make(chan struct{})
		t.wakes[k] = ch
	}
	return ch
}

// wakeLocked wakes every wait for device k.
func (t *pathTracker) wakeLocked(k protocol.NodeKey) {
	if ch, ok := t.wakes[k]; ok {
		close(ch)
		delete(t.wakes, k)
	}
}

// recentlyMissed reports whether a wait for key ran out less than
// pathSettleBackoff ago.
func (t *pathTracker) recentlyMissed(key settleKey) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	at, ok := t.missed[key]
	return ok && t.clock().Sub(at) < pathSettleBackoff
}

// noteRanOut records a wait for key that ran out, and drops misses old enough
// to have no effect.
func (t *pathTracker) noteRanOut(key settleKey) {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.clock()
	for k, at := range t.missed {
		if now.Sub(at) >= pathSettleBackoff {
			delete(t.missed, k)
		}
	}
	t.missed[key] = now
}

// forgetMissedLocked drops every miss of device k: the host now confirms it.
func (t *pathTracker) forgetMissedLocked(k protocol.NodeKey) {
	for key := range t.missed {
		if key.device == k {
			delete(t.missed, key)
		}
	}
}

type settleOutcome string

const (
	settleReady    settleOutcome = "ready"
	settleRanOut   settleOutcome = "timed_out"
	settleCanceled settleOutcome = "canceled"
)

// settle reads check until it reports ready, for at most pathSettleBudget: at
// once, at each confirmation of device k the host publishes, every
// pathSettleRecheck, and once more when the budget ends. It returns the last
// value check gave and how the wait ended.
func settle[T any](ctx context.Context, paths *pathTracker, k protocol.NodeKey, check func() (T, bool)) (T, settleOutcome) {
	budget := time.NewTimer(pathSettleBudget)
	defer budget.Stop()
	recheck := time.NewTicker(pathSettleRecheck)
	defer recheck.Stop()
	for {
		wake := paths.wakeFor(k)
		got, ready := check()
		if ready {
			return got, settleReady
		}
		select {
		case <-ctx.Done():
			return got, settleCanceled
		case <-budget.C:
			got, ready = check()
			if ready {
				return got, settleReady
			}
			return got, settleRanOut
		case <-wake:
		case <-recheck.C:
		}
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
	if !expected || paths.recentlyMissed(key) {
		return out, true, nil
	}
	start := time.Now()
	out, outcome := settle(ctx, paths, device.NodeKey, func() (DeviceDirect, bool) {
		d := s.deviceDirect(device, paths)
		return d, d.APIReady
	})
	if outcome == settleRanOut {
		paths.noteRanOut(key)
	}
	s.logSettle(ctx, "plan", time.Since(start), outcome)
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
	if reg == nil {
		return settleKey{}, false
	}
	l := s.lifecycle
	l.mu.Lock()
	e := l.current
	l.mu.Unlock()
	if e == nil || !e.IsPeer(device.NodeKey) {
		return settleKey{}, false
	}
	host, err := e.Registration()
	if err != nil {
		return settleKey{}, false
	}
	for _, c := range reg.Confirmations {
		if c.Peer == host.NodeKey && c.DiscoKey == host.DiscoKey {
			return settleKey{device: device.NodeKey, deviceDisco: reg.DiscoKey, hostDisco: host.DiscoKey, claim: claimOf(reg.Endpoints, c.Endpoint)}, true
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
	if paths.recentlyMissed(key) {
		return status
	}
	start := time.Now()
	status, outcome := settle(ctx, paths, peer, func() (engine.PathStatus, bool) {
		st := e.Path(peer)
		return st, st.Class == engine.PathDirect
	})
	if outcome == settleRanOut {
		paths.noteRanOut(key)
	}
	s.logSettle(ctx, "listener", time.Since(start), outcome)
	return status
}

// logSettle records one wait at Debug: where it ran, how long it took and how it
// ended. It names no device or account.
func (s *Service) logSettle(ctx context.Context, where string, waited time.Duration, outcome settleOutcome) {
	s.cfg.Logger.DebugContext(ctx, "direct connections: waited for the API host's direct path", "component", "directconn",
		"wait", where, "waited_ms", waited.Milliseconds(), "outcome", string(outcome))
}
