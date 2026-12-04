package plugins

import (
	"archive/zip"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"testing"
)

func TestPluginDownloadSizeLimit(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(maxPluginDownloadBytes+1))
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	installer := NewInstaller(nil, InstallerOptions{HTTPClient: server.Client()})
	_, err := installer.downloadArchive(t.Context(), server.URL)
	requirePackageError(t, err, "exceeds the 256 MiB size limit")
	requireTransient(t, err, false)
}

func TestCatalogIndexSizeLimit(t *testing.T) {
	server := packageErrorTestServer(t, http.StatusOK, make([]byte, 4<<20+1))
	catalog := &CatalogService{httpClient: server.Client()}
	_, err := catalog.fetchRepositoryIndex(t.Context(), server.URL, "the test catalog")
	requirePackageError(t, err, "exceeds the size limit")
}

func TestPackageDownloadLimitsUnknownLength(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.(http.Flusher).Flush()
		_, _ = w.Write([]byte("12345"))
	}))
	defer server.Close()

	for _, limit := range []int64{4, 5} {
		data, err := fetchPackageResourceLimited(t.Context(), server.Client(), server.URL, "the plugin", limit)
		if limit == 4 {
			if !errors.Is(err, errPackageResourceTooLarge) || data != nil {
				t.Fatalf("oversize response: data = %q, error = %v", data, err)
			}
		} else if err != nil || string(data) != "12345" {
			t.Fatalf("response at the limit: data = %q, error = %v", data, err)
		}
	}
}

func TestPluginArchiveLimits(t *testing.T) {
	// Use headers alone to test the expansion budget without allocating or
	// decompressing large entries.
	largeExpansion := &zip.File{FileHeader: zip.FileHeader{
		CompressedSize64:   512 << 10,
		UncompressedSize64: maxPluginArchiveEntryBytes + 1,
	}}
	fullEntry := &zip.File{FileHeader: zip.FileHeader{UncompressedSize64: maxPluginArchiveEntryBytes}}
	smallEntry := &zip.File{FileHeader: zip.FileHeader{UncompressedSize64: 1}}
	fullArchive := []*zip.File{fullEntry, fullEntry}
	if err := checkPluginArchiveLimits(fullArchive); err != nil {
		t.Fatalf("archive at the limits: %v", err)
	}
	for _, tc := range []struct {
		name  string
		files []*zip.File
	}{
		{name: "large expansion", files: []*zip.File{largeExpansion}},
		{name: "total expansion", files: append(fullArchive, smallEntry)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := checkPluginArchiveLimits(tc.files); !errors.Is(err, errPluginArchiveLimit) {
				t.Fatalf("checkPluginArchiveLimits() error = %v, want archive size limit", err)
			}
		})
	}
}

func TestInstallerAcceptsNormalPluginArchive(t *testing.T) {
	archivePath := filepath.Join(t.TempDir(), "plugin.zip")
	manifest := testPluginManifest(t, "silo.metadb", "1.0.0")
	writePluginArchive(t, archivePath, manifest)
	data, err := os.ReadFile(archivePath)
	if err != nil {
		t.Fatal(err)
	}
	server := packageErrorTestServer(t, http.StatusOK, data)
	store := newRecordingInstallationStore()
	installer := NewInstaller(store, InstallerOptions{BaseDir: t.TempDir(), HTTPClient: server.Client()})
	result, err := installer.InstallRemote(t.Context(), InstallArchiveRequest{ArchiveURL: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	if len(store.createInputs) != 1 || result.Installation.PluginID != manifest.GetPluginId() {
		t.Fatalf("expected one installed plugin %q, got %+v", manifest.GetPluginId(), result.Installation)
	}
	if _, err := os.Stat(result.Installation.InstallPath); err != nil {
		t.Fatal(err)
	}
}
