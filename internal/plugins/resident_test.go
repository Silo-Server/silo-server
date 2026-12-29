package plugins

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/capability"

	"github.com/Silo-Server/silo-server/internal/netaccess"
	"github.com/Silo-Server/silo-server/internal/pluginhost"
)

// seqFakeHost is a Host whose first Start assigns its start sequence and then
// parks until the test releases it, without registering the client. That is
// the window the real host has between spawning a process and completing the
// handshake, during which the supervisor can observe a newer generation.
//
// crash ends the running processes the way the real host's exit watcher
// reports it, and every later Start fails until heal.
type seqFakeHost struct {
	mu          sync.Mutex
	seq         uint64
	clients     map[int]*seqFakeClient
	stoppedSeqs []uint64
	broken      bool
	onExit      func(installationID int)

	gate    chan struct{}
	entered chan struct{}
	release sync.Once
}

func newSeqFakeHost() *seqFakeHost {
	return &seqFakeHost{clients: map[int]*seqFakeClient{}, gate: make(chan struct{}), entered: make(chan struct{})}
}

func (h *seqFakeHost) open() { h.release.Do(func() { close(h.gate) }) }

func (h *seqFakeHost) snapshot() (starts uint64, stopped []uint64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.seq, append([]uint64(nil), h.stoppedSeqs...)
}

type seqFakeClient struct {
	*pluginhost.Client
	manifest *pluginv1.PluginManifest
	config   []*pluginv1.ConfigEntry
	seq      uint64
}

func (c *seqFakeClient) Manifest() *pluginv1.PluginManifest { return c.manifest }
func (c *seqFakeClient) AuthProvider(string) (*pluginhost.AuthProviderClient, error) {
	return nil, nil
}

// NetworkAccessProvider answers a client that holds no ingress token, as one
// of a process the host has since replaced holds none that is current.
func (c *seqFakeClient) NetworkAccessProvider(string) (*pluginhost.NetworkAccessProviderClient, error) {
	return &pluginhost.NetworkAccessProviderClient{}, nil
}

func (h *seqFakeHost) Start(_ context.Context, req pluginhost.StartRequest) (pluginClient, error) {
	h.mu.Lock()
	h.seq++
	seq := h.seq
	h.mu.Unlock()
	if seq == 1 {
		close(h.entered)
		<-h.gate
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.broken {
		return nil, errors.New("plugin exited before the handshake")
	}
	client := &seqFakeClient{manifest: req.Manifest, config: req.Config, seq: seq}
	h.clients[req.InstallationID] = client
	return client, nil
}

func (h *seqFakeHost) Client(installationID int) (pluginClient, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if client, ok := h.clients[installationID]; ok {
		return client, nil
	}
	return nil, pluginhost.ErrClientNotFound
}

func (h *seqFakeHost) Running(installationID int) bool {
	_, err := h.Client(installationID)
	return err == nil
}

func (h *seqFakeHost) Stop(installationID int) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	client, ok := h.clients[installationID]
	if !ok {
		return pluginhost.ErrClientNotFound
	}
	h.stoppedSeqs = append(h.stoppedSeqs, client.seq)
	delete(h.clients, installationID)
	return nil
}

func (h *seqFakeHost) Shutdown(context.Context) error { return nil }

func (h *seqFakeHost) crash() {
	h.mu.Lock()
	h.broken = true
	var ids []int
	for id := range h.clients {
		ids = append(ids, id)
	}
	clear(h.clients)
	h.mu.Unlock()
	for _, id := range ids {
		h.onExit(id)
	}
}

func (h *seqFakeHost) heal() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.broken = false
}

type residentFixture struct {
	service *Service
	store   *fakeServiceInstallationStore
	host    *seqFakeHost
}

func residentManifest(t *testing.T, version string) *pluginv1.PluginManifest {
	t.Helper()
	manifest := testPluginManifest(t, "silo.test.resident", version)
	manifest.Capabilities = append(manifest.Capabilities, &pluginv1.CapabilityDescriptor{
		Type: capability.NetworkAccessProvider, Id: "stub", DisplayName: "Stub",
		NetworkAccessProvider: &pluginv1.NetworkAccessProviderDescriptor{Provider: "stub"},
	})
	return manifest
}

func newResidentFixture(t *testing.T, opts ResidentOptions) *residentFixture {
	t.Helper()
	host := newSeqFakeHost()
	store := installedPluginStore(t, 5, residentManifest(t, "0.1.0"))
	store.listCapabilities = []*Capability{{InstallationID: 5, Type: capability.NetworkAccessProvider, ID: "stub"}}
	service := &Service{installations: store, host: host}
	opts.MinBackoff, opts.MaxBackoff = 10*time.Millisecond, 50*time.Millisecond
	service.resident = newResidentSupervisor(service, opts)
	// Same hook order as NewService: the row cache is
	// dropped before the supervisor reads the rows.
	service.AddLifecycleHook(func(context.Context) { service.InvalidateInstallationCache() })
	service.AddLifecycleHook(func(ctx context.Context) { service.resident.Reconcile(ctx) })
	host.onExit = service.HandleResidentExit
	t.Cleanup(func() {
		host.open()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = service.StopResidents(ctx)
	})
	return &residentFixture{service: service, store: store, host: host}
}

// waitState polls the supervisor until pred accepts the installation's
// state or the deadline passes.
func waitState(t *testing.T, service *Service, id int, what string, pred func(RuntimeState, bool) bool) RuntimeState {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		state, ok := service.Residents().State(id)
		if pred(state, ok) {
			return state
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s; last state %+v (tracked=%v)", what, state, ok)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func running(state RuntimeState, ok bool) bool { return ok && state.State == ResidentRunning }

func TestResidentSupervisorStartsAtReconcileAndStopsOnDisable(t *testing.T) {
	f := newResidentFixture(t, ResidentOptions{})
	f.host.open()
	ctx := context.Background()

	// Lifecycle hooks before the API listener is bound must not launch.
	f.service.OnLifecycleChange(ctx)
	if _, ok := f.service.Residents().State(5); ok {
		t.Fatal("supervisor tracked the installation before StartResidents")
	}
	if got := f.service.RuntimeState(5); got.State != ResidentStopped {
		t.Fatalf("RuntimeState before start = %+v, want stopped", got)
	}

	f.service.StartResidents(ctx)
	state := waitState(t, f.service, 5, "running after StartResidents", running)
	if !state.Resident || state.RestartCount != 0 || state.LastStartedAt == nil || state.LastError != "" {
		t.Fatalf("running state = %+v", state)
	}
	if _, err := f.host.Client(5); err != nil {
		t.Fatalf("host.Client after start: %v", err)
	}
	if got := f.service.RuntimeState(5); got.State != ResidentRunning || !got.Resident {
		t.Fatalf("RuntimeState = %+v", got)
	}

	// Disable: the next reconcile stops the process and forgets the entry.
	disabled := false
	if err := f.store.Update(ctx, 5, UpdateInstallationInput{Enabled: &disabled}); err != nil {
		t.Fatal(err)
	}
	f.service.OnLifecycleChange(ctx)
	if _, ok := f.service.Residents().State(5); ok {
		t.Fatal("supervisor still tracks a disabled installation")
	}
	if _, err := f.host.Client(5); !errors.Is(err, pluginhost.ErrClientNotFound) {
		t.Fatalf("host.Client after disable = %v, want ErrClientNotFound", err)
	}
	if got := f.service.RuntimeState(5); got.State != ResidentStopped {
		t.Fatalf("RuntimeState after disable = %+v", got)
	}

	// Re-enable: reconcile starts it again from a clean entry.
	enabled := true
	if err := f.store.Update(ctx, 5, UpdateInstallationInput{Enabled: &enabled}); err != nil {
		t.Fatal(err)
	}
	f.service.OnLifecycleChange(ctx)
	waitState(t, f.service, 5, "running after re-enable", running)
}

func TestResidentSupervisorFailsAfterConsecutiveFailuresAndAdminRestartRecovers(t *testing.T) {
	f := newResidentFixture(t, ResidentOptions{MaxFailures: 3})
	f.host.open()
	ctx := context.Background()
	f.service.StartResidents(ctx)
	waitState(t, f.service, 5, "initial running", running)

	// The plugin stays broken, so every relaunch dies again.
	f.host.crash()
	failed := waitState(t, f.service, 5, "failed state", func(s RuntimeState, ok bool) bool {
		return ok && s.State == ResidentFailed
	})
	if failed.LastError == "" || failed.NextRestartAt != nil {
		t.Fatalf("failed state = %+v", failed)
	}
	if failed.RestartCount != 2 {
		t.Fatalf("restart_count in failed state = %d, want 2 (MaxFailures-1)", failed.RestartCount)
	}
	// Reconcile does not resurrect a failed resident.
	f.service.OnLifecycleChange(ctx)
	if s, _ := f.service.Residents().State(5); s.State != ResidentFailed {
		t.Fatalf("state after reconcile = %+v, want failed", s)
	}

	f.host.heal()
	if err := f.service.RestartInstallation(ctx, 5); err != nil {
		t.Fatalf("RestartInstallation: %v", err)
	}
	state, ok := f.service.Residents().State(5)
	if !ok || state.State != ResidentRunning || state.RestartCount != 0 || state.LastError != "" {
		t.Fatalf("state after admin restart = %+v (tracked=%v)", state, ok)
	}
	if _, err := f.host.Client(5); err != nil {
		t.Fatalf("host.Client after admin restart: %v", err)
	}
}

func TestResidentSupervisorNewGenerationNeverAdoptsInFlightOlderLaunch(t *testing.T) {
	f := newResidentFixture(t, ResidentOptions{})
	service, store, host := f.service, f.store, f.host

	ctx := context.Background()
	service.StartResidents(ctx)
	select {
	case <-host.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("first launch never reached the host")
	}

	// The row changes while generation 1's launch is parked before it
	// registered anything, exactly like an auto-update racing boot.
	next := writeInstalledPluginManifest(t, residentManifest(t, "0.2.0"))
	version := "0.2.0"
	if err := store.Update(ctx, 5, UpdateInstallationInput{Version: &version, InstallPath: &next}); err != nil {
		t.Fatal(err)
	}
	service.OnLifecycleChange(ctx)
	host.open()

	state := waitState(t, service, 5, "generation 2 running", running)
	if state.LastError != "" || state.RestartCount != 0 {
		t.Fatalf("replacement recorded as a failure: %+v", state)
	}
	current, err := host.Client(5)
	if err != nil {
		t.Fatal(err)
	}
	if got := current.Manifest().GetVersion(); got != "0.2.0" {
		t.Fatalf("running version = %q, want the generation 2 release", got)
	}
	if seq := current.(*seqFakeClient).seq; seq != 2 {
		t.Fatalf("running client start seq = %d, want 2 (the launch generation 2 issued)", seq)
	}
	starts, stopped := host.snapshot()
	if starts != 2 {
		t.Fatalf("host starts = %d, want 2", starts)
	}
	if len(stopped) != 1 || stopped[0] != 1 {
		t.Fatalf("stopped seqs = %v, want the adopted generation 1 process (seq 1) stopped exactly once", stopped)
	}
}

// A provider call that was in flight while its process was replaced must not
// publish what the old process answered: the origin it names is no longer
// served, and the origin check and node health read this status.
func TestNetworkAccessLateRPCDoesNotRestoreRevokedOrReplacedStatus(t *testing.T) {
	f := newResidentFixture(t, ResidentOptions{})
	f.host.open()
	broker := netaccess.NewBroker()
	f.service.SetNetworkAccessStatusSink(broker)
	f.service.StartResidents(t.Context())
	waitState(t, f.service, 5, "running", running)
	old, err := broker.Issue(5, "stub")
	if err != nil {
		t.Fatal(err)
	}
	provider := NetworkAccessProvider{InstallationID: 5, CapabilityID: "stub", Provider: "stub"}

	f.service.applyNetworkAccess(t.Context(), provider, func(context.Context, *pluginhost.NetworkAccessProviderClient) (*pluginv1.NetworkAccessStatus, error) {
		// The answer arrives, then the process is replaced before the caller
		// can publish it.
		broker.Revoke(5, old)
		fresh, err := broker.Issue(5, "stub")
		if err != nil {
			t.Fatal(err)
		}
		broker.ReportFor(5, fresh, netaccess.Status{InstallationID: 5, Provider: "stub", State: netaccess.StateDisconnected})
		return &pluginv1.NetworkAccessStatus{State: netaccess.StateConnected, Origin: "https://old.example.test"}, nil
	})
	if got, ok := broker.Status.Get(5); !ok || got.State != netaccess.StateDisconnected {
		t.Fatalf("status after the late answer = %+v %v, want the replacement's", got, ok)
	}
	if origins := broker.Status.ConnectedOrigins(); len(origins) != 0 {
		t.Fatalf("the replaced process's origin is advertised: %v", origins)
	}
}
