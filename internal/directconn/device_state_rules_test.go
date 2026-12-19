package directconn

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/darthShadow/shunpike/coordination/protocol"
	"github.com/darthShadow/shunpike/coordination/server"
	"github.com/darthShadow/shunpike/engine"
)

// A replica that has not read its settings yet does not know whether direct
// connections are on. It must not answer "not enrolled" for a direct_only
// device another replica enrolled: the playback handler would then plan that
// device as a regular one and hand it a proxy URL. It either reads the store
// or reports that it cannot answer.
func TestDeviceBeforeTheFirstSettingsReadKeepsDirectOnly(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		host := newHostFixture(t, "enabled")
		defer host.cleanup()
		if _, err := host.coord.Enroll(t.Context(), EnrollRequest{UserID: 7, ProfileID: "profile-1", SessionID: testSessionID, DeviceID: "tv", NodeKey: testNodeKey(1), ConnectionPath: "direct_only"}); err != nil {
			t.Fatal(err)
		}
		if d, ok, err := host.svc.Device(t.Context(), 7, "tv"); err != nil || !ok || d.Policy != "direct_only" {
			t.Fatalf("fixture: Device on the replica that read its settings = %+v, ok %v, %v; want direct_only", d, ok, err)
		}

		// A second replica over the same store, before its first settings read.
		fresh := newLifecycleFixture(t, "enabled")
		defer fresh.cleanup()
		coord, err := NewCoordination(CoordinationConfig{Store: host.store, AuthSecret: testAuthSecret, Clock: time.Now})
		if err != nil {
			t.Fatal(err)
		}
		fresh.svc.SetCoordination(coord)
		d, ok, err := fresh.svc.Device(t.Context(), 7, "tv")
		if err == nil && (!ok || d.Policy != "direct_only") {
			t.Fatalf("Device before the first settings read = %+v, ok %v, no error; a direct_only device answered as not enrolled", d, ok)
		}
	})
}

// The path tracker's confirmations belong to the engine that published them.
// After the engine restarts, a device is not API-ready until the new engine
// confirms it, even when the new engine sees the same direct path at once.
func TestEngineRestartDropsTheOldEnginesConfirmations(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		host := newHostFixture(t, "enabled")
		defer host.cleanup()
		f := host.lifecycleFixture
		principal := host.enrollAndRegister(7, "tv", testNodeKey(1), "automatic")
		endpoint := netip.MustParseAddrPort("203.0.113.9:4000")
		setPath := func(e *lifecycleEngine) {
			e.stateMu.Lock()
			e.paths = map[protocol.NodeKey]engine.PathStatus{principal.NodeKey: {Class: engine.PathDirect, Endpoint: endpoint}}
			e.stateMu.Unlock()
		}
		setPath(f.engines[0])
		_, paths := f.svc.coordination()
		paths.setConfirmed(principal.NodeKey, true)
		if d, ok, err := f.svc.Device(t.Context(), 7, "tv"); err != nil || !ok || !d.APIReady {
			t.Fatalf("fixture: Device before the restart = %+v, ok %v, %v; want API-ready", d, ok, err)
		}

		// Port drift restarts the engine, as in the drift restart lifecycle case.
		f.engines[0].port++
		f.engines[0].changed <- struct{}{}
		synctest.Wait()
		if f.calls != 2 || len(f.engines) != 2 {
			t.Fatalf("fixture: %d engines built, want the restart to build a second", f.calls)
		}
		setPath(f.engines[1])
		if d, ok, err := f.svc.Device(t.Context(), 7, "tv"); err != nil || !ok || d.APIReady {
			t.Fatalf("Device after the engine restart = %+v, ok %v, %v; want not API-ready until the new engine confirms the device", d, ok, err)
		}
	})
}

// raceBeforeWriteStore runs before once, just before the next device write, so
// a test can land another enrollment between an Enroll's read and its write.
type raceBeforeWriteStore struct {
	CoordinationStore
	before func()
}

func (s *raceBeforeWriteStore) PutDeviceReplacing(ctx context.Context, d server.Device, replacing []byte, maxPerAccount int, now time.Time) (protocol.NodeKey, error) {
	if before := s.before; before != nil {
		s.before = nil
		before()
	}
	return s.CoordinationStore.PutDeviceReplacing(ctx, d, replacing, maxPerAccount, now) //nolint:wrapcheck // A test double passes the store's result through.
}

// registerConfirming stores the device's registration as a device engine with
// disco key disco sends it from endpoint, confirming the given peers.
func (f *hostFixture) registerConfirming(principal server.Principal, disco protocol.DiscoKey, endpoint netip.AddrPort, confirms ...protocol.Confirmation) {
	f.t.Helper()
	body, err := json.Marshal(protocol.Registration{NodeKey: principal.NodeKey, DiscoKey: disco, Endpoints: []netip.AddrPort{endpoint}, Confirmations: confirms})
	if err != nil {
		f.t.Fatal(err)
	}
	if err := f.coord.Register(f.t.Context(), principal, bytes.NewReader(body)); err != nil {
		f.t.Fatalf("Register: %v", err)
	}
	synctest.Wait()
}

// hostConfirmation is a device's confirmation of the API host engine e.
func hostConfirmation(t *testing.T, e *lifecycleEngine) protocol.Confirmation {
	t.Helper()
	reg, err := e.Registration()
	if err != nil {
		t.Fatal(err)
	}
	return protocol.Confirmation{Peer: reg.NodeKey, DiscoKey: reg.DiscoKey, Endpoint: reg.Endpoints[0]}
}

// confirmDevice makes the API host's engine see a direct path to the device and
// publish its confirmation, as its own direct pong does.
func confirmDevice(f *hostFixture, k protocol.NodeKey) {
	e := f.engines[len(f.engines)-1]
	e.stateMu.Lock()
	e.paths = map[protocol.NodeKey]engine.PathStatus{k: {Class: engine.PathDirect, Endpoint: testDeviceAddr}}
	e.stateMu.Unlock()
	_, paths := f.svc.coordination()
	paths.setConfirmed(k, true)
}

// dropEnginePeers makes the engine hold no peer, as when the leases it holds ran
// out, while the store and the peer cache still hold the devices.
func dropEnginePeers(e *lifecycleEngine) {
	e.eventsMu.Lock()
	defer e.eventsMu.Unlock()
	e.peers = nil
}

// A device's engine counts its path to the API host as direct before the host's
// engine does: the host pings each peer only every 500 ms. A request that asks
// for direct in between waits for the host's confirmation, and wakes when it is
// published, but only when the device's registration confirms this host engine
// and the engine holds the device, and for at most pathSettleBudget. Any other
// device is answered at once, as Device answers.
func TestAwaitDeviceWaitsOnlyForAPathTheDeviceConfirms(t *testing.T) {
	confirmsHost := func(h protocol.Confirmation) []protocol.Confirmation { return []protocol.Confirmation{h} }
	for _, tc := range []struct {
		name string
		// confirms is what the device's registration confirms, given the API
		// host engine's own confirmation as the device would see it.
		confirms  func(host protocol.Confirmation) []protocol.Confirmation
		confirmAt time.Duration // when the host confirms the device; 0 is never
		// dropPeer makes the engine stop holding the device, as when its lease
		// ran out there, while the store still holds it.
		dropPeer   bool
		wantReady  bool
		wantWaited time.Duration
	}{
		{"the device confirms this host engine", confirmsHost, 190 * time.Millisecond, false, true, 190 * time.Millisecond},
		{"the device confirms nothing", func(protocol.Confirmation) []protocol.Confirmation { return nil }, 190 * time.Millisecond, false, false, 0},
		{"the device confirms an earlier host engine", func(h protocol.Confirmation) []protocol.Confirmation {
			h.DiscoKey = protocol.DiscoKey{0xA3}
			return []protocol.Confirmation{h}
		}, 190 * time.Millisecond, false, false, 0},
		{"the engine does not hold the device", confirmsHost, 190 * time.Millisecond, true, false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newHostFixture(t, "enabled")
				defer f.cleanup()
				principal := f.enrollAndRegister(7, "tv", testNodeKey(1), "direct_only")
				f.registerConfirming(principal, testDeviceDisco, testDeviceAddr, tc.confirms(hostConfirmation(t, f.engines[0]))...)
				if tc.dropPeer {
					dropEnginePeers(f.engines[0])
				}
				confirmed := make(chan struct{})
				go func() {
					defer close(confirmed)
					if tc.confirmAt > 0 {
						time.Sleep(tc.confirmAt) //nolint:forbidigo // Fake time: the host's own pong lands later.
						confirmDevice(f, principal.NodeKey)
					}
				}()
				start := time.Now()
				d, ok, err := f.svc.AwaitDevice(t.Context(), 7, "tv")
				if waited := time.Since(start); err != nil || !ok || d.APIReady != tc.wantReady || waited != tc.wantWaited {
					t.Errorf("AwaitDevice = %+v, ok %v, %v after %v; want API-ready %v after %v", d, ok, err, waited, tc.wantReady, tc.wantWaited)
				}
				<-confirmed
			})
		})
	}
}

// A wait that ran out is not repeated for the same claim for pathSettleBackoff,
// so a device whose path never comes up on the API host does not pay the whole
// budget on every request. A routine re-registration of the same content is the
// same claim. A new device engine, a registration from another endpoint, a
// confirmation of the host at another endpoint, a confirmation by the host and
// the end of the backoff each let the next request wait again, and a wait the
// request itself canceled is not remembered.
func TestAwaitDeviceDoesNotRepeatAWaitThatRanOut(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newHostFixture(t, "enabled")
		defer f.cleanup()
		principal := f.enrollAndRegister(7, "tv", testNodeKey(1), "direct_only")
		host := hostConfirmation(t, f.engines[0])
		await := func(ctx context.Context, step string, want time.Duration) {
			t.Helper()
			start := time.Now()
			if _, _, err := f.svc.AwaitDevice(ctx, 7, "tv"); !errors.Is(err, ctx.Err()) {
				t.Fatalf("%s: err %v, want %v", step, err, ctx.Err())
			}
			if waited := time.Since(start); waited != want {
				t.Errorf("%s: AwaitDevice waited %v, want %v", step, waited, want)
			}
		}
		f.registerConfirming(principal, testDeviceDisco, testDeviceAddr, host)
		await(t.Context(), "first wait", pathSettleBudget)
		await(t.Context(), "same registration again", 0)
		f.registerConfirming(principal, testDeviceDisco, testDeviceAddr, host)
		await(t.Context(), "a routine re-registration of the same content", 0)

		f.registerConfirming(principal, protocol.DiscoKey{0xD2}, testDeviceAddr, host)
		await(t.Context(), "a new device engine on the same endpoint", pathSettleBudget)
		f.registerConfirming(principal, protocol.DiscoKey{0xD2}, netip.MustParseAddrPort("203.0.113.10:4000"), host)
		await(t.Context(), "a registration from another endpoint", pathSettleBudget)
		moved := host
		moved.Endpoint = netip.MustParseAddrPort("198.51.100.2:8094")
		f.registerConfirming(principal, protocol.DiscoKey{0xD2}, netip.MustParseAddrPort("203.0.113.10:4000"), moved)
		await(t.Context(), "a confirmation of the host at another endpoint", pathSettleBudget)

		_, paths := f.svc.coordination()
		paths.setConfirmed(principal.NodeKey, true)
		paths.setConfirmed(principal.NodeKey, false)
		await(t.Context(), "after the host confirmed the device once", pathSettleBudget)

		time.Sleep(pathSettleBackoff) //nolint:forbidigo // Fake time: let the backoff pass.
		await(t.Context(), "same registration after the backoff", pathSettleBudget)

		f.registerConfirming(principal, protocol.DiscoKey{0xD2}, netip.MustParseAddrPort("203.0.113.11:4000"), host)
		canceled, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		await(canceled, "a request that went away", 100*time.Millisecond)
		cancel()
		await(t.Context(), "after a canceled wait", pathSettleBudget)
	})
}

// The direct listener can get a peer's first request before the API host's
// engine has direct evidence of its own. For a peer the peer cache and the
// engine hold, it waits for that evidence instead of answering 421 at once.
func TestListenerWaitsForTheHostPathOfAHeldPeer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newHostFixture(t, "enabled")
		defer f.cleanup()
		principal := f.enrollAndRegister(7, "tv", testNodeKey(1), "automatic")
		e := f.engines[0]
		await := func(ctx context.Context, peer protocol.NodeKey, status engine.PathStatus) engine.PathStatus {
			return f.svc.awaitPeerPath(ctx, e, protocol.DiscoKey{0xA2}, f.coord.directory.Lookup, peer, status)
		}
		// The engine reports an endpoint only for a direct path.
		setPath := func(k protocol.NodeKey, class engine.PathClass) {
			status := engine.PathStatus{Class: class}
			if class == engine.PathDirect {
				status.Endpoint = testDeviceAddr
			}
			e.stateMu.Lock()
			e.paths = map[protocol.NodeKey]engine.PathStatus{k: status}
			e.stateMu.Unlock()
		}
		observe := func(name string, peer protocol.NodeKey, wantDirect bool, from, to time.Duration) {
			t.Helper()
			start := time.Now()
			got := observePeer(t.Context(), e, peer, nil, await)
			if waited := time.Since(start); got.Endpoint.IsValid() != wantDirect || waited < from || waited > to {
				t.Errorf("%s: endpoint valid %v after %v; want %v after %v to %v", name, got.Endpoint.IsValid(), waited, wantDirect, from, to)
			}
		}

		const pongAt = 90 * time.Millisecond
		go func() {
			time.Sleep(pongAt) //nolint:forbidigo // Fake time: the host's own pong lands later.
			setPath(principal.NodeKey, engine.PathDirect)
		}()
		// The engine gives no signal when a path turns direct, so the wait
		// reads it again every pathSettleRecheck.
		observe("a peer the cache and the engine hold", principal.NodeKey, true, pongAt, pongAt+pathSettleRecheck)

		stranger := testNodeKey(2)
		e.eventsMu.Lock()
		held := e.peers
		e.peers = append(slices.Clone(held), engine.Peer{NodeKey: stranger})
		e.eventsMu.Unlock()
		setPath(stranger, "none")
		observe("a peer the engine holds and the cache does not", stranger, false, 0, 0)

		setPath(principal.NodeKey, "none")
		dropEnginePeers(e)
		observe("a peer the cache holds and the engine does not", principal.NodeKey, false, 0, 0)
		e.eventsMu.Lock()
		e.peers = held
		e.eventsMu.Unlock()

		go func() {
			time.Sleep(pathSettleBudget - 10*time.Millisecond) //nolint:forbidigo // Fake time: between the last recheck and the budget.
			setPath(principal.NodeKey, engine.PathDirect)
		}()
		observe("a path that turns direct as the budget ends", principal.NodeKey, true, pathSettleBudget, pathSettleBudget)

		setPath(principal.NodeKey, "none")
		observe("a path that never turns direct", principal.NodeKey, false, pathSettleBudget, pathSettleBudget)
		observe("the same peer again", principal.NodeKey, false, 0, 0)
	})
}

// A retry joining a pending claim gets the rest of the same probe interval.
// The first caller can cancel without canceling the retry or extending its wait.
func TestAwaitDeviceSharesThePendingClaim(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newHostFixture(t, "enabled")
		defer f.cleanup()
		p := f.enrollAndRegister(7, "tv", testNodeKey(1), "direct_only")
		f.registerConfirming(p, testDeviceDisco, testDeviceAddr, hostConfirmation(t, f.engines[0]))
		start := time.Now()
		call := func(ctx context.Context) <-chan time.Duration {
			done := make(chan time.Duration, 1)
			go func() {
				d, ok, err := f.svc.AwaitDevice(ctx, 7, "tv")
				if !errors.Is(err, ctx.Err()) || ok != (ctx.Err() == nil) || d.APIReady {
					t.Errorf("unconfirmed device: ready %v, enrolled %v, err %v, request %v", d.APIReady, ok, err, ctx.Err())
				}
				done <- time.Since(start)
			}()
			synctest.Wait()
			return done
		}
		ctx, cancel := context.WithCancel(t.Context())
		first := call(ctx)
		time.Sleep(300 * time.Millisecond) //nolint:forbidigo // Fake time: the retry arrives mid-probe.
		second := call(t.Context())
		cancel()
		if got := <-first; got != 300*time.Millisecond {
			t.Errorf("canceled caller returned after %v", got)
		}
		if got := <-second; got != pathSettleBudget {
			t.Errorf("retry returned %v after first request, want %v", got, pathSettleBudget)
		}
	})
}

// Losing a peer while waiting must not recreate a miss after setDevices has
// cleared it. A re-enrollment with the same keys can confirm immediately.
func TestAwaitDeviceForgetsAnOutstandingWaitWhenThePeerLeaves(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newHostFixture(t, "enabled")
		defer f.cleanup()
		p := f.enrollAndRegister(7, "tv", testNodeKey(1), "automatic")
		f.registerConfirming(p, testDeviceDisco, testDeviceAddr, hostConfirmation(t, f.engines[0]))
		_, paths := f.svc.coordination()
		start := time.Now()
		go func() {
			time.Sleep(50 * time.Millisecond) //nolint:forbidigo // Fake time: directory drops the device mid-wait.
			paths.setDevices(nil)
		}()
		_, _, _ = f.svc.AwaitDevice(t.Context(), 7, "tv")
		if got := time.Since(start); got != 50*time.Millisecond {
			t.Errorf("departure left a wait running for %v", got)
		}
		paths.setDevices(f.coord.directory.Devices())
		timer := time.AfterFunc(20*time.Millisecond, func() { confirmDevice(f, p.NodeKey) })
		defer timer.Stop()
		if d, _, err := f.svc.AwaitDevice(t.Context(), 7, "tv"); err != nil || !d.APIReady {
			t.Errorf("the departed peer's wait suppressed the new confirmation: %v", err)
		}
	})
}

// The listener sees a pong before the host publishes its confirmation. Only
// the remaining time is available for the probe receipt. Running out of that
// shorter allowance must not suppress another request's full wait.
func TestDirectProbeSharesTheListenerBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newHostFixture(t, "enabled")
		defer f.cleanup()
		p := f.enrollAndRegister(7, "tv", testNodeKey(1), "automatic")
		e := f.engines[0]
		host := hostConfirmation(t, e)
		f.registerConfirming(p, testDeviceDisco, testDeviceAddr, host)
		lookup := f.coord.directory.Lookup
		await := func(ctx context.Context, peer protocol.NodeKey, st engine.PathStatus) engine.PathStatus {
			return f.svc.awaitPeerPath(ctx, e, host.DiscoKey, lookup, peer, st)
		}
		source := func(ctx context.Context) observedPeer {
			return observePeer(ctx, e, p.NodeKey, nil, await)
		}
		probe := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if d, ok, err := f.svc.AwaitDevice(r.Context(), 7, "tv"); err != nil || !ok || d.APIReady {
				t.Errorf("unpublished path: ready %v, enrolled %v, err %v", d.APIReady, ok, err)
			}
			if r.Context().Err() != nil {
				t.Error("settling the path canceled the probe")
			}
			w.WriteHeader(http.StatusNoContent)
		})
		go func() {
			time.Sleep(490 * time.Millisecond) //nolint:forbidigo // Fake time: the listener sees the pong in the fifth poll.
			e.stateMu.Lock()
			e.paths = map[protocol.NodeKey]engine.PathStatus{p.NodeKey: {Class: engine.PathDirect, Endpoint: testDeviceAddr}}
			e.stateMu.Unlock()
		}()
		start := time.Now()
		rr := httptest.NewRecorder()
		wrapDirect("api", source, lookup, probe).ServeHTTP(rr, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/probe", nil))
		if elapsed := time.Since(start); rr.Code != http.StatusNoContent || elapsed != pathSettleBudget {
			t.Errorf("probe returned %d after %v, want 204 after %v", rr.Code, elapsed, pathSettleBudget)
		}
		timer := time.AfterFunc(20*time.Millisecond, func() { confirmDevice(f, p.NodeKey) })
		defer timer.Stop()
		if d, _, err := f.svc.AwaitDevice(t.Context(), 7, "tv"); err != nil || !d.APIReady {
			t.Errorf("the short receipt wait put the next start into backoff: %v", err)
		}
	})
}

// A renewal can change policy without changing the node key. A Direct start
// that waits over the renewal must not carry the old proxy permission forward.
func TestAwaitDeviceUsesPolicyAfterWaiting(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newHostFixture(t, "enabled")
		defer f.cleanup()
		p := f.enrollAndRegister(7, "tv", testNodeKey(1), "automatic")
		f.registerConfirming(p, testDeviceDisco, testDeviceAddr, hostConfirmation(t, f.engines[0]))
		renew := time.AfterFunc(50*time.Millisecond, func() {
			_, err := f.coord.Enroll(t.Context(), EnrollRequest{UserID: 7, ProfileID: "profile-1", SessionID: testSessionID, DeviceID: "tv", NodeKey: p.NodeKey, ConnectionPath: "direct_only"})
			if err != nil {
				t.Errorf("renew: %v", err)
			}
		})
		defer renew.Stop()
		state, ok, err := f.svc.AwaitDevice(t.Context(), 7, "tv")
		if err != nil || !ok || state.Policy != "direct_only" {
			t.Fatalf("after renewal: policy %q, enrolled %v, err %v, want direct_only", state.Policy, ok, err)
		}
	})
}

// The store can revoke a probe's enrollment before the directory and engine
// have processed the removal. A late confirmation cannot revive that device.
func TestAwaitDeviceRejectsWithdrawalBeforeConfirmation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newHostFixture(t, "enabled")
		defer f.cleanup()
		p := f.enrollAndRegister(7, "tv", testNodeKey(1), "automatic")
		f.registerConfirming(p, testDeviceDisco, testDeviceAddr, hostConfirmation(t, f.engines[0]))
		e := f.engines[0]
		e.stateMu.Lock()
		e.paths = map[protocol.NodeKey]engine.PathStatus{p.NodeKey: {Class: engine.PathDirect, Endpoint: testDeviceAddr}}
		e.stateMu.Unlock()
		arrival := f.svc.PathGeneration(7, "tv")
		if arrival == 0 {
			t.Fatal("fixture has no arrival generation")
		}
		remove := time.AfterFunc(50*time.Millisecond, func() {
			if err := f.store.DeleteDevice(t.Context(), deviceRef(7, "tv")); err != nil {
				t.Errorf("withdraw: %v", err)
			}
			confirmDevice(f, p.NodeKey)
		})
		defer remove.Stop()
		state, ok, err := f.svc.AwaitDevice(t.Context(), 7, "tv")
		if err != nil || ok || state.APIReady {
			t.Fatalf("withdrawn peer: enrolled %v, ready %v, same generation %v, err %v", ok, state.APIReady, state.PathGeneration == arrival, err)
		}
	})
}

// Between setDevices and SetPeers the engine still admits a departed peer.
// Neither a planner nor a listener that already did its lookup may create a
// fresh timeout for the next enrollment.
func TestRemovedPeerCannotStartAWaitBeforeTheEngineCatchesUp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newHostFixture(t, "enabled")
		defer f.cleanup()
		p := f.enrollAndRegister(7, "tv", testNodeKey(1), "automatic")
		e := f.engines[0]
		host := hostConfirmation(t, e)
		f.registerConfirming(p, testDeviceDisco, testDeviceAddr, host)
		_, paths := f.svc.coordination()
		entries := f.coord.directory.Devices()
		paths.setDevices(nil)
		if !e.IsPeer(p.NodeKey) {
			t.Fatal("fixture engine no longer holds the peer")
		}
		start := time.Now()
		_, _, _ = f.svc.AwaitDevice(t.Context(), 7, "tv")
		if waited := time.Since(start); waited != 0 {
			t.Errorf("planner waited %v after peer removal", waited)
		}
		start = time.Now()
		f.svc.awaitPeerPath(t.Context(), e, host.DiscoKey, f.coord.directory.Lookup, p.NodeKey, e.Path(p.NodeKey))
		if waited := time.Since(start); waited != 0 {
			t.Errorf("listener waited %v after peer removal", waited)
		}
		paths.setDevices(entries)
		confirm := time.AfterFunc(20*time.Millisecond, func() { confirmDevice(f, p.NodeKey) })
		defer confirm.Stop()
		if d, _, err := f.svc.AwaitDevice(t.Context(), 7, "tv"); err != nil || !d.APIReady {
			t.Errorf("new enrollment inherited backoff: %v", err)
		}
	})
}
