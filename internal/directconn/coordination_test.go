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
)

var (
	testDeviceDisco = protocol.DiscoKey{0xD1}
	testDeviceAddr  = netip.MustParseAddrPort("203.0.113.9:4000")
)

// hostFixture is a started lifecycle fixture with a real coordination service
// over the memory store, all on synctest time.
type hostFixture struct {
	*lifecycleFixture
	coord *Coordination
	store CoordinationStore
}

func newHostFixture(t *testing.T, name string) *hostFixture {
	t.Helper()
	f := newLifecycleFixture(t, name)
	store := newMemoryStore()
	coord, err := NewCoordination(CoordinationConfig{Store: store, AuthSecret: testAuthSecret, Clock: time.Now})
	if err != nil {
		t.Fatal(err)
	}
	f.svc.SetCoordination(coord)
	f.apply()
	return &hostFixture{lifecycleFixture: f, coord: coord, store: store}
}

// enrollAndRegister enrolls a device and stores its registration, as a client
// does, and returns the principal its ticket names.
func (f *hostFixture) enrollAndRegister(uid int, device string, key protocol.NodeKey, path string) server.Principal {
	f.t.Helper()
	enrollment, err := f.coord.Enroll(f.t.Context(), EnrollRequest{UserID: uid, ProfileID: "profile-1", SessionID: testSessionID, DeviceID: device, NodeKey: key, ConnectionPath: path})
	if err != nil {
		f.t.Fatal(err)
	}
	principal, _, err := f.coord.Authorize(f.t.Context(), enrollment.Ticket)
	if err != nil {
		f.t.Fatal(err)
	}
	f.register(principal)
	return principal
}

func (f *hostFixture) register(principal server.Principal) {
	f.t.Helper()
	body, err := json.Marshal(protocol.Registration{NodeKey: principal.NodeKey, DiscoKey: testDeviceDisco, Endpoints: []netip.AddrPort{testDeviceAddr}})
	if err != nil {
		f.t.Fatal(err)
	}
	if err := f.coord.Register(f.t.Context(), principal, bytes.NewReader(body)); err != nil {
		f.t.Fatalf("Register: %v", err)
	}
	synctest.Wait()
}

func (f *hostFixture) netmap(principal server.Principal, version string) protocol.Netmap {
	f.t.Helper()
	m, err := f.coord.Netmap(f.t.Context(), principal, version)
	if err != nil {
		f.t.Fatalf("Netmap: %v", err)
	}
	return m
}

// apiHost returns the "api" host of a netmap.
func apiHost(t *testing.T, m protocol.Netmap) protocol.Host {
	t.Helper()
	for _, h := range m.Hosts {
		if h.Label == CapabilityHostID {
			return h
		}
	}
	t.Fatalf("netmap has no api host: %+v", m)
	return protocol.Host{}
}

// A confirmation lives 90 s in the store and an unchanged pong fires no event, so
// the 30 s tick renews it.
func TestConfirmationRenewal(t *testing.T) {
	confirmation := protocol.Confirmation{Peer: testNodeKey(1), DiscoKey: testDeviceDisco, Endpoint: testDeviceAddr}
	confirmed := func(t *testing.T, f *hostFixture) protocol.Registration {
		t.Helper()
		reg, _ := f.engines[0].Registration()
		reg.Confirmations = []protocol.Confirmation{confirmation}
		f.engines[0].setRegistration(reg, true)
		synctest.Wait()
		return reg
	}
	t.Run("renewed across four periods", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			f := newHostFixture(t, "enabled")
			defer f.cleanup()
			principal := f.enrollAndRegister(7, "tv", testNodeKey(1), "automatic")
			confirmed(t, f)
			first := f.netmap(principal, "")
			if apiHost(t, first).Confirmation == nil {
				t.Fatal("the netmap lacks the API confirmation after the engine reported it")
			}
			for step := 1; step <= 12; step++ {
				time.Sleep(30 * time.Second) //nolint:forbidigo // Advance virtual time one renewal step.
				synctest.Wait()
				f.register(principal) // the client re-registers on its own timer
				m := f.netmap(principal, "")
				if apiHost(t, m).Confirmation == nil || m.Version != first.Version {
					t.Fatalf("after %d s: confirmation=%v version=%q, want kept and %q", step*30, apiHost(t, m).Confirmation, m.Version, first.Version)
				}
			}
		})
	})
	t.Run("dropped confirmation without an event lapses after its last renewal", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			f := newHostFixture(t, "enabled")
			defer f.cleanup()
			principal := f.enrollAndRegister(7, "tv", testNodeKey(1), "automatic")
			reg := confirmed(t, f)
			reg.Confirmations = nil
			f.engines[0].setRegistration(reg, false)
			// Renewals stop, and the stored copy goes 90 s after the last one: the
			// set at engine start of the confirmation, at 0 s.
			for _, at := range []time.Duration{60 * time.Second, 89 * time.Second} {
				time.Sleep(at - time.Since(f.start)) //nolint:forbidigo // Advance virtual time.
				synctest.Wait()
				f.register(principal)
				if apiHost(t, f.netmap(principal, "")).Confirmation == nil {
					t.Fatalf("confirmation gone at %v, before 90 s", at)
				}
			}
			time.Sleep(2 * time.Second) //nolint:forbidigo // Cross 90 s.
			synctest.Wait()
			f.register(principal)
			if apiHost(t, f.netmap(principal, "")).Confirmation != nil {
				t.Fatal("confirmation still present after 90 s without a renewal")
			}
		})
	})
}

func TestPeerCacheRevocation(t *testing.T) {
	setup := func(t *testing.T) (*hostFixture, server.Principal) {
		f := newHostFixture(t, "enabled")
		principal := f.enrollAndRegister(7, "tv", testNodeKey(1), "automatic")
		if !f.svc.IsPeer(principal.NodeKey) {
			t.Fatal("a registered device is not an engine peer")
		}
		return f, principal
	}
	t.Run("another replica withdraws", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			f, principal := setup(t)
			defer f.cleanup()
			// The store changes without this replica's cache hearing of it.
			if err := f.store.DeleteDevice(t.Context(), principal.Ref); err != nil {
				t.Fatal(err)
			}
			time.Sleep(10*time.Second + time.Second) //nolint:forbidigo // One Directory refresh.
			synctest.Wait()
			if f.svc.IsPeer(principal.NodeKey) {
				t.Fatal("a withdrawn device is still an engine peer after one Directory refresh")
			}
		})
	})
	t.Run("this replica withdraws", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			f, principal := setup(t)
			defer f.cleanup()
			if err := f.coord.Withdraw(t.Context(), 7, "tv"); err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
			if f.svc.IsPeer(principal.NodeKey) {
				t.Fatal("a withdrawn device is still an engine peer")
			}
		})
	})
}
