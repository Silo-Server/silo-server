package directconn

import (
	"bytes"
	"encoding/json"
	"net/netip"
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

// registerConfirming stores the device's registration as a device engine with
// disco key disco sends it from endpoint, confirming the given peers.
func (f *hostFixture) registerConfirming(principal server.Principal, disco protocol.DiscoKey, endpoint netip.AddrPort, confirms ...protocol.Confirmation) {
	f.t.Helper()
	reg := protocol.Registration{NodeKey: principal.NodeKey, DiscoKey: disco, Confirmations: confirms}
	if endpoint.IsValid() {
		reg.Endpoints = []netip.AddrPort{endpoint}
	}
	body, err := json.Marshal(reg)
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

// On cold start the playback request can beat the registration carrying the
// device's first pong. A Direct-only player cannot use a regular plan then.
func TestAwaitDeviceWaitsForHostConfirmation(t *testing.T) {
	const confirmAt = 190 * time.Millisecond
	confirmsHost := func(h protocol.Confirmation) []protocol.Confirmation { return []protocol.Confirmation{h} }
	earlierHost := func(h protocol.Confirmation) []protocol.Confirmation {
		h.DiscoKey = protocol.DiscoKey{0xA3}
		return []protocol.Confirmation{h}
	}
	for _, tc := range []struct {
		name, policy string
		endpoint     netip.AddrPort
		confirms     func(host protocol.Confirmation) []protocol.Confirmation
		dropPeer     bool
		wantWait     time.Duration
	}{
		{"the device confirms this host engine", "automatic", testDeviceAddr, confirmsHost, false, confirmAt},
		{"Automatic can fall back before the first confirmation", "automatic", testDeviceAddr, nil, false, 0},
		{"Direct only starts before the first confirmation", "direct_only", testDeviceAddr, nil, false, confirmAt},
		{"Direct only without endpoints", "direct_only", netip.AddrPort{}, nil, false, 0},
		{"Direct only without a peer", "direct_only", testDeviceAddr, nil, true, 0},
		{"the device confirms an earlier host engine", "direct_only", testDeviceAddr, earlierHost, false, 0},
		{"the engine does not hold the device", "direct_only", testDeviceAddr, confirmsHost, true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newHostFixture(t, "enabled")
				defer f.cleanup()
				principal := f.enrollAndRegister(7, "tv", testNodeKey(1), tc.policy)
				var confirms []protocol.Confirmation
				if tc.confirms != nil {
					confirms = tc.confirms(hostConfirmation(t, f.engines[0]))
				}
				f.registerConfirming(principal, testDeviceDisco, tc.endpoint, confirms...)
				if tc.dropPeer {
					dropEnginePeers(f.engines[0])
				}
				confirmed := make(chan struct{})
				go func() {
					defer close(confirmed)
					time.Sleep(confirmAt) //nolint:forbidigo // Fake time: the host's own pong lands later.
					confirmDevice(f, principal.NodeKey)
				}()
				start := time.Now()
				d, ok, err := f.svc.AwaitDevice(t.Context(), 7, "tv")
				wantReady := tc.wantWait == confirmAt
				if waited := time.Since(start); err != nil || !ok || d.APIReady != wantReady || waited != tc.wantWait {
					t.Errorf("AwaitDevice = %+v, ok %v, %v after %v; want API-ready %v after %v", d, ok, err, waited, wantReady, tc.wantWait)
				}
				<-confirmed
			})
		})
	}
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
