package plugins

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"google.golang.org/protobuf/encoding/protojson"
)

func packageErrorTestManifest(pluginID, version string) *pluginv1.PluginManifest {
	return &pluginv1.PluginManifest{
		PluginId:           pluginID,
		Version:            version,
		Checksum:           strings.Repeat("a", 64),
		SiloApiVersion:     DefaultSiloAPIVersion,
		SupportedPlatforms: []*pluginv1.SupportedPlatform{{Os: "linux", Arch: "amd64"}},
		Capabilities: []*pluginv1.CapabilityDescriptor{
			{Type: "metadata_provider.v1", Id: "fixture", DisplayName: "Fixture"},
		},
	}
}

func packageErrorTestServer(t *testing.T, status int, body []byte) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = w.Write(body)
	}))
	t.Cleanup(server.Close)
	return server
}

// manifestScript is a plugin binary whose manifest command prints manifest
// with its own SHA-256 as the checksum, as the SDK does. When ranMarker is
// set, running it also creates that file, so a test can tell whether the
// installer executed the binary.
func manifestScript(t *testing.T, manifest *pluginv1.PluginManifest, ranMarker string) []byte {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("uses shell scripts")
	}
	manifest.Checksum = "CHECKSUM"
	out, err := protojson.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\n"
	if ranMarker != "" {
		script += "touch '" + ranMarker + "'\n"
	}
	return []byte(script + "sum=$( (sha256sum \"$0\" 2>/dev/null || shasum -a 256 \"$0\") | cut -d' ' -f1)\n" +
		"sed \"s/CHECKSUM/$sum/\" <<'MANIFEST'\n" + string(out) + "\nMANIFEST\n")
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func requirePackageError(t *testing.T, err error, want string) {
	t.Helper()
	if err == nil {
		t.Fatal("install succeeded, want a package error")
	}
	packageErr, ok := AsPackageError(err)
	if !ok {
		t.Fatalf("error %v is not a PackageError", err)
	}
	if !strings.Contains(packageErr.Message, want) {
		t.Fatalf("package error message = %q, want it to contain %q", packageErr.Message, want)
	}
}

func requireTransient(t *testing.T, err error, want bool) {
	t.Helper()
	packageErr, ok := AsPackageError(err)
	if !ok || packageErr.Transient != want {
		t.Fatalf("error %v transient = %v, want %v", err, ok && packageErr.Transient, want)
	}
}

type testZipEntry struct {
	name string
	data []byte
	dir  bool
	// lzma stores the entry as LZMA, which archive/zip can't decompress.
	lzma bool
	// unpacks, when set, is the unpacked size the entry declares instead of
	// len(data).
	unpacks uint64
}

var testBinaryEntry = testZipEntry{name: "plugin", data: []byte("#!/bin/sh\nexit 0\n")}

// writeTestPluginZip writes a valid silo.metadb manifest whose checksum
// matches testBinaryEntry, followed by entries in order.
func writeTestPluginZip(t *testing.T, path string, assets []*pluginv1.PackagedAsset, entries ...testZipEntry) {
	t.Helper()
	manifest := testPluginManifest(t, "silo.metadb", "0.0.36")
	manifest.Checksum = sha256Hex(testBinaryEntry.data)
	manifest.Assets = assets
	manifestBytes, err := protojson.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	var buffer bytes.Buffer
	archive := zip.NewWriter(&buffer)
	for _, entry := range append([]testZipEntry{{name: "manifest.json", data: manifestBytes}}, entries...) {
		header := &zip.FileHeader{Name: entry.name, Method: zip.Deflate}
		header.SetMode(0o644)
		if entry.dir {
			header.SetMode(fs.ModeDir | 0o755)
		}
		create := archive.CreateHeader
		if entry.lzma {
			header.Method = 14
			header.CompressedSize64 = uint64(len(entry.data))
			header.UncompressedSize64 = uint64(len(entry.data))
			create = archive.CreateRaw
		}
		if entry.unpacks != 0 {
			header.CompressedSize64 = uint64(len(entry.data))
			header.UncompressedSize64 = entry.unpacks
			create = archive.CreateRaw
		}
		writer, err := create(header)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := writer.Write(entry.data); err != nil {
			t.Fatal(err)
		}
	}
	if err := archive.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, buffer.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
}

// A download that does not hash to the catalog's checksum is refused before
// anything is written, with a reason the admin can read.
func TestInstallBinaryChecksumMismatchIsPackageError(t *testing.T) {
	server := packageErrorTestServer(t, http.StatusOK, []byte("tampered"))
	installer := NewInstaller(nil, InstallerOptions{BaseDir: t.TempDir(), HTTPClient: server.Client()})

	_, err := installer.InstallBinary(context.Background(), InstallBinaryRequest{
		BinaryURL: server.URL + "/plugin",
		Checksum:  sha256Hex([]byte("original")),
	})
	requirePackageError(t, err, "SHA-256 checksum")
	requireTransient(t, err, false)
}

// A catalog entry must not install a binary that says it is another plugin
// or another version: the catalog's identity decides which installation an
// install replaces.
func TestInstallBinaryRejectsBinaryNotListedByCatalog(t *testing.T) {
	for _, tc := range []struct {
		name     string
		manifest *pluginv1.PluginManifest
	}{
		{name: "other plugin", manifest: packageErrorTestManifest("silo.tmdb", "1.0.0")},
		{name: "other version", manifest: packageErrorTestManifest("test.plugin", "2.0.0")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := manifestScript(t, tc.manifest, "")
			server := packageErrorTestServer(t, http.StatusOK, body)
			installer := NewInstaller(nil, InstallerOptions{BaseDir: t.TempDir(), HTTPClient: server.Client()})
			_, err := installer.InstallBinary(context.Background(), InstallBinaryRequest{
				BinaryURL: server.URL + "/plugin",
				Checksum:  sha256Hex(body),
				PluginID:  "test.plugin",
				Version:   "1.0.0",
			})
			requirePackageError(t, err, "not the test.plugin 1.0.0 its catalog lists")
		})
	}
}

// numberedAssets returns count small entries.
func numberedAssets(count int) []testZipEntry {
	entries := make([]testZipEntry, count)
	for i := range entries {
		entries[i].name = fmt.Sprintf("assets/%d", i)
	}
	return entries
}

// An uploaded archive the installer would refuse is refused with its reason
// before an installed copy of the plugin is stopped.
func TestServiceInstallLocalRefusesBeforeStoppingInstalledPlugin(t *testing.T) {
	future := testPluginManifest(t, "silo.metadb", "0.0.36")
	future.SiloApiVersion = "v2"
	for _, tc := range []struct {
		name  string
		write func(t *testing.T, path string)
		want  string
	}{
		{name: "unsupported API", want: `needs Silo plugin API "v2"`, write: func(t *testing.T, path string) {
			writePluginArchive(t, path, future)
		}},
		// With the manifest and binary, one entry over the limit of 4096.
		{name: "too many entries", want: "too large when unpacked", write: func(t *testing.T, path string) {
			writeTestPluginZip(t, path, nil, append(numberedAssets(4095), testBinaryEntry)...)
		}},
		{name: "entry unpacks too large", want: "too large when unpacked", write: func(t *testing.T, path string) {
			writeTestPluginZip(t, path, nil, testBinaryEntry, testZipEntry{name: "a", unpacks: 256<<20 + 1})
		}},
		{name: "archive unpacks too large", want: "too large when unpacked", write: func(t *testing.T, path string) {
			writeTestPluginZip(t, path, nil, testBinaryEntry, testZipEntry{name: "a", unpacks: 256 << 20}, testZipEntry{name: "b", unpacks: 256 << 20})
		}},
		// Extraction writes each entry to its cleaned path, so a second entry
		// for the same file, on a case- or normalization-insensitive
		// filesystem too, would replace the one that was checked.
		{name: "manifest alias", want: "archive couldn't be read", write: func(t *testing.T, path string) {
			writeTestPluginZip(t, path, nil, testBinaryEntry, testZipEntry{name: "./manifest.json", data: []byte("not json")})
		}},
		{name: "binary case alias", want: "archive couldn't be read", write: func(t *testing.T, path string) {
			writeTestPluginZip(t, path, nil, testBinaryEntry, testZipEntry{name: "Plugin", data: []byte("other bytes")})
		}},
		{name: "asset normalization alias", want: "archive couldn't be read", write: func(t *testing.T, path string) {
			writeTestPluginZip(t, path, []*pluginv1.PackagedAsset{{Path: "web/caf\u00e9.js"}}, testBinaryEntry,
				testZipEntry{name: "web/caf\u00e9.js", data: []byte("checked")}, testZipEntry{name: "web/cafe\u0301.js", data: []byte("other")})
		}},
		// Assets are first decompressed when the archive is extracted,
		// which happens after the installed plugin is stopped.
		{name: "asset that can't be decompressed", want: "archive couldn't be read", write: func(t *testing.T, path string) {
			writeTestPluginZip(t, path, []*pluginv1.PackagedAsset{{Path: "web/app.js"}}, testBinaryEntry,
				testZipEntry{name: "web/app.js", data: []byte("not lzma"), lzma: true})
		}},
		{name: "binary directory", want: "archive couldn't be read", write: func(t *testing.T, path string) {
			writeTestPluginZip(t, path, nil, testZipEntry{name: "plugin", data: testBinaryEntry.data, dir: true})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			archivePath := filepath.Join(t.TempDir(), "plugin.zip")
			tc.write(t, archivePath)
			events := []string{}
			store := newFakeServiceInstallationStore(&Installation{ID: 7, PluginID: "silo.metadb", Version: "0.0.34", InstallPath: t.TempDir(), Enabled: true})
			store.events = &events
			service := &Service{
				installations: store,
				installer:     NewInstaller(store, InstallerOptions{BaseDir: t.TempDir()}),
				host:          &fakeServiceHost{events: &events},
			}
			_, err := service.InstallLocal(context.Background(), InstallArchiveRequest{ArchivePath: archivePath})
			requirePackageError(t, err, tc.want)
			if len(events) != 0 {
				t.Fatalf("refused upload touched the installed plugin: %v", events)
			}
		})
	}
}

// Reading the manifest runs the package's binary before an admin enables it,
// so it gets the plugin environment, not the server's, including when the
// server has no variable the plugin environment keeps.
func TestLoadManifestFromBinaryWithholdsServerEnvironment(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses shell scripts")
	}
	for _, onlyHostVariable := range []bool{false, true} {
		if onlyHostVariable {
			for _, kv := range os.Environ() {
				name, _, _ := strings.Cut(kv, "=")
				t.Setenv(name, "")
				_ = os.Unsetenv(name)
			}
		}
		t.Setenv("SILO_TEST_HOST_ONLY", "secret")
		seen := filepath.Join(t.TempDir(), "seen")
		script := "#!/bin/sh\nprintf '%s' \"${SILO_TEST_HOST_ONLY-absent}\" > '" + seen + "'\n"
		installer := NewInstaller(nil, InstallerOptions{BaseDir: t.TempDir()})
		_, _, _ = installer.loadManifestFromBinary(t.Context(), binaryOf([]byte(script)), sha256Hex([]byte(script)))
		got, err := os.ReadFile(seen)
		if err != nil {
			t.Fatalf("only host variable %v: manifest command did not run: %v", onlyHostVariable, err)
		}
		if string(got) != "absent" {
			t.Fatalf("only host variable %v: manifest command saw SILO_TEST_HOST_ONLY=%q, want it absent", onlyHostVariable, got)
		}
	}
}
