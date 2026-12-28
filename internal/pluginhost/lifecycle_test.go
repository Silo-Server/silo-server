package pluginhost_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/go-hclog"
	"google.golang.org/protobuf/encoding/protojson"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"

	"github.com/Silo-Server/silo-server/internal/netaccess"
	"github.com/Silo-Server/silo-server/internal/pluginhost"
)

type exitingFixtureData struct{ binary, manifest []byte }

// Keep immutable compiler outputs; every test gets fresh files and manifest state.
var exitingFixtureBuild = sync.OnceValues(func() (exitingFixtureData, error) {
	dir, err := os.MkdirTemp("", "silo-exiting-fixture-")
	if err != nil {
		return exitingFixtureData{}, err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	bin := filepath.Join(dir, "exitingplugin")
	build := exec.Command("go", "build", "-o", bin, "./testdata/exitingplugin")
	if out, err := build.CombinedOutput(); err != nil {
		return exitingFixtureData{}, fmt.Errorf("build exitingplugin: %w\n%s", err, out)
	}
	raw, err := exec.Command(bin, "manifest").Output()
	if err != nil {
		return exitingFixtureData{}, fmt.Errorf("read fixture manifest: %w", err)
	}
	binary, err := os.ReadFile(bin)
	return exitingFixtureData{binary: binary, manifest: raw}, err
})

func buildExitingPlugin(t *testing.T) (string, *pluginv1.PluginManifest) {
	t.Helper()
	fixture, err := exitingFixtureBuild()
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(t.TempDir(), "exitingplugin")
	if err := os.WriteFile(bin, fixture.binary, 0o755); err != nil {
		t.Fatal(err)
	}
	manifest := &pluginv1.PluginManifest{}
	if err := protojson.Unmarshal(fixture.manifest, manifest); err != nil {
		t.Fatalf("decode fixture manifest: %v", err)
	}
	return bin, manifest
}

// A plugin process gets the plugin environment, not the server's: the fixture
// exits at startup when it can see SILO_TEST_HOST_ONLY.
func TestHostStartWithholdsServerEnvironment(t *testing.T) {
	bin, manifest := buildExitingPlugin(t)
	t.Setenv("SILO_TEST_HOST_ONLY", "secret")

	host := pluginhost.NewHost(pluginhost.Config{Logger: hclog.NewNullLogger()})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := host.Start(ctx, pluginhost.StartRequest{InstallationID: 6, BinaryPath: bin, Manifest: manifest}); err != nil {
		t.Fatalf("host.Start with SILO_TEST_HOST_ONLY set on the server: %v", err)
	}
	t.Cleanup(func() { _ = host.Stop(6) })
}

func TestHostExitWatcherReportsCrash(t *testing.T) {
	bin, manifest := buildExitingPlugin(t)
	exitFile := filepath.Join(filepath.Dir(bin), "exit-now")

	host := pluginhost.NewHost(pluginhost.Config{
		Logger:            hclog.NewNullLogger(),
		ExitCheckInterval: 20 * time.Millisecond,
	})
	exited := make(chan int, 4)
	host.SetExitHandler(func(id int) { exited <- id })

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	client, err := host.Start(ctx, pluginhost.StartRequest{InstallationID: 7, BinaryPath: bin, Manifest: manifest})
	if err != nil {
		t.Fatalf("host.Start: %v", err)
	}
	t.Cleanup(func() { _ = host.Stop(7) })

	if _, err := host.Client(7); err != nil {
		t.Fatalf("Client before crash: %v", err)
	}
	if err := os.WriteFile(exitFile, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	select {
	case id := <-exited:
		if id != 7 {
			t.Fatalf("exit handler got installation %d, want 7", id)
		}
	case <-ctx.Done():
		t.Fatal("exit handler was not called after the plugin process exited")
	}
	if _, err := host.Client(7); !errors.Is(err, pluginhost.ErrClientNotFound) {
		t.Fatalf("Client after crash = %v, want ErrClientNotFound", err)
	}
	if _, err := client.MetadataProvider("exiting"); !errors.Is(err, pluginhost.ErrPluginUnhealthy) {
		t.Fatalf("retained client after crash = %v, want ErrPluginUnhealthy", err)
	}
}

// Starting a network access provider issues its ingress token before the
// plugin can ask for it; stopping the process revokes it and forgets its
// status, so a request still carrying the old token is refused.
func TestHostStartIssuesAndStopRevokesIngressToken(t *testing.T) {
	bin, manifest := buildExitingPlugin(t)

	broker := netaccess.NewBroker()
	host := pluginhost.NewHost(pluginhost.Config{Logger: hclog.NewNullLogger(), NetworkAccess: broker})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := host.Start(ctx, pluginhost.StartRequest{InstallationID: 5, BinaryPath: bin, Manifest: manifest}); err != nil {
		t.Fatalf("host.Start: %v", err)
	}
	t.Cleanup(func() { _ = host.Stop(5) })

	token, ok := broker.IngressToken(5)
	if !ok || token == "" {
		t.Fatal("no ingress token issued for the running provider")
	}
	if ingress, ok := broker.Registry.Lookup(token); !ok || ingress.Provider != "stub" || ingress.InstallationID != 5 {
		t.Fatalf("token resolves to %+v, %v", ingress, ok)
	}
	broker.ReportFor(5, token, netaccess.Status{InstallationID: 5, Provider: "stub", State: netaccess.StateConnected, Origin: "https://stub.example"})

	if err := host.Stop(5); err != nil {
		t.Fatalf("host.Stop: %v", err)
	}
	if _, ok := broker.Registry.Lookup(token); ok {
		t.Fatal("token still valid after the process stopped")
	}
	if _, ok := broker.Status.Get(5); ok {
		t.Fatal("status survived the process stop")
	}

	// A restart rotates the token.
	if _, err := host.Start(ctx, pluginhost.StartRequest{InstallationID: 5, BinaryPath: bin, Manifest: manifest}); err != nil {
		t.Fatalf("host.Start again: %v", err)
	}
	rotated, ok := broker.IngressToken(5)
	if !ok || rotated == token {
		t.Fatalf("token after restart = %q (ok=%v), want a fresh one", rotated, ok)
	}
}
