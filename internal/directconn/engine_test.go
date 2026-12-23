package directconn

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/darthShadow/shunpike/coordination/protocol"
	"github.com/darthShadow/shunpike/engine"
	"github.com/darthShadow/shunpike/engine/peerhttp3"
	"github.com/redis/go-redis/v9"

	"github.com/Silo-Server/silo-server/internal/cache"
	"github.com/Silo-Server/silo-server/internal/tuning"
)

type lifecycleEngine struct {
	port     uint16
	changed  chan struct{}
	peers    []engine.Peer
	closes   atomic.Int32
	events   *[]string
	eventsMu *sync.Mutex
	id       int
	// stateMu guards reg, paths, peersErr, static, stun, live, endpoints and onPath,
	// which tests change while the engine runs.
	stateMu  sync.Mutex
	reg      protocol.Registration
	paths    map[protocol.NodeKey]engine.PathStatus
	peersErr error
	// static is the last list the announcer set; staticSets counts the calls.
	static     []netip.AddrPort
	staticSets int
	// stun and live are what STUNEndpoints and LiveConfirmations report.
	stun []netip.AddrPort
	live []engine.LiveConfirmation
	// endpoints is what Endpoints reports; it fails until setEndpoints is called,
	// as an engine that has no list to give.
	endpoints    []engine.Endpoint
	haveEndpoint bool
	// onPath runs once, at the start of the next Path call and outside stateMu.
	onPath func()
}

var errNoEndpoints = errors.New("no endpoint list")

func (e *lifecycleEngine) Endpoints() ([]engine.Endpoint, error) {
	e.stateMu.Lock()
	defer e.stateMu.Unlock()
	if !e.haveEndpoint {
		return nil, errNoEndpoints
	}
	return slices.Clone(e.endpoints), nil
}

func (e *lifecycleEngine) SetAdvertisedEndpoints(endpoints []netip.AddrPort) error {
	e.stateMu.Lock()
	defer e.stateMu.Unlock()
	e.static = slices.Clone(endpoints)
	e.staticSets++
	return nil
}

func (e *lifecycleEngine) STUNEndpoints() []netip.AddrPort {
	e.stateMu.Lock()
	defer e.stateMu.Unlock()
	return slices.Clone(e.stun)
}

func (e *lifecycleEngine) LiveConfirmations() []engine.LiveConfirmation {
	e.stateMu.Lock()
	defer e.stateMu.Unlock()
	return slices.Clone(e.live)
}

func (e *lifecycleEngine) IsPeer(k protocol.NodeKey) bool {
	e.eventsMu.Lock()
	defer e.eventsMu.Unlock()
	return slices.ContainsFunc(e.peers, func(p engine.Peer) bool { return p.NodeKey == k })
}

func (e *lifecycleEngine) PublicKey() protocol.NodeKey {
	e.stateMu.Lock()
	defer e.stateMu.Unlock()
	return e.reg.NodeKey
}

func (e *lifecycleEngine) DiscoKey() protocol.DiscoKey {
	e.stateMu.Lock()
	defer e.stateMu.Unlock()
	return e.reg.DiscoKey
}

func (e *lifecycleEngine) Registration() (protocol.Registration, error) {
	e.stateMu.Lock()
	defer e.stateMu.Unlock()
	reg := e.reg
	reg.Endpoints = slices.Clone(reg.Endpoints)
	reg.Confirmations = slices.Clone(reg.Confirmations)
	return reg, nil
}

func (e *lifecycleEngine) Path(k protocol.NodeKey) engine.PathStatus {
	e.stateMu.Lock()
	hook := e.onPath
	e.onPath = nil
	e.stateMu.Unlock()
	if hook != nil {
		hook()
	}
	e.stateMu.Lock()
	defer e.stateMu.Unlock()
	if status, ok := e.paths[k]; ok {
		return status
	}
	return engine.PathStatus{Class: "none"}
}

// setRegistration replaces what the engine reports and fires Changed, as the
// real engine does when its endpoints or confirmations change.
func (e *lifecycleEngine) setRegistration(reg protocol.Registration, fire bool) {
	e.stateMu.Lock()
	e.reg = reg
	e.stateMu.Unlock()
	if fire {
		select {
		case e.changed <- struct{}{}:
		default:
		}
	}
}

func (e *lifecycleEngine) LocalPort() uint16                    { return e.port }
func (e *lifecycleEngine) RegistrationChanged() <-chan struct{} { return e.changed }
func (e *lifecycleEngine) PacketConn() net.PacketConn           { return nil }
func (e *lifecycleEngine) SetPeers(peers []engine.Peer) error {
	e.stateMu.Lock()
	err := e.peersErr
	e.stateMu.Unlock()
	if err != nil {
		return err
	}
	e.eventsMu.Lock()
	defer e.eventsMu.Unlock()
	e.peers = append([]engine.Peer(nil), peers...)
	*e.events = append(*e.events, fmt.Sprintf("peers %d", e.id))
	return nil
}
func (e *lifecycleEngine) Close() error {
	e.eventsMu.Lock()
	defer e.eventsMu.Unlock()
	e.closes.Add(1)
	*e.events = append(*e.events, fmt.Sprintf("close %d", e.id))
	return nil
}

// lifecycleServer's Serve blocks until Shutdown, as http3.Server.Serve does; a
// Serve that returned on its own would be an unexpected exit.
type lifecycleServer struct {
	engine   *lifecycleEngine
	events   *[]string
	eventsMu *sync.Mutex
	stopped  chan struct{}
	stopOnce sync.Once
}

func (s *lifecycleServer) Serve(net.PacketConn) error {
	s.eventsMu.Lock()
	*s.events = append(*s.events, fmt.Sprintf("serve %d", s.engine.id))
	s.eventsMu.Unlock()
	<-s.stopped
	return http.ErrServerClosed
}
func (s *lifecycleServer) Shutdown(context.Context) error {
	s.eventsMu.Lock()
	defer s.eventsMu.Unlock()
	*s.events = append(*s.events, fmt.Sprintf("shutdown %d", s.engine.id))
	s.stopOnce.Do(func() { close(s.stopped) })
	return nil
}

type lifecycleFixture struct {
	t           *testing.T
	name        string
	cancel      context.CancelFunc
	store       *memorySettings
	cfg         Config
	svc         *Service
	logs        bytes.Buffer
	engines     []*lifecycleEngine
	events      []string
	eventsMu    sync.Mutex
	calls       int
	serverPeers [][]engine.Peer
	renewals    int
	start       time.Time
	blocked     chan struct{}
	// leased is set when the fixture installs a Redis lease; its first grant
	// waits engineLeaseTTL before an engine starts. From failFrom after start,
	// renewals fail or block as the name says. leaseLost makes the key belong to
	// another process.
	leased    bool
	failFrom  time.Duration
	leaseLost atomic.Bool
	// onNew, when set, sees the config of each engine the service builds.
	onNew func(engine.Config)
}

func newLifecycleFixture(t *testing.T, name string) *lifecycleFixture {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	f := &lifecycleFixture{t: t, name: name, cancel: cancel, start: time.Now(), blocked: make(chan struct{})}
	f.store = &memorySettings{values: map[string]string{"direct_connections.enabled": "true"}}
	if name == "disabled" {
		f.store.set("direct_connections.enabled", "false")
	}
	f.cfg = testConfig(f.store)
	f.cfg.SecretKey = bytes.Repeat([]byte{0x41}, 32)
	f.cfg.Tuning, _ = tuning.Parse(func(string) string { return "" })
	if name == "invalid port" {
		f.cfg.Tuning.DirectUDPPort = 0
	}
	f.cfg.Logger = slog.New(slog.NewTextHandler(&f.logs, nil))
	f.cfg.newEngine = f.newEngine
	f.cfg.newServer = f.newServer
	// These cases sleep past settingsRecheck; a recheck tick at the same fake
	// instant as a renewal or an assertion would race it.
	f.cfg.recheckInterval = -1
	if strings.HasPrefix(name, "renewal") || name == "lease loss" {
		f.failFrom = engineLeaseTTL + censusInterval
		f.installLease()
	}
	f.svc = New(ctx, f.cfg)
	return f
}

func (f *lifecycleFixture) newEngine(_ context.Context, c engine.Config) (engineHandle, error) {
	f.calls++
	if f.onNew != nil {
		f.onNew(c)
	}
	f.eventsMu.Lock()
	f.events = append(f.events, fmt.Sprintf("new %d", f.calls))
	f.eventsMu.Unlock()
	if int(c.Port) != f.cfg.Tuning.DirectUDPPort {
		f.t.Errorf("requested port = %d, want %d", c.Port, f.cfg.Tuning.DirectUDPPort)
	}
	if f.name == "start failure" {
		return nil, errors.New("start refused")
	}
	if f.name == "bind failure" {
		return nil, fmt.Errorf("bind: %w", engine.ErrPortUnavailable)
	}
	e := &lifecycleEngine{port: c.Port, changed: make(chan struct{}, 1), events: &f.events, eventsMu: &f.eventsMu, id: f.calls,
		reg: protocol.Registration{NodeKey: protocol.NodeKey{0xA1}, DiscoKey: protocol.DiscoKey{0xA2}, Endpoints: []netip.AddrPort{netip.MustParseAddrPort("198.51.100.1:8094")}}}
	if f.name == "peers failure" {
		e.peersErr = errors.New("peer set refused")
	}
	f.engines = append(f.engines, e)
	return e, nil
}

func (f *lifecycleFixture) newServer(e engineHandle, p peerhttp3.Policy) engineServer {
	fake, ok := e.(*lifecycleEngine)
	if !ok {
		f.t.Fatalf("engine type %T", e)
	}
	f.serverPeers = append(f.serverPeers, append([]engine.Peer(nil), fake.peers...))
	f.eventsMu.Lock()
	f.events = append(f.events, fmt.Sprintf("server %d", fake.id))
	f.eventsMu.Unlock()
	if p.MaxStreamReceiveWindow != 0 || p.InitialStreamReceiveWindow != 0 || p.ACKDecimation {
		f.t.Errorf("server policy widens measured arm: %+v", p)
	}
	return &lifecycleServer{engine: fake, events: &f.events, eventsMu: &f.eventsMu, stopped: make(chan struct{})}
}

func (f *lifecycleFixture) installLease() {
	client := redis.NewClient(&redis.Options{Addr: "127.0.0.1:6379"})
	client.AddHook(leaseCommandHook{process: f.leaseCommand})
	f.cfg.RedisClient = client
	f.cfg.ReplicaPresence = cache.NewAPIReplicaPresence(client, "api")
	f.leased = true
}

func (f *lifecycleFixture) leaseCommand(cmd redis.Cmder) error {
	c, ok := cmd.(*redis.Cmd)
	if !ok {
		return nil
	}
	switch classifyLease(c) {
	case leaseAcquire:
		if f.leaseLost.Load() {
			c.SetVal(int64(0))
			return nil
		}
	case leaseRenew:
		f.renewals++
		if f.leaseLost.Load() {
			c.SetVal(int64(0))
			return nil
		}
		if time.Since(f.start) >= f.failFrom {
			if f.name == "renewal blocked past deadline" {
				<-f.blocked
				return errors.New("renewal blocked")
			}
			// "renewal recovers at sixty" answers one renewal, exactly sixty seconds
			// after the last renewal that worked, which is the self-stop instant.
			if f.name != "renewal recovers at sixty" || time.Since(f.start) != f.failFrom+30*time.Second {
				return errors.New("renewal unavailable")
			}
		}
	}
	c.SetVal(int64(1))
	return nil
}

// advance moves the fake clock forward and waits for the service to settle.
func (f *lifecycleFixture) advance(d time.Duration) {
	f.t.Helper()
	time.Sleep(d) //nolint:forbidigo // Fake clock inside the synctest bubble: it crosses a lease boundary, no wall time passes.
	synctest.Wait()
}

func (f *lifecycleFixture) cleanup() {
	f.cancel()
	close(f.blocked)
	synctest.Wait()
	if f.cfg.RedisClient != nil {
		if err := f.cfg.RedisClient.Close(); err != nil {
			f.t.Error(err)
		}
	}
}

func (f *lifecycleFixture) apply() {
	f.t.Helper()
	if err := f.svc.SettingsChanged(f.t.Context()); err != nil {
		f.t.Fatal(err)
	}
	synctest.Wait()
}

func (f *lifecycleFixture) initial() bool {
	f.t.Helper()
	wantCalls, reason := 0, "disabled"
	switch f.name {
	case "invalid port":
		reason = "udp_port_invalid"
	case "bind failure":
		wantCalls, reason = 1, "udp_port_bind_failed"
	case "disabled":
	default:
		if f.calls != 1 || len(f.engines) != 1 {
			f.t.Fatalf("starts=%d engines=%d, want 1", f.calls, len(f.engines))
		}
		if got := f.svc.engineFeature(); got.State != stateOn {
			f.t.Fatalf("started feature=%+v", got)
		}
		return true
	}
	got := f.svc.engineFeature()
	if f.calls != wantCalls || got.State != stateOff || got.Reason != reason {
		f.t.Fatalf("calls=%d feature=%+v, want %d off/%s", f.calls, got, wantCalls, reason)
	}
	return false
}

func (f *lifecycleFixture) exercise() {
	f.t.Helper()
	f.apply()
	if f.leased {
		// A fresh grant keeps the engine off until its hold ends.
		f.advance(engineLeaseTTL)
	}
	if !f.initial() {
		return
	}
	switch f.name {
	case "enabled":
		if !strings.Contains(f.logs.String(), "feature=engine") {
			f.t.Fatalf("missing engine state log: %s", &f.logs)
		}
	case "disable closes":
		f.store.set("direct_connections.enabled", "false")
		f.apply()
		f.assertCloses(1)
	case "lease loss":
		f.leaseLost.Store(true)
		f.advance(31 * time.Second)
		f.assertCloses(1)
	case "drift restart", "restart replays peers":
		f.checkDrift()
	case "renewal fails after zero", "renewal blocked past deadline":
		f.checkRenewal()
	}
	f.cancel()
	synctest.Wait()
	for _, e := range f.engines {
		if e.closes.Load() != 1 {
			f.t.Errorf("engine %d closes=%d after cancellation, want 1", e.id, e.closes.Load())
		}
	}
}

func (f *lifecycleFixture) assertCloses(want int32) {
	f.t.Helper()
	if got := f.engines[0].closes.Load(); got != want {
		f.t.Fatalf("closes=%d, want %d", got, want)
	}
}

func (f *lifecycleFixture) checkDrift() {
	f.t.Helper()
	peers := []engine.Peer{{NodeKey: protocol.NodeKey{1}, Expires: time.Now().Add(time.Hour)}, {NodeKey: protocol.NodeKey{2}, Expires: time.Now().Add(time.Hour)}}
	if f.name == "restart replays peers" {
		if err := f.svc.SetPeers(peers); err != nil {
			f.t.Fatal(err)
		}
	}
	f.engines[0].port++
	f.engines[0].changed <- struct{}{}
	synctest.Wait()
	// A restart is not a stop: the engine row goes from on straight to on, with no
	// off row with an empty reason in between. The off row with reason disabled
	// before the first start is not part of the restart.
	if f.name == "drift restart" && (strings.Count(f.logs.String(), "feature=engine kind=local state=on") != 1 || strings.Contains(f.logs.String(), `feature=engine kind=local state=off reason=""`)) {
		f.t.Fatalf("a restart must publish no off row for the engine: %s", &f.logs)
	}
	if f.calls != 2 || f.engines[0].closes.Load() != 1 {
		f.t.Fatalf("after drift calls=%d closes=%d, want 2/1", f.calls, f.engines[0].closes.Load())
	}
	if int(f.engines[1].port) != f.cfg.Tuning.DirectUDPPort {
		f.t.Errorf("restart bound %d", f.engines[1].port)
	}
	if f.name == "restart replays peers" && (len(f.serverPeers) != 2 || !reflect.DeepEqual(f.serverPeers[1], peers)) {
		f.t.Fatalf("peers at server factory=%+v, want %+v", f.serverPeers, peers)
	}
	shutdown, closed := -1, -1
	for i, event := range f.events {
		if event == "shutdown 1" {
			shutdown = i
		}
		if event == "close 1" {
			closed = i
		}
	}
	if shutdown < 0 || closed <= shutdown {
		f.t.Fatalf("shutdown must precede Close: %v", f.events)
	}
}

func (f *lifecycleFixture) checkRenewal() {
	f.t.Helper()
	// The last renewal that worked is at failFrom-30s, so the engine stops 60
	// seconds after it.
	deadline := f.failFrom + 30*time.Second
	for time.Since(f.start) < deadline-time.Second {
		step := min(10*time.Second, deadline-time.Second-time.Since(f.start))
		time.Sleep(step) //nolint:forbidigo // Advance virtual time while checking the self-stop boundary.
		synctest.Wait()
		if f.engines[0].closes.Load() != 0 {
			f.t.Fatalf("closed at %s before %s", time.Since(f.start), deadline)
		}
	}
	time.Sleep(2 * time.Second) //nolint:forbidigo // Cross last-renewal-plus-60-seconds without reaching the Redis TTL.
	synctest.Wait()
	if f.engines[0].closes.Load() != 1 || f.calls != 1 {
		f.t.Fatalf("at %s closes=%d starts=%d renewals=%d, want 1/1", time.Since(f.start), f.engines[0].closes.Load(), f.calls, f.renewals)
	}
}

func TestEngineLifecycle(t *testing.T) {
	for _, name := range []string{"disabled", "enabled", "invalid port", "bind failure", "disable closes", "lease loss", "drift restart", "restart replays peers", "renewal fails after zero", "renewal blocked past deadline"} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newLifecycleFixture(t, name)
				defer f.cleanup()
				f.exercise()
			})
		})
	}
}

func TestKnobsNeverWidenAuthority(t *testing.T) {
	base, _ := tuning.Parse(func(string) string { return "" })
	knobs := []tuning.Config{base}
	for _, port := range []int{1, 65535} {
		c := base
		c.DirectUDPPort = port
		knobs = append(knobs, c)
	}
	for _, enabled := range []bool{false, true} {
		c := base
		c.DirectGSO = enabled
		knobs = append(knobs, c)
		c = base
		c.DirectACKDecimation = enabled
		knobs = append(knobs, c)
	}
	for _, loss := range []string{"both", "no_lower", "loss_thresh", "off"} {
		c := base
		c.DirectBBRLoss = loss
		knobs = append(knobs, c)
	}
	for _, window := range []int{4, 128} {
		c := base
		c.DirectReceiveWindowMiB = window
		knobs = append(knobs, c)
	}
	for i, c := range knobs {
		for _, enabled := range []bool{false, true} {
			t.Run(fmt.Sprintf("knob_%d/enabled_%t", i, enabled), func(t *testing.T) {
				values := settings{enabled: enabled, portMapping: true, stunServers: "stun.example:3478"}
				cfg := Config{SecretKey: bytes.Repeat([]byte{1}, 32), Tuning: c, Logger: slog.New(slog.DiscardHandler)}
				got, p, allowed, err := buildEngineConfig(cfg, values)
				if err != nil {
					t.Fatal(err)
				}
				automaticDevice := protocol.NodeKey{3}
				if got.RelayedDataAllowed != nil && got.RelayedDataAllowed(automaticDevice) {
					t.Fatal("engine knob permits relayed data for automatic device")
				}
				if allowed != enabled {
					t.Fatalf("enabled=%t, stored=%t", allowed, enabled)
				}
				if string(p.Loss) != c.DirectBBRLoss || p.MaxStreamReceiveWindow != 0 || p.InitialStreamReceiveWindow != 0 || p.ACKDecimation || !p.ScaledStreamGapLimit {
					t.Fatalf("server policy=%+v for knobs=%+v", p, c)
				}
				if got.Port != uint16(c.DirectUDPPort) || got.GSO != c.DirectGSO || !got.PortMapping || !reflect.DeepEqual(got.STUNServers, []string{"stun.example:3478"}) || got.Signaling != nil {
					t.Fatalf("engine config port=%d GSO=%v port mapping=%t STUN=%v signaling set=%t; want port %d, GSO %v, port mapping, STUN [stun.example:3478], no signaling",
						got.Port, got.GSO, got.PortMapping, got.STUNServers, got.Signaling != nil, c.DirectUDPPort, c.DirectGSO)
				}
			})
		}
	}
}

func TestAPINodeKey(t *testing.T) {
	// Independent RFC 5869 expansion for 32 ASCII 'A' bytes and the specified info.
	raw, err := hex.DecodeString("b23c0256eefcf411039ce202b34efadfadd9f7b29e0aa23b96fe313d7a70b071")
	if err != nil {
		t.Fatal(err)
	}
	expected, err := ecdh.X25519().NewPrivateKey(raw)
	if err != nil {
		t.Fatal(err)
	}
	key, err := apiNodeKey(bytes.Repeat([]byte{'A'}, 32))
	if err != nil {
		t.Fatal(err)
	}
	public := key.Public()
	if !bytes.Equal(public[:], expected.PublicKey().Bytes()) {
		t.Fatalf("public key differs from HKDF vector")
	}
}

// recordingLeaseRelease appends "release" to events when the lease release
// script runs, before any other hook answers it.
type recordingLeaseRelease struct {
	events   *[]string
	eventsMu *sync.Mutex
}

func (recordingLeaseRelease) DialHook(next redis.DialHook) redis.DialHook { return next }
func (h recordingLeaseRelease) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		if c, ok := cmd.(*redis.Cmd); ok && fmt.Sprint(c.Args()[1]) == releaseEngineLease.Hash() {
			h.eventsMu.Lock()
			*h.events = append(*h.events, "release")
			h.eventsMu.Unlock()
		}
		return next(ctx, cmd)
	}
}
func (recordingLeaseRelease) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}

// Shutdown closes the engine before it releases the lease, so a successor that
// acquires the lease never overlaps an engine of the same identity.
func TestShutdownClosesEngineBeforeReleasingLease(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := &lifecycleFixture{t: t, name: "renewal recovers at sixty", start: time.Now(), failFrom: engineLeaseTTL + censusInterval, leased: true}
		f.store = &memorySettings{values: map[string]string{"direct_connections.enabled": "true"}}
		f.cfg = testConfig(f.store)
		f.cfg.SecretKey = bytes.Repeat([]byte{0x41}, 32)
		f.cfg.Tuning, _ = tuning.Parse(func(string) string { return "" })
		f.cfg.newEngine = f.newEngine
		f.cfg.newServer = f.newServer
		client := redis.NewClient(&redis.Options{Addr: "127.0.0.1:6379"})
		t.Cleanup(func() { _ = client.Close() })
		// The first hook added is the outermost, so the recorder sees the release
		// before the lease hook answers it.
		client.AddHook(recordingLeaseRelease{events: &f.events, eventsMu: &f.eventsMu})
		client.AddHook(leaseCommandHook{process: f.leaseCommand})
		f.cfg.RedisClient = client
		f.cfg.ReplicaPresence = cache.NewAPIReplicaPresence(client, "api")
		f.svc = New(t.Context(), f.cfg)
		f.apply()
		f.advance(engineLeaseTTL)
		if f.calls != 1 {
			t.Fatalf("starts=%d, want 1", f.calls)
		}
		shutdownService(t, f.svc)
		f.eventsMu.Lock()
		defer f.eventsMu.Unlock()
		closed, released := slices.Index(f.events, "close 1"), slices.Index(f.events, "release")
		if closed < 0 || released < 0 || closed > released {
			t.Fatalf("shutdown events %v: want close 1 before release", f.events)
		}
	})
}
