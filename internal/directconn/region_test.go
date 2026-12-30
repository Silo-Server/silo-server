package directconn

import (
	"bufio"
	"bytes"
	"encoding/json"
	"log/slog"
	"net"
	"net/netip"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/darthShadow/shunpike/coordination/protocol"
	"github.com/darthShadow/shunpike/coordination/server"
	"tailscale.com/derp"
	"tailscale.com/types/key"
)

// regionDevice is a device with a real node key, enrolled; register loads it into
// the peer cache so the region admits its stream.
type regionDevice struct {
	priv      key.NodePrivate
	nodeKey   protocol.NodeKey
	principal server.Principal
}

func newRegionDevice(t *testing.T, c *Coordination, device string) regionDevice {
	t.Helper()
	return newRegionDeviceFor(t, c, 7, device)
}

// newRegionDeviceFor enrolls the device on the account userID.
func newRegionDeviceFor(t *testing.T, c *Coordination, userID int, device string) regionDevice {
	t.Helper()
	priv := key.NewNode()
	d := regionDevice{priv: priv}
	priv.Public().AppendTo(d.nodeKey[:0])
	enrollment, err := c.Enroll(t.Context(), EnrollRequest{UserID: userID, ProfileID: "profile-1", SessionID: testSessionID, DeviceID: device, NodeKey: d.nodeKey, ConnectionPath: "automatic"})
	if err != nil {
		t.Fatal(err)
	}
	if d.principal, _, err = c.Authorize(t.Context(), enrollment.Ticket); err != nil {
		t.Fatal(err)
	}
	return d
}

// register stores the device's registration, which also loads it into the peer
// cache the region admits from.
func (d regionDevice) register(t *testing.T, c *Coordination) {
	t.Helper()
	body, err := json.Marshal(protocol.Registration{NodeKey: d.nodeKey, DiscoKey: protocol.DiscoKey{0xD1}, Endpoints: []netip.AddrPort{netip.MustParseAddrPort("203.0.113.9:4000")}})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Register(t.Context(), d.principal, bytes.NewReader(body)); err != nil {
		t.Fatal(err)
	}
}

// connect opens the device's stream and returns a channel that receives the
// error that ends it.
func (d regionDevice) connect(t *testing.T, c *Coordination, principal server.Principal) <-chan error {
	t.Helper()
	_, closed := d.connectClient(t, c, principal)
	return closed
}

// connectClient is connect that also returns the DERP client, so a test can send
// frames on the stream.
func (d regionDevice) connectClient(t *testing.T, c *Coordination, principal server.Principal) (*derp.Client, <-chan error) {
	t.Helper()
	a, b := net.Pipe()
	t.Cleanup(func() { _ = a.Close() })
	go func() { _ = c.ServeRegion(t.Context(), b, principal) }()
	client, err := derp.NewClient(d.priv, a, bufio.NewReadWriter(bufio.NewReader(a), bufio.NewWriter(a)), t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.Recv(); err != nil {
		t.Fatal(err)
	}
	return client, clientClosed(client)
}

// clientClosed reads the client until its stream ends and returns a channel that
// receives the error that ended it.
func clientClosed(client *derp.Client) <-chan error {
	closed := make(chan error, 1)
	go func() {
		for {
			if _, err := client.Recv(); err != nil {
				closed <- err
				return
			}
		}
	}()
	return closed
}

// TestRegionConnection: a held stream ends at the ticket's expiry and when the
// entry is withdrawn. The module's own tests cover the key check, replacement
// and the envelope.
func TestRegionConnection(t *testing.T) {
	// offset moves the service clock forward, so a ticket's remaining life can
	// be cut to a few hundred milliseconds of real time.
	var offset atomic.Int64
	clock := func() time.Time { return time.Now().Add(time.Duration(offset.Load())) }
	newCoord := func(t *testing.T) *Coordination {
		c, err := NewCoordination(CoordinationConfig{Store: newMemoryStore(), AuthSecret: testAuthSecret, Clock: clock})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Close() })
		return c
	}
	waitClosed := func(t *testing.T, closed <-chan error, within time.Duration) time.Time {
		t.Helper()
		select {
		case <-closed:
			return time.Now()
		case <-time.After(within):
			t.Fatal("the stream is still open")
			return time.Time{}
		}
	}

	t.Run("closes at the ticket's expiry", func(t *testing.T) {
		offset.Store(0)
		c := newCoord(t)
		d := newRegionDevice(t, c, "tv")
		offset.Store(int64(time.Until(d.principal.Expires) - 400*time.Millisecond))
		d.register(t, c)
		closed := d.connect(t, c, d.principal)
		if at := waitClosed(t, closed, 3*time.Second); at.Before(clockToWall(d.principal.Expires, offset.Load())) {
			t.Fatal("the stream closed before the ticket's expiry")
		}
	})

	t.Run("closes when the entry is withdrawn", func(t *testing.T) {
		offset.Store(0)
		c := newCoord(t)
		d := newRegionDevice(t, c, "tv")
		d.register(t, c)
		closed := d.connect(t, c, d.principal)
		if err := c.Withdraw(t.Context(), 7, "tv"); err != nil {
			t.Fatal(err)
		}
		waitClosed(t, closed, 3*time.Second)
	})

	t.Run("refuses a principal whose entry is gone", func(t *testing.T) {
		offset.Store(0)
		c := newCoord(t)
		d := newRegionDevice(t, c, "tv")
		if err := c.Withdraw(t.Context(), 7, "tv"); err != nil {
			t.Fatal(err)
		}
		a, b := net.Pipe()
		defer func() { _ = a.Close() }()
		if err := c.ServeRegion(t.Context(), b, d.principal); err == nil {
			t.Fatal("ServeRegion accepted a principal with no entry")
		}
	})
}

// startReplica attaches a coordination service to a lifecycle fixture, as the
// replica that runs the engine, and returns it. The caller defers the cleanup.
func startReplica(t *testing.T, store CoordinationStore, logger *slog.Logger) (*lifecycleFixture, *Coordination) {
	t.Helper()
	f := newLifecycleFixture(t, "enabled")
	coord, err := NewCoordination(CoordinationConfig{Store: store, AuthSecret: testAuthSecret, Clock: time.Now, Logger: logger})
	if err != nil {
		t.Fatal(err)
	}
	f.svc.SetCoordination(coord)
	return f, coord
}

// TestRegionStreamEndsWhenAnotherReplicaWithdraws: a revocation handled on a
// replica that holds no stream reaches the engine replica through the store, and
// the stream closes when the peer cache's next refresh drops the device.
func TestRegionStreamEndsWhenAnotherReplicaWithdraws(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := newMemoryStore()
		f, replica := startReplica(t, store, nil)
		defer f.cleanup()
		defer func() { _ = replica.Close() }()
		other, err := NewCoordination(CoordinationConfig{Store: store, AuthSecret: testAuthSecret, Clock: time.Now})
		if err != nil {
			t.Fatal(err)
		}
		d := newRegionDevice(t, replica, "tv")
		d.register(t, replica)
		closed := d.connect(t, replica, d.principal)
		synctest.Wait()
		if err := other.Withdraw(t.Context(), 7, "tv"); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		select {
		case <-closed:
			t.Fatal("the stream closed before the engine replica's peer cache refreshed")
		default:
		}
		time.Sleep(11 * time.Second) //nolint:forbidigo // Runs in a synctest bubble: fake time moves the cache refresh (10 s).
		synctest.Wait()
		select {
		case <-closed:
		default:
			t.Fatal("the stream is still open after the peer cache dropped the device")
		}
	})
}

// clockToWall is the wall-clock time at which a service clock that runs offset
// ahead reaches t.
func clockToWall(t time.Time, offset int64) time.Time { return t.Add(-time.Duration(offset)) }
