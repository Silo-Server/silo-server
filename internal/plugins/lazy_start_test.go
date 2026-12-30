package plugins

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func newLazyStartService(t *testing.T) (*Service, *countingHerdHost, *Installation) {
	t.Helper()
	manifest := testPluginManifest(t, "silo.metadb", "0.0.36")
	installation := &Installation{
		ID: 7, PluginID: manifest.GetPluginId(), Version: manifest.GetVersion(),
		InstallPath: writeInstalledPluginManifest(t, manifest), Enabled: true,
	}
	store := newFakeServiceInstallationStore(installation)
	host := &countingHerdHost{startResult: &fakePluginClient{manifest: manifest}}
	return &Service{installations: store, host: host}, host, installation
}

func TestFailedLazyStartMasksCredentialsInLastError(t *testing.T) {
	service, host, installation := newLazyStartService(t)

	host.startErr = errors.New("rpc error: code = Unauthenticated desc = api_key=sk-live-123")
	if _, err := service.ensureClient(context.Background(), 7); err == nil {
		t.Fatal("ensureClient succeeded, want the start error")
	}
	got := service.RuntimeStateOf(installation)
	if got.State != ResidentFailed || strings.Contains(got.LastError, "sk-live-123") ||
		!strings.Contains(got.LastError, "Unauthenticated") {
		t.Fatalf("RuntimeStateOf = %+v, want failed with the api key masked", got)
	}
}
