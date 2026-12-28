package plugins

import (
	"archive/zip"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/Silo-Server/silo-server/internal/pluginhost"
)

type cloningManifestClient struct {
	fakePluginClient
	manifestReads atomic.Int64
}

func (c *cloningManifestClient) Manifest() *pluginv1.PluginManifest {
	c.manifestReads.Add(1)
	return proto.CloneOf(c.manifest)
}

func settledInstallation(tb testing.TB) (*Service, *fakeServiceInstallationStore, *cloningManifestClient, string) {
	tb.Helper()
	manifest := &pluginv1.PluginManifest{
		PluginId: "silo.metadb", Version: "0.0.36", SiloApiVersion: DefaultSiloAPIVersion,
		Checksum:           "sha256-placeholder",
		SupportedPlatforms: []*pluginv1.SupportedPlatform{{Os: "darwin", Arch: "arm64"}},
		Capabilities: []*pluginv1.CapabilityDescriptor{{
			Type: "metadata_provider.v1", Id: "metadb", DisplayName: "MetaDB",
		}},
	}
	installPath := writeInstalledPluginManifest(tb, manifest)
	manifestPath := InstalledManifestPath(installPath)
	settled := time.Now().Add(-time.Hour)
	if err := os.Chtimes(manifestPath, settled, settled); err != nil {
		tb.Fatal(err)
	}
	installation := &Installation{
		ID: 3, PluginID: manifest.GetPluginId(), Version: manifest.GetVersion(),
		InstallPath: installPath, Enabled: true,
	}
	store := newFakeServiceInstallationStore(installation)
	client := &cloningManifestClient{fakePluginClient: fakePluginClient{manifest: manifest}}
	host := &countingHerdHost{current: map[int]pluginClient{3: client}, startResult: client}
	service := &Service{installations: store, host: host}
	service.running.store(3, runtimeOf(installation))
	if _, err := service.ensureClient(context.Background(), 3); err != nil {
		tb.Fatal(err)
	}
	if _, ok := service.verifiedManifests[3]; !ok {
		tb.Fatal("matching settled manifest was not remembered")
	}
	return service, store, client, manifestPath
}

func TestEnsureClientDropsVerificationOnLifecycleChanges(t *testing.T) {
	service, store, client, _ := settledInstallation(t)
	ctx := t.Context()
	service.InvalidateInstallationCache()
	if _, err := service.IsInstallationEnabled(ctx, 3); err != nil {
		t.Fatal(err)
	}
	if got := service.recentlyVerifiedClient(3); got != nil {
		t.Fatal("the old verification survived reloading the installation row")
	}
	if _, err := service.ensureClient(ctx, 3); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Start(ctx, 3); err != nil {
		t.Fatal(err)
	}
	if got := service.recentlyVerifiedClient(3); got != nil {
		t.Fatal("the old verification survived Start")
	}
	if got, err := service.ensureClient(ctx, 3); err != nil || got != client {
		t.Fatalf("ensureClient() = (%v, %v), want the running client", got, err)
	}
	if err := service.Stop(3); err != nil {
		t.Fatal(err)
	}
	if _, ok := service.verifiedManifests[3]; ok {
		t.Fatal("the old verification survived Stop")
	}
	for range 2 { // Launch and verify the replacement.
		if _, err := service.ensureClient(ctx, 3); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.Update(ctx, 3, UpdateInstallationInput{Enabled: new(false)}); err != nil {
		t.Fatal(err)
	}
	if err := service.StopUnlessEnabled(ctx, 3); err != nil {
		t.Fatal(err)
	}
	if got, err := service.ensureClient(ctx, 3); got != nil || !errors.Is(err, ErrInstallationDisabled) {
		t.Fatalf("ensureClient() after disable = (%v, %v), want ErrInstallationDisabled", got, err)
	}
}

type fakeServiceHost struct {
	clientResult pluginClient
	clientErr    error
	startResult  pluginClient
	startErr     error
	started      []pluginhost.StartRequest
	stopped      []int
	events       *[]string
}

func (f *fakeServiceHost) Start(_ context.Context, req pluginhost.StartRequest) (pluginClient, error) {
	recordTestEvent(f.events, "start")
	f.started = append(f.started, req)
	if f.startErr != nil {
		return nil, f.startErr
	}
	if f.startResult != nil {
		return f.startResult, nil
	}
	return &fakePluginClient{manifest: req.Manifest}, nil
}

func (f *fakeServiceHost) Client(int) (pluginClient, error) {
	if f.clientErr != nil {
		return nil, f.clientErr
	}
	return f.clientResult, nil
}

func (f *fakeServiceHost) Stop(installationID int) error {
	recordTestEvent(f.events, "stop")
	f.stopped = append(f.stopped, installationID)
	return nil
}

func (f *fakeServiceHost) Shutdown(context.Context) error {
	return nil
}

type fakePluginClient struct {
	pluginClient
	manifest              *pluginv1.PluginManifest
	configurationChecks   *pluginhost.ConfigurationChecksClient
	configurationCheckErr error
}

func (f *fakePluginClient) Manifest() *pluginv1.PluginManifest {
	return f.manifest
}

func (f *fakePluginClient) AuthProvider(string) (*pluginhost.AuthProviderClient, error) {
	return nil, nil
}

func (f *fakePluginClient) ConfigurationChecks() (*pluginhost.ConfigurationChecksClient, error) {
	if f.configurationCheckErr != nil {
		return nil, f.configurationCheckErr
	}
	return f.configurationChecks, nil
}

type fakeServiceInstallationStore struct {
	byID map[int]*Installation
	// mu guards every field: the resident supervisor reads the store from
	// several goroutines while a test mutates it.
	mu               sync.Mutex
	byPluginID       map[string][]*Installation
	createInputs     []CreateInstallationInput
	updateIDs        []int
	updateInputs     []UpdateInstallationInput
	deleteIDs        []int
	saveArchiveIDs   []int
	saveArchiveErr   error
	listCapabilities []*Capability
	// capabilitiesByID, when set, gives each installation its own
	// capabilities in place of listCapabilities.
	capabilitiesByID map[int][]*Capability
	events           *[]string
	// archives, when set, backs GetArchive for the archive cache; unset ids
	// report ErrArchiveNotFound.
	archives map[int]*InstallationArchive
}

func newFakeServiceInstallationStore(installations ...*Installation) *fakeServiceInstallationStore {
	store := &fakeServiceInstallationStore{
		byID:       make(map[int]*Installation, len(installations)),
		byPluginID: make(map[string][]*Installation),
	}
	for _, installation := range installations {
		if installation == nil {
			continue
		}
		cloned := *installation
		store.byID[cloned.ID] = &cloned
		store.byPluginID[cloned.PluginID] = append(store.byPluginID[cloned.PluginID], &cloned)
	}
	return store
}

// installedPluginStore holds manifest, written to disk, as enabled installation id.
func installedPluginStore(t *testing.T, id int, manifest *pluginv1.PluginManifest) *fakeServiceInstallationStore {
	t.Helper()
	return newFakeServiceInstallationStore(&Installation{
		ID: id, PluginID: manifest.GetPluginId(), Version: manifest.GetVersion(),
		InstallPath: writeInstalledPluginManifest(t, manifest), Enabled: true,
	})
}

func (s *fakeServiceInstallationStore) Create(_ context.Context, input CreateInstallationInput) (*Installation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	recordTestEvent(s.events, "create")
	s.createInputs = append(s.createInputs, input)
	id := len(s.byID) + 1
	installation := &Installation{
		ID:          id,
		PluginID:    input.PluginID,
		Version:     input.Version,
		InstallPath: input.InstallPath,
		Enabled:     input.Enabled,
	}
	s.byID[id] = installation
	s.byPluginID[input.PluginID] = append(s.byPluginID[input.PluginID], installation)
	return installation, nil
}

func (s *fakeServiceInstallationStore) SaveArchive(_ context.Context, installationID int, _ []byte, _ string, _ []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	recordTestEvent(s.events, "save_archive")
	s.saveArchiveIDs = append(s.saveArchiveIDs, installationID)
	return s.saveArchiveErr
}

func (s *fakeServiceInstallationStore) Update(_ context.Context, id int, input UpdateInstallationInput) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	recordTestEvent(s.events, "update")
	s.updateIDs = append(s.updateIDs, id)
	s.updateInputs = append(s.updateInputs, input)

	installation, ok := s.byID[id]
	if !ok {
		return nil
	}
	if input.Version != nil {
		installation.Version = *input.Version
	}
	if input.InstallPath != nil {
		installation.InstallPath = *input.InstallPath
	}
	enablementChanged := input.Enabled != nil && *input.Enabled != installation.Enabled
	if input.Enabled != nil {
		installation.Enabled = *input.Enabled
	}
	if input.Restart || enablementChanged {
		installation.RuntimeGeneration++
	}
	return nil
}

func (s *fakeServiceInstallationStore) Delete(_ context.Context, id int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	recordTestEvent(s.events, "delete")
	s.deleteIDs = append(s.deleteIDs, id)
	delete(s.byID, id)
	return nil
}

func (s *fakeServiceInstallationStore) GetByID(_ context.Context, id int) (*Installation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	installation, ok := s.byID[id]
	if !ok {
		return nil, ErrInstallationNotFound
	}
	cloned := *installation
	return &cloned, nil
}

func (s *fakeServiceInstallationStore) List(context.Context) ([]*Installation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	result := make([]*Installation, 0, len(s.byID))
	for _, installation := range s.byID {
		cloned := *installation
		result = append(result, &cloned)
	}
	return result, nil
}

func (s *fakeServiceInstallationStore) ListEnabled(_ context.Context) ([]*Installation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var result []*Installation
	for _, installation := range s.byID {
		if !installation.Enabled {
			continue
		}
		cloned := *installation
		result = append(result, &cloned)
	}
	slices.SortFunc(result, func(a, b *Installation) int { return cmp.Compare(a.ID, b.ID) })
	return result, nil
}

func (s *fakeServiceInstallationStore) ListByPluginID(_ context.Context, pluginID string) ([]*Installation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	list := s.byPluginID[pluginID]
	result := make([]*Installation, 0, len(list))
	for _, installation := range list {
		cloned := *installation
		result = append(result, &cloned)
	}
	return result, nil
}

func (s *fakeServiceInstallationStore) ListCapabilities(_ context.Context, id int) ([]*Capability, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.capabilitiesByID != nil {
		return s.capabilitiesByID[id], nil
	}
	return s.listCapabilities, nil
}

// ListEnabledWithCapabilityTypes mirrors ListCapabilities, whose fixed
// capability list applies to every installation in the fake.
func (s *fakeServiceInstallationStore) ListEnabledWithCapabilityTypes(ctx context.Context, capabilityTypes []string) ([]*Installation, error) {
	if s.capabilitiesByID != nil {
		enabled, err := s.ListEnabled(ctx)
		return slices.DeleteFunc(enabled, func(installation *Installation) bool {
			return !slices.ContainsFunc(s.capabilitiesByID[installation.ID], func(record *Capability) bool {
				return slices.Contains(capabilityTypes, record.Type)
			})
		}), err
	}
	matches := false
	for _, record := range s.listCapabilities {
		if record == nil {
			continue
		}
		for _, capabilityType := range capabilityTypes {
			if record.Type == capabilityType {
				matches = true
			}
		}
	}
	if !matches {
		return nil, nil
	}
	return s.ListEnabled(ctx)
}

func (s *fakeServiceInstallationStore) GetArchive(_ context.Context, installationID int) (*InstallationArchive, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if archive, ok := s.archives[installationID]; ok && archive != nil {
		return archive, nil
	}
	return nil, ErrArchiveNotFound
}

func writeInstalledPluginManifest(t testing.TB, manifest *pluginv1.PluginManifest) string {
	t.Helper()

	installDir := t.TempDir()
	installPath := filepath.Join(installDir, "plugin")
	if err := os.WriteFile(installPath, []byte("#!/bin/sh\nexit 0\n"), 0755); err != nil {
		t.Fatalf("WriteFile(%q) returned error: %v", installPath, err)
	}

	manifestBytes, err := protojson.Marshal(manifest)
	if err != nil {
		t.Fatalf("protojson.Marshal() returned error: %v", err)
	}
	if err := os.WriteFile(filepath.Join(installDir, "manifest.json"), manifestBytes, 0644); err != nil {
		t.Fatalf("WriteFile(manifest.json) returned error: %v", err)
	}

	return installPath
}

func writePluginArchive(t *testing.T, path string, manifest *pluginv1.PluginManifest) {
	t.Helper()

	binaryBytes := []byte("#!/bin/sh\nexit 0\n")
	manifestCopy := proto.Clone(manifest).(*pluginv1.PluginManifest)
	checksum := sha256.Sum256(binaryBytes)
	manifestCopy.Checksum = hex.EncodeToString(checksum[:])

	manifestBytes, err := protojson.Marshal(manifestCopy)
	if err != nil {
		t.Fatalf("protojson.Marshal() returned error: %v", err)
	}

	file, err := os.Create(path)
	if err != nil {
		t.Fatalf("Create(%q) returned error: %v", path, err)
	}
	defer file.Close()

	writer := zip.NewWriter(file)
	manifestEntry, err := writer.Create("manifest.json")
	if err != nil {
		t.Fatalf("Create(manifest.json) returned error: %v", err)
	}
	if _, err := manifestEntry.Write(manifestBytes); err != nil {
		t.Fatalf("Write(manifest.json) returned error: %v", err)
	}

	binaryEntry, err := writer.Create("plugin")
	if err != nil {
		t.Fatalf("Create(plugin) returned error: %v", err)
	}
	if _, err := binaryEntry.Write(binaryBytes); err != nil {
		t.Fatalf("Write(plugin) returned error: %v", err)
	}

	if err := writer.Close(); err != nil {
		t.Fatalf("Close() returned error: %v", err)
	}
}

func recordTestEvent(events *[]string, event string) {
	if events == nil {
		return
	}
	*events = append(*events, event)
}

func (f *fakeServiceHost) Running(_ int) bool {
	_, err := f.Client(0)
	return err == nil
}
