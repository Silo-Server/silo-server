package directconn

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/darthShadow/shunpike/engine"
	"github.com/darthShadow/shunpike/engine/peerhttp3"
	"github.com/redis/go-redis/v9"

	"github.com/Silo-Server/silo-server/internal/cache"
	"github.com/Silo-Server/silo-server/internal/tuning"
)

// rigPacketConn records what reaches the engine's socket.
type rigPacketConn struct {
	net.PacketConn
	reads    chan []byte
	writes   atomic.Int32
	segments atomic.Int32
}

func (c *rigPacketConn) ReadFrom(b []byte) (int, net.Addr, error) {
	p, ok := <-c.reads
	if !ok {
		return 0, nil, net.ErrClosed
	}
	return copy(b, p), &net.UDPAddr{}, nil
}

func (c *rigPacketConn) WriteTo(b []byte, _ net.Addr) (int, error) {
	c.writes.Add(1)
	return len(b), nil
}

func (c *rigPacketConn) WriteSegments(b []byte, _ net.Addr, _ uint16) (int, error) {
	c.segments.Add(1)
	return len(b), nil
}
func (c *rigPacketConn) SupportsGSO() bool { return true }
func (c *rigPacketConn) SupportsDF() bool  { return true }

// rigEngine is a lifecycleEngine with a packet connection that can reject peer
// lists: a peer with a zero Expires is invalid.
type rigEngine struct {
	*lifecycleEngine
	conn *rigPacketConn
}

func (e *rigEngine) PacketConn() net.PacketConn { return e.conn }
func (e *rigEngine) SetPeers(peers []engine.Peer) error {
	for _, p := range peers {
		if p.Expires.IsZero() {
			return errors.New("peer has no expiry")
		}
	}
	return e.lifecycleEngine.SetPeers(peers)
}

// rigServer serves the connection it is given and blocks until Shutdown. With
// holdShutdown set, Shutdown also waits for it to close, so a test can look at
// the packet path while teardown is stuck.
type rigServer struct {
	rig      *threadRig
	stopped  chan struct{}
	stopOnce sync.Once
}

func (s *rigServer) Serve(conn net.PacketConn) error {
	s.rig.serves.Add(1)
	s.rig.mu.Lock()
	s.rig.served = conn
	s.rig.mu.Unlock()
	<-s.stopped
	return http.ErrServerClosed
}

func (s *rigServer) Shutdown(ctx context.Context) error {
	s.rig.mu.Lock()
	s.rig.shutdownCtxErrs = append(s.rig.shutdownCtxErrs, ctx.Err())
	hold := s.rig.holdShutdown
	s.rig.mu.Unlock()
	s.stopOnce.Do(func() { close(s.stopped) })
	if hold != nil {
		<-hold
	}
	return nil
}

// threadRig runs a service on fake engines and a scripted Redis inside a
// synctest bubble. Every Redis command takes rtt on the fake clock.
type threadRig struct {
	t     *testing.T
	store *memorySettings
	svc   *Service
	logs  bytes.Buffer

	rtt       time.Duration
	construct time.Duration // how long newEngine takes
	renewErr  atomic.Bool
	renewGone atomic.Bool // renewals answer 0: another process took the key
	takenBy   atomic.Bool // acquisitions answer 0
	commands  atomic.Int32
	releases  atomic.Int32
	newErr    atomic.Pointer[error]

	calls, serves, closes atomic.Int32

	mu              sync.Mutex
	engines         []*rigEngine
	served          net.PacketConn
	shutdownCtxErrs []error
	holdShutdown    chan struct{}
	events          []string
}

type rigOptions struct {
	redis       bool
	requireOnly bool // RequireRedis with no client
	rtt         time.Duration
	enabled     bool
}

func newThreadRig(t *testing.T, o rigOptions) *threadRig {
	t.Helper()
	r := &threadRig{t: t, rtt: o.rtt}
	r.store = &memorySettings{values: map[string]string{"direct_connections.enabled": "false"}}
	if o.enabled {
		r.store.set("direct_connections.enabled", "true")
	}
	cfg := testConfig(r.store)
	cfg.Logger = slog.New(slog.NewTextHandler(&r.logs, nil))
	cfg.SecretKey = bytes.Repeat([]byte{0x41}, 32)
	cfg.Tuning, _ = tuning.Parse(func(string) string { return "" })
	cfg.recheckInterval = -1
	cfg.RequireRedis = o.requireOnly
	cfg.newEngine = r.newEngine
	cfg.newServer = func(engineHandle, peerhttp3.Policy) engineServer {
		return &rigServer{rig: r, stopped: make(chan struct{})}
	}
	if o.redis {
		client := redis.NewClient(&redis.Options{Addr: "127.0.0.1:6379"})
		t.Cleanup(func() { _ = client.Close() })
		client.AddHook(ctxCommandHook{process: r.command})
		cfg.RedisClient = client
		cfg.ReplicaPresence = cache.NewAPIReplicaPresence(client, "api")
	}
	r.svc = New(t.Context(), cfg)
	return r
}

func (r *threadRig) command(ctx context.Context, cmd redis.Cmder) error {
	c, ok := cmd.(*redis.Cmd)
	if !ok {
		return nil
	}
	r.commands.Add(1)
	if r.rtt > 0 {
		time.Sleep(r.rtt) //nolint:forbidigo // Fake clock inside the synctest bubble: it stands for the Redis round trip.
	}
	if err := ctx.Err(); err != nil {
		c.SetErr(err)
		return err
	}
	switch classifyLease(c) {
	case leaseRenew:
		if r.renewErr.Load() {
			return errors.New("renewal unavailable")
		}
		if r.renewGone.Load() {
			c.SetVal(int64(0))
			return nil
		}
	case leaseAcquire:
		if r.takenBy.Load() {
			c.SetVal(int64(0))
			return nil
		}
	case leaseRelease:
		r.releases.Add(1)
	}
	c.SetVal(int64(1))
	return nil
}

func (r *threadRig) newEngine(_ context.Context, c engine.Config) (engineHandle, error) {
	n := int(r.calls.Add(1))
	if r.construct > 0 {
		time.Sleep(r.construct) //nolint:forbidigo // Fake clock inside the synctest bubble: it stands for a slow engine construction.
	}
	if err := r.newErr.Load(); err != nil {
		return nil, *err
	}
	e := &rigEngine{
		lifecycleEngine: &lifecycleEngine{port: c.Port, changed: make(chan struct{}, 1), events: &r.events, eventsMu: &r.mu, id: n},
		conn:            &rigPacketConn{reads: make(chan []byte, 8)},
	}
	r.mu.Lock()
	r.engines = append(r.engines, e)
	r.mu.Unlock()
	return countingClose{e, &r.closes}, nil
}

// countingClose counts every Close of the wrapped engine.
type countingClose struct {
	*rigEngine
	closes *atomic.Int32
}

func (c countingClose) Close() error {
	c.closes.Add(1)
	return c.rigEngine.Close()
}

func (r *threadRig) sleep(d time.Duration) {
	r.t.Helper()
	time.Sleep(d) //nolint:forbidigo // Fake clock inside the synctest bubble: it crosses a lease boundary, no wall time passes.
	synctest.Wait()
}

func (r *threadRig) apply() {
	r.t.Helper()
	if err := r.svc.SettingsChanged(r.t.Context()); err != nil {
		r.t.Fatal(err)
	}
	synctest.Wait()
}

func (r *threadRig) engineIs(step, state, reason string) {
	r.t.Helper()
	if got := r.svc.engineFeature(); got.State != state || got.Reason != reason {
		r.t.Fatalf("%s: engine feature = %+v, want %s/%s", step, got, state, reason)
	}
}

// A construction that outlasts the lease must not publish: the candidate is
// closed unpublished and Serve never runs on it.
func TestStartRechecksPermissionAfterConstruction(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newThreadRig(t, rigOptions{redis: true, enabled: true})
		r.construct = 70 * time.Second
		defer shutdownService(t, r.svc)
		r.apply()
		// The hold ends and construction begins; from now on no renewal works.
		r.sleep(engineLeaseTTL)
		r.renewErr.Store(true)
		// Construction ends 70 seconds in, after the lease's 60-second self-stop.
		r.sleep(80 * time.Second)
		if serves, closes := r.serves.Load(), r.closes.Load(); serves != 0 || closes < 1 {
			t.Fatalf("engine built past its lease: serves=%d closes=%d, want 0 serves and the candidate closed", serves, closes)
		}
		if got := r.svc.engineFeature(); got.Reason == reasonEngineStartFailed || got.Reason == reasonPortBindFailed {
			t.Fatalf("a stale candidate is not a start failure: feature=%+v", got)
		}
	})
}

// The census and lease run only while direct connections are on, and every
// enable waits the full hold before the engine starts.
func TestMonitorRunsOnDemandAndEveryEnableWaitsTheHold(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newThreadRig(t, rigOptions{redis: true})
		defer shutdownService(t, r.svc)
		r.apply()
		r.sleep(5 * time.Minute)
		if n := r.commands.Load(); n != 0 {
			t.Fatalf("a disabled feature ran %d Redis commands, want 0", n)
		}
		for round := 1; round <= 2; round++ {
			r.store.set("direct_connections.enabled", "true")
			r.apply()
			if r.calls.Load() != int32(round-1) || r.commands.Load() == 0 {
				t.Fatalf("round %d just after enabling: engine starts=%d, redis commands=%d, want %d starts and a running monitor", round, r.calls.Load(), r.commands.Load(), round-1)
			}
			r.sleep(engineLeaseTTL - time.Second)
			if r.calls.Load() != int32(round-1) {
				t.Fatalf("round %d: engine started %s into the hold", round, engineLeaseTTL-time.Second)
			}
			r.sleep(time.Second)
			if got := r.calls.Load(); got != int32(round) {
				t.Fatalf("round %d: engine starts after the hold = %d, want %d", round, got, round)
			}
			r.engineIs("after the hold", stateOn, "")
			r.store.set("direct_connections.enabled", "false")
			r.apply()
			if r.closes.Load() != int32(round) || r.releases.Load() != int32(round) {
				t.Fatalf("round %d after disabling: closes=%d releases=%d, want the engine closed and the lease released", round, r.closes.Load(), r.releases.Load())
			}
			before := r.commands.Load()
			r.sleep(5 * time.Minute)
			if n := r.commands.Load() - before; n != 0 {
				t.Fatalf("round %d: %d Redis commands after disabling, want 0", round, n)
			}
		}
	})
}

// Past its deadline the engine's packet path drops both directions before any
// drain, and keeps its GSO and DF support for quic-go.
func TestPacketPathFencedAtLeaseDeadlineBeforeDrain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newThreadRig(t, rigOptions{redis: true, enabled: true})
		hold := make(chan struct{})
		r.holdShutdown = hold
		defer shutdownService(t, r.svc)
		defer close(hold)
		r.apply()
		r.sleep(engineLeaseTTL)
		r.engineIs("running", stateOn, "")
		r.mu.Lock()
		conn := r.served
		raw := r.engines[0].conn
		r.mu.Unlock()
		if _, ok := conn.(interface{ SupportsGSO() bool }); !ok || !conn.(interface{ SupportsGSO() bool }).SupportsGSO() {
			t.Fatal("the fence hides GSO support")
		}
		if df, ok := conn.(interface{ SupportsDF() bool }); !ok || !df.SupportsDF() {
			t.Fatal("the fence hides DF support")
		}
		seg := conn.(interface {
			WriteSegments([]byte, net.Addr, uint16) (int, error)
		})
		if _, err := conn.WriteTo([]byte("ok"), nil); err != nil || raw.writes.Load() != 1 {
			t.Fatalf("a write inside the lease: writes=%d err=%v, want 1", raw.writes.Load(), err)
		}
		// Every renewal now fails; the last worked at the 90-second tick.
		r.renewErr.Store(true)
		r.sleep(engineLeaseSelfStop + time.Second)
		// Teardown is stuck in Shutdown: only the fence stands between the engine and the wire.
		if _, err := conn.WriteTo([]byte("late"), nil); err != nil {
			t.Fatal(err)
		}
		if _, err := seg.WriteSegments([]byte("late late"), nil, 4); err != nil {
			t.Fatal(err)
		}
		if raw.writes.Load() != 1 || raw.segments.Load() != 0 {
			t.Fatalf("packets sent past the lease: writes=%d segments=%d, want none beyond the first write", raw.writes.Load(), raw.segments.Load())
		}
		raw.reads <- []byte("late packet")
		got := make(chan struct{})
		go func() {
			buf := make([]byte, 64)
			_, _, _ = conn.ReadFrom(buf)
			close(got)
		}()
		synctest.Wait()
		select {
		case <-got:
			t.Fatal("a packet received past the lease reached the server")
		default:
		}
		close(raw.reads)
		synctest.Wait()
	})
}

// leaseHookMonitor is a monitor over a scripted Redis whose every lease
// operation answers 1 unless fail or delay says otherwise.
func leaseHookMonitor(t *testing.T, fail func(leaseOp) bool, delay func(leaseOp) time.Duration) *replicaMonitor {
	t.Helper()
	client := redis.NewClient(&redis.Options{Addr: "127.0.0.1:6379"})
	t.Cleanup(func() { _ = client.Close() })
	client.AddHook(ctxCommandHook{process: func(_ context.Context, cmd redis.Cmder) error {
		c := cmd.(*redis.Cmd)
		op := classifyLease(c)
		if d := delay(op); d > 0 {
			time.Sleep(d) //nolint:forbidigo // Fake clock inside the synctest bubble: it stands for the Redis round trip.
		}
		if fail(op) {
			return errors.New("lease operation failed")
		}
		c.SetVal(int64(1))
		return nil
	}})
	return newReplicaMonitor(&censusStub{count: 1}, &redisEngineLease{client: client, id: "process"}, slog.New(slog.DiscardHandler))
}

// A renewal that completes after the grant's local deadline cannot extend
// the grant: the engine's packet path was cut at the deadline, so the success
// opens a new grant with its own hold, and the old engine's fence stays shut
// whether or not a packet had already latched it.
func TestLateRenewalOpensANewGrant(t *testing.T) {
	for _, tc := range []struct {
		name string
		// idle is how long the grant sits before the renewal is sent, and delay is
		// how long Redis takes to answer it.
		idle, delay time.Duration
		// latch sends a packet after the deadline and before the renewal, which
		// shuts the old engine's fence for good.
		latch bool
	}{
		{"sent after the deadline", engineLeaseSelfStop + time.Second, 0, false},
		{"answered after the deadline", engineLeaseSelfStop - time.Second, 1500 * time.Millisecond, false},
		{"after the fence latched", engineLeaseSelfStop + time.Second, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var slow atomic.Bool
				m := leaseHookMonitor(t,
					func(leaseOp) bool { return false },
					func(op leaseOp) time.Duration {
						if op == leaseRenew && slow.Load() {
							return tc.delay
						}
						return 0
					})
				m.update(t.Context())
				for range 3 {
					time.Sleep(censusInterval) //nolint:forbidigo // Fake clock inside the synctest bubble: it crosses the renewal cadence.
					m.update(t.Context())
				}
				if got := m.snapshot(); !got.EngineMayRun {
					t.Fatalf("the first grant did not mature: %+v", got)
				}
				oldGrant, _ := m.window()
				raw := &rigPacketConn{}
				conn := fenceFor(raw, newGrantFence(m, oldGrant))
				time.Sleep(tc.idle) //nolint:forbidigo // Fake clock inside the synctest bubble: it ages the grant to its deadline.
				if tc.latch {
					if _, err := conn.WriteTo([]byte("after the deadline"), nil); err != nil {
						t.Fatal(err)
					}
				}
				slow.Store(true)
				m.update(t.Context())
				if _, err := conn.WriteTo([]byte("after the deadline"), nil); err != nil {
					t.Fatal(err)
				}
				if got := raw.writes.Load(); got != 0 {
					t.Fatalf("the packet path of an expired grant forwarded %d writes after a late renewal, want 0", got)
				}
				if grant, _ := m.window(); grant == oldGrant {
					t.Fatalf("the late renewal kept grant %d, want a new grant", grant)
				}
				if got := m.snapshot(); got.EngineMayRun || got.Reason != "replica_lease_pending" {
					t.Fatalf("gate after the late renewal = %+v, want the new grant's hold", got)
				}
			})
		})
	}
}
