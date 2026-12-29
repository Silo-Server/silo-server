package plugins

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/Silo-Server/silo-server/internal/cache"
)

func TestLifecycleFollowerRebindsLazyAuthAfterMissedEvent(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	rootA, rootB := t.TempDir(), t.TempDir()
	manifest := connectionTestManifest(t, "silo.auth.oidc", "0.1.0")
	manifest.Capabilities = []*pluginv1.CapabilityDescriptor{{Type: "auth_provider.v1", Id: "oidc", AuthModes: []string{"oauth2"}}}
	binary := []byte("#!/bin/sh\nexit 0\n")
	manifest.Checksum = sha256Hex(binary)
	raw, err := protojson.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	archived, err := buildBinaryPluginArchive(raw, binaryOf(binary))
	if err != nil {
		t.Fatal(err)
	}
	// A legacy writer used the version directory as the release directory.
	recorded := filepath.Join(rootA, manifest.GetPluginId(), manifest.GetVersion(), "plugin")
	store := newFakeServiceInstallationStore(&Installation{
		ID: 7, PluginID: manifest.GetPluginId(), Version: manifest.GetVersion(), InstallPath: recorded, Enabled: true,
	})
	store.archives = map[int]*InstallationArchive{7: {InstallationID: 7, Bytes: archived, ManifestJSON: raw, Checksum: manifest.GetChecksum()}}
	configuration := &rotatingConfigStore{}
	configuration.secret.Store("initial")
	followerHost := newSeqFakeHost()
	followerHost.open()
	follower := &Service{installations: store, configs: configuration, host: followerHost, archiveCache: NewArchiveCacheAt(store, rootB)}
	bus := &testLifecycleBus{}
	follower.PublishLifecycleChanges(bus)
	writer := &Service{installations: store}
	writer.PublishLifecycleChanges(bus)
	changed := make(chan struct{}, 8)
	follower.AddLifecycleHook(func(context.Context) { changed <- struct{}{} })
	if err := follower.FollowLifecycleChanges(ctx, bus, time.Millisecond); err != nil {
		t.Fatal(err)
	}
	waitForLifecycleTestSignal(t, changed)

	if _, err := follower.AuthProviderClient(ctx, 7, "oidc"); err != nil {
		t.Fatal(err)
	}
	assertRunningAuthConfig(t, followerHost, "initial")
	localPath := requireLocalInstallPath(t, follower.archiveCache, store.byID[7])
	if _, err := os.Stat(localPath); err != nil || !filepath.IsAbs(localPath) {
		t.Fatalf("follower did not rehydrate its local binary: %v", err)
	}
	if _, err := os.Stat(recorded); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("follower wrote to the writer's cache root: %v", err)
	}

	bus.drop.Store(true)
	configuration.secret.Store("rotated")
	if err := store.Update(ctx, 7, UpdateInstallationInput{Restart: true}); err != nil {
		t.Fatal(err)
	}
	writer.OnLifecycleChange(ctx)
	waitForLifecycleTestSignal(t, changed)
	if _, err := follower.AuthProviderClient(ctx, 7, "oidc"); err != nil {
		t.Fatal(err)
	}
	assertRunningAuthConfig(t, followerHost, "rotated")

	// Repeat the same receive-only reconcile the worker runs for events and
	// polls. Neither may stop the current process or publish another event.
	follower.reconcileLifecycle(ctx, false)
	follower.reconcileLifecycle(ctx, false)
	select {
	case <-changed:
		t.Fatal("an unchanged database snapshot ran lifecycle hooks again")
	default:
	}
	if starts, stopped := followerHost.snapshot(); starts != 2 || len(stopped) != 1 || stopped[0] != 1 {
		t.Fatalf("starts = %d, stopped = %v, want one replacement", starts, stopped)
	}
	if publications := bus.published.Load(); publications != 1 {
		t.Fatalf("published %d events, want only the writer's event", publications)
	}
}

type rotatingConfigStore struct {
	fakeServiceConfigStore
	secret atomic.Value
}

func (s *rotatingConfigStore) ListGlobalConfigs(context.Context, int) ([]*RuntimeConfig, error) {
	return []*RuntimeConfig{{Key: "connection", Value: map[string]any{"client_secret": s.secret.Load()}}}, nil
}

func assertRunningAuthConfig(t *testing.T, host *seqFakeHost, expected string) {
	t.Helper()
	client, err := host.Client(7)
	if err != nil {
		t.Fatal(err)
	}
	config := client.(*seqFakeClient).config
	if len(config) != 1 || config[0].GetValue().GetFields()["client_secret"].GetStringValue() != expected {
		t.Fatal("plugin start did not receive the current secret")
	}
}

func waitForLifecycleTestSignal(t *testing.T, signal <-chan struct{}) {
	t.Helper()
	select {
	case <-signal:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for plugin lifecycle")
	}
}

type testLifecycleBus struct {
	mu        sync.Mutex
	handler   cache.EventHandler
	drop      atomic.Bool
	published atomic.Int32
}

func (b *testLifecycleBus) Publish(_ context.Context, _ string, event cache.Event) error {
	b.published.Add(1)
	b.mu.Lock()
	handler := b.handler
	b.mu.Unlock()
	if handler != nil && !b.drop.Load() {
		handler(event)
	}
	return nil
}

func (b *testLifecycleBus) Subscribe(_ context.Context, _ string, handler cache.EventHandler) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.handler = handler
	return nil
}

func (*testLifecycleBus) Close() error { return nil }
