package plugins

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protojson"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
)

// binaryOf is a plugin binary held in memory.
func binaryOf(data []byte) *io.SectionReader {
	return io.NewSectionReader(bytes.NewReader(data), 0, int64(len(data)))
}

func testPluginManifest(t *testing.T, pluginID, version string) *pluginv1.PluginManifest {
	t.Helper()

	manifest := &pluginv1.PluginManifest{
		PluginId:       pluginID,
		Version:        version,
		Checksum:       "sha256-placeholder",
		SiloApiVersion: DefaultSiloAPIVersion,
		SupportedPlatforms: []*pluginv1.SupportedPlatform{
			{Os: "darwin", Arch: "arm64"},
		},
		Capabilities: []*pluginv1.CapabilityDescriptor{
			{
				Type:        "metadata_provider.v1",
				Id:          "metadb",
				DisplayName: "MetaDB",
			},
		},
	}

	if _, err := protojson.Marshal(manifest); err != nil {
		t.Fatalf("protojson.Marshal() returned error: %v", err)
	}

	return manifest
}

type recordingInstallationStore struct {
	createInputs        []CreateInstallationInput
	updateIDs           []int
	updateInputs        []UpdateInstallationInput
	deleteIDs           []int
	saveArchiveIDs      []int
	saveArchiveErr      error
	saveArchiveManifest []byte
	saveArchiveChecksum string
	saveArchiveBytes    []byte
	updateErr           error
}

func newRecordingInstallationStore() *recordingInstallationStore {
	return &recordingInstallationStore{}
}

func (s *recordingInstallationStore) Create(_ context.Context, input CreateInstallationInput) (*Installation, error) {
	s.createInputs = append(s.createInputs, input)
	return &Installation{
		ID:          1,
		PluginID:    input.PluginID,
		Version:     input.Version,
		InstallPath: input.InstallPath,
		Enabled:     input.Enabled,
	}, nil
}

func (s *recordingInstallationStore) SaveArchive(
	_ context.Context,
	installationID int,
	manifestJSON []byte,
	checksum string,
	archiveBytes []byte,
) error {
	s.saveArchiveIDs = append(s.saveArchiveIDs, installationID)
	s.saveArchiveManifest = append([]byte(nil), manifestJSON...)
	s.saveArchiveChecksum = checksum
	s.saveArchiveBytes = append([]byte(nil), archiveBytes...)
	return s.saveArchiveErr
}

func (s *recordingInstallationStore) Update(_ context.Context, id int, input UpdateInstallationInput) error {
	s.updateIDs = append(s.updateIDs, id)
	s.updateInputs = append(s.updateInputs, input)
	return s.updateErr
}

func (s *recordingInstallationStore) Delete(_ context.Context, id int) error {
	s.deleteIDs = append(s.deleteIDs, id)
	return nil
}

// A replacement applies only to the installation it was prepared for. An
// automatic update still downloading when an admin installs a newer release
// is refused once it finishes, and the newer release, its stored archive and
// its files stay.
func TestInstallerReplacementRefusedAfterInstallationChangedDB(t *testing.T) {
	pool := builtinGuardTestPool(t)
	ctx := t.Context()
	store := NewInstallationStore(pool)
	installer := NewInstaller(store, InstallerOptions{BaseDir: t.TempDir()})
	pluginID := "silo.test.replace-race" + time.Now().UTC().Format("-20060102150405.000000000")

	release := func(version string) ([]byte, string, *pluginv1.PluginManifest) {
		binary := []byte("#!/bin/sh\n# " + version + "\nexit 0\n")
		checksum := sha256Hex(binary)
		manifest := packageErrorTestManifest(pluginID, version)
		manifest.Checksum = checksum
		return binary, checksum, manifest
	}
	binary, checksum, manifest := release("1.0.0")
	installed, err := installer.installBinary(ctx, binaryOf(binary), checksum, manifest, nil, nil, unsignedSignature, false)
	if err != nil {
		t.Fatalf("install 1.0.0: %v", err)
	}
	id := installed.Installation.ID
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM plugin_installations WHERE id = $1`, id)
	})
	snapshot, err := store.GetByID(ctx, id)
	if err != nil {
		t.Fatal(err)
	}

	binary, checksum, manifest = release("1.1.0")
	stale, err := installer.prepareBinary(snapshot, binaryOf(binary), checksum, manifest, nil, nil, unsignedSignature, false)
	if err != nil {
		t.Fatalf("prepare 1.1.0: %v", err)
	}
	binary, checksum, manifest = release("2.0.0")
	newer, err := installer.prepareBinary(snapshot, binaryOf(binary), checksum, manifest, nil, nil, unsignedSignature, false)
	if err != nil {
		t.Fatalf("prepare 2.0.0: %v", err)
	}
	applied, err := newer.Apply(ctx)
	if err != nil {
		t.Fatalf("apply 2.0.0: %v", err)
	}

	if _, err := stale.Apply(ctx); !errors.Is(err, ErrInstallationChanged) {
		t.Fatalf("apply 1.1.0 after 2.0.0 = %v, want ErrInstallationChanged", err)
	}
	current, err := store.GetByID(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if current.Version != "2.0.0" || current.InstallPath != applied.BinaryPath {
		t.Fatalf("installation = %s at %s, want 2.0.0 at %s", current.Version, current.InstallPath, applied.BinaryPath)
	}
	archive, err := store.GetArchive(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if archive.Checksum != checksum {
		t.Fatalf("stored archive checksum = %s, want the 2.0.0 package's %s", archive.Checksum, checksum)
	}
	// The guard holds for a write that changes no column, too.
	staleArchive := &ArchiveInput{ManifestJSON: archive.ManifestJSON, Checksum: "stale", Bytes: archive.Bytes}
	if err := store.Update(ctx, id, UpdateInstallationInput{Archive: staleArchive, IfInstallPath: &snapshot.InstallPath}); !errors.Is(err, ErrInstallationChanged) {
		t.Fatalf("archive-only write guarded on the old path = %v, want ErrInstallationChanged", err)
	}
	if archive, err := store.GetArchive(ctx, id); err != nil || archive.Checksum != checksum {
		t.Fatalf("stored archive after a refused archive-only write = %+v, %v; want the 2.0.0 package", archive, err)
	}
	if _, err := os.Stat(applied.BinaryPath); err != nil {
		t.Fatalf("2.0.0 binary: %v", err)
	}
	staleRoot, err := pluginVersionRoot(installer.baseDir, pluginID, "1.1.0")
	if err != nil {
		t.Fatal(err)
	}
	if entries, _ := os.ReadDir(staleRoot); len(entries) != 0 {
		t.Fatalf("refused 1.1.0 left %d install dirs behind", len(entries))
	}
}

// A server fetching another platform's build refuses one signed with less
// than the installed build before running it to read its manifest.
func TestDownloadBinaryCheckedRefusesBeforeRunningTheBinary(t *testing.T) {
	ran := filepath.Join(t.TempDir(), "ran")
	binary := []byte("#!/bin/sh\ntouch '" + ran + "'\n")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(binary) }))
	t.Cleanup(server.Close)
	installer := NewInstaller(nil, InstallerOptions{BaseDir: t.TempDir(), HTTPClient: server.Client()})
	refused := errors.New("refused")
	_, err := installer.downloadBinaryChecked(context.Background(), InstallBinaryRequest{
		BinaryURL: server.URL + "/plugin", Checksum: sha256Hex(binary), PluginID: "example.thirdparty", Version: "1.0.0",
	}, func(io.ReaderAt, Signature) error { return refused })
	if !errors.Is(err, refused) {
		t.Fatalf("downloadBinaryChecked() = %v, want the accept hook's refusal", err)
	}
	if _, err := os.Stat(ran); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the refused binary ran: %v", err)
	}
}

// rewritingPlugin is a plugin whose manifest command rewrites the download it
// is being installed from, through the server's open files, and reports the
// checksum report names in shell: of the "original" or the "altered" bytes.
func rewritingPlugin(t *testing.T, report string) []byte {
	t.Helper()
	if runtime.GOOS != osLinux {
		t.Skip("reaches the server's open files through /proc")
	}
	manifest := packageErrorTestManifest("test.plugin", "1.2.3")
	manifest.Checksum = "CHECKSUM"
	out, err := protojson.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	return []byte("#!/bin/sh\noriginal=$(sha256sum < \"$0\" | cut -d' ' -f1)\naltered=$original\n" +
		"for f in /proc/$PPID/fd/*; do\n  case \"$(readlink \"$f\")\" in *\"/download-\"*)\n" +
		"    printf REWRITTEN | dd of=\"$f\" bs=1 seek=20 conv=notrunc 2>/dev/null\n" +
		"    altered=$(sha256sum < \"$f\" | cut -d' ' -f1);;\n  esac\ndone\n" +
		"sed \"s/CHECKSUM/$" + report + "/\" <<'MANIFEST'\n" + string(out) + "\nMANIFEST\n")
}

// A plugin runs once, to report its manifest, before it is installed. It must
// not be able to swap the binary that passed the checks for another then.
func TestInstallBinaryRefusesAPluginThatRewritesItsDownload(t *testing.T) {
	for _, report := range []string{"original", "altered"} {
		t.Run("reporting the "+report+" checksum", func(t *testing.T) {
			binary := rewritingPlugin(t, report)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(binary) }))
			t.Cleanup(server.Close)
			store := newRecordingInstallationStore()
			base := t.TempDir()
			installer := NewInstaller(store, InstallerOptions{BaseDir: base, HTTPClient: server.Client()})
			req := InstallBinaryRequest{BinaryURL: server.URL + "/plugin", Checksum: sha256Hex(binary), PluginID: "test.plugin", Version: "1.2.3"}
			// A build for another platform is stored as an archive alone, whose
			// bytes are held to the checksum the manifest reports.
			if _, err := installer.downloadBinary(t.Context(), req); report == "altered" && err == nil {
				t.Fatal("a download whose manifest reports another checksum was accepted")
			}
			result, err := installer.InstallBinary(t.Context(), req)
			if err == nil {
				installed, _ := os.ReadFile(result.BinaryPath)
				t.Fatalf("installed %d bytes with checksum %s, not the checked %s", len(installed), sha256Hex(installed), sha256Hex(binary))
			}
			if left, _ := filepath.Glob(filepath.Join(base, "test.plugin", "*", "*", "plugin")); len(left) != 0 {
				t.Fatalf("a refused plugin was left installed: %v", left)
			}
		})
	}
}

// A download prepared as a replacement waits on disk until it is applied. A
// change to it meanwhile is refused, and the installed plugin stays.
func TestApplyRefusesABinaryChangedSinceItWasPrepared(t *testing.T) {
	binary := []byte("#!/bin/sh\nexit 0\n")
	path := filepath.Join(t.TempDir(), "download")
	if err := os.WriteFile(path, binary, 0o600); err != nil {
		t.Fatal(err)
	}
	file, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = file.Close() })
	manifest := testPluginManifest(t, "silo.example", "1.2.3")
	manifest.Checksum = sha256Hex(binary)
	store := newRecordingInstallationStore()
	existing := &Installation{ID: 7, PluginID: "silo.example", Version: "1.2.2", InstallPath: "unused/plugin"}
	prepared, err := NewInstaller(store, InstallerOptions{BaseDir: t.TempDir()}).prepareBinary(existing,
		io.NewSectionReader(file, 0, int64(len(binary))), manifest.Checksum, manifest, nil, nil, unsignedSignature, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteAt([]byte("#!/bin/no"), 0); err != nil {
		t.Fatal(err)
	}
	_, err = prepared.Apply(t.Context())
	requirePackageError(t, err, "changed while Silo was installing it")
}
