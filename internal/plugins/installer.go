package plugins

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	publicmanifest "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/manifest"

	"google.golang.org/protobuf/encoding/protojson"

	"github.com/Silo-Server/silo-server/internal/pluginhost"
)

type InstallArchiveRequest struct {
	automatic    bool
	ArchivePath  string
	ArchiveURL   string
	RepositoryID *int
	// PluginID and Version, when set, are what the catalog lists; see
	// InstallBinaryRequest.
	PluginID string
	Version  string
}

type InstallBinaryRequest struct {
	automatic    bool
	BinaryURL    string
	Checksum     string // expected SHA-256 hex checksum
	RepositoryID *int
	// PluginID and Version, when set, are what the catalog lists. A binary
	// whose own manifest names another plugin or version is refused, so a
	// catalog entry cannot install or replace a different plugin. They also
	// select the release signature policy.
	PluginID string
	Version  string
	// BundleURL is the release's Sigstore bundle; empty when the catalog
	// lists none.
	BundleURL string
	// BundleURLErr is set when the catalog's bundle_url doesn't resolve.
	// BundleURL is then empty, and the signature check treats the bundle as
	// failed.
	BundleURLErr error
	// SourceRepoURL is the catalog's repo_url, which the advisory signature
	// policy checks a third-party release against.
	SourceRepoURL string
	// Provisioning requires a verified first-party release independently of
	// the server's policy for ordinary catalog installs.
	requireVerified bool
}

type InstallResult struct {
	Installation *Installation
	Manifest     *pluginv1.PluginManifest
	BinaryPath   string
	ManifestPath string
}

type InstallerOptions struct {
	BaseDir    string
	HTTPClient *http.Client
	// Signatures is the release signature policy, shared with the catalog
	// service. Nil checks signatures without enforcing them.
	Signatures *SignatureChecker
}

type installationStore interface {
	Create(ctx context.Context, input CreateInstallationInput) (*Installation, error)
	Update(ctx context.Context, id int, input UpdateInstallationInput) error
}

type Installer struct {
	installations installationStore
	store         *InstallationStore
	baseDir       string
	httpClient    *http.Client
	signatures    *SignatureChecker
}

func NewInstaller(installations installationStore, opts InstallerOptions) *Installer {
	httpClient := opts.HTTPClient
	if httpClient == nil {
		httpClient = newPackageFetchClient(defaultPackageFetchTimeouts)
	}
	baseDir := opts.BaseDir
	if baseDir == "" {
		baseDir = filepath.Join(os.TempDir(), "silo-plugins")
	}
	signatures := opts.Signatures
	if signatures == nil {
		signatures = NewSignatureChecker(SignatureCheckerOptions{CacheRoot: baseDir})
	}
	store, _ := installations.(*InstallationStore)
	return &Installer{
		installations: installations,
		store:         store,
		baseDir:       baseDir,
		httpClient:    httpClient,
		signatures:    signatures,
	}
}

func (i *Installer) InstallLocal(ctx context.Context, req InstallArchiveRequest) (*InstallResult, error) {
	if req.ArchivePath == "" {
		return nil, fmt.Errorf("archive path is required")
	}
	data, err := os.ReadFile(req.ArchivePath)
	if err != nil {
		return nil, fmt.Errorf("read archive %q: %w", req.ArchivePath, err)
	}
	return i.installArchive(ctx, data, req)
}

func (i *Installer) InstallRemote(ctx context.Context, req InstallArchiveRequest) (*InstallResult, error) {
	if req.ArchiveURL == "" {
		return nil, fmt.Errorf("archive url is required")
	}
	data, err := i.downloadArchive(ctx, req.ArchiveURL)
	if err != nil {
		return nil, err
	}
	return i.installArchive(ctx, data, req)
}

func (i *Installer) downloadArchive(ctx context.Context, archiveURL string) ([]byte, error) {
	return fetchPackageResource(ctx, i.httpClient, archiveURL, "the plugin")
}

func (i *Installer) InstallBinary(ctx context.Context, req InstallBinaryRequest) (*InstallResult, error) {
	if req.BinaryURL == "" {
		return nil, fmt.Errorf("binary url is required")
	}
	if req.Checksum == "" {
		return nil, fmt.Errorf("binary checksum is required")
	}
	pkg, err := i.downloadBinary(ctx, req)
	if err != nil {
		return nil, err
	}
	defer pkg.close()
	return i.installBinary(ctx, pkg.binary, pkg.checksum, pkg.manifest, pkg.manifestJSON, req.RepositoryID, pkg.signature, req.automatic)
}

// PreparedReplacement is a downloaded package that passed the checks an
// installer runs before it writes anything. Apply replaces the installation
// it was prepared for, and returns ErrInstallationChanged without writing
// when another install or update replaced that installation's package first.
//
// Close it once it is applied or dropped: it can hold the downloaded binary's
// file, whose disk space is free only then.
type PreparedReplacement struct {
	apply func(ctx context.Context) (*InstallResult, error)
	file  *os.File
}

// Close releases the package. Apply must not be called after it.
func (p *PreparedReplacement) Close() {
	if p.file != nil {
		_ = p.file.Close()
	}
}

// Apply replaces the installation with the prepared package.
func (p *PreparedReplacement) Apply(ctx context.Context) (*InstallResult, error) {
	return p.apply(ctx)
}

// checkUnchanged refuses a replacement prepared against existing when the
// installation now holds another package, as when an admin's install finished
// while an automatic update downloaded. Callers run it before stopping the
// plugin so the newer release keeps running; Apply refuses a change that
// lands after it.
func checkUnchanged(ctx context.Context, getByID func(context.Context, int) (*Installation, error), existing *Installation) error {
	current, err := getByID(ctx, existing.ID)
	if err != nil {
		return err
	}
	if current.InstallPath != existing.InstallPath {
		return ErrInstallationChanged
	}
	return nil
}

// PrepareCatalogReplacement downloads and checks target's package as a
// replacement for existing, leaving the installation and its process alone.
// A package refused here never needs the running plugin stopped.
func (i *Installer) PrepareCatalogReplacement(ctx context.Context, existing *Installation, target *ResolvedCatalogInstall) (*PreparedReplacement, error) {
	if existing == nil {
		return nil, errors.New("existing installation is required")
	}
	if target == nil {
		return nil, errors.New("catalog install target is required")
	}
	if target.LegacyArchive {
		return i.prepareArchiveReplacement(ctx, existing, target.ArchiveRequest())
	}
	return i.prepareBinaryReplacement(ctx, existing, target.BinaryRequest())
}

func (i *Installer) prepareArchiveReplacement(ctx context.Context, existing *Installation, req InstallArchiveRequest) (*PreparedReplacement, error) {
	if req.ArchiveURL == "" {
		return nil, errors.New("archive url is required")
	}
	data, err := i.downloadArchive(ctx, req.ArchiveURL)
	if err != nil {
		return nil, err
	}
	return i.prepareArchive(existing, data, req)
}

func (i *Installer) prepareBinaryReplacement(ctx context.Context, existing *Installation, req InstallBinaryRequest) (*PreparedReplacement, error) {
	if req.BinaryURL == "" {
		return nil, errors.New("binary url is required")
	}
	if req.Checksum == "" {
		return nil, errors.New("binary checksum is required")
	}
	pkg, err := i.downloadBinary(ctx, req)
	if err != nil {
		return nil, err
	}
	prepared, err := i.prepareBinary(existing, pkg.binary, pkg.checksum, pkg.manifest, pkg.manifestJSON, req.RepositoryID, pkg.signature, req.automatic)
	if err != nil {
		pkg.close()
		return nil, err
	}
	prepared.file = pkg.file
	return prepared, nil
}

// downloadedBinary is a catalog binary that passed every check before
// installation.
type downloadedBinary struct {
	binary       *io.SectionReader
	file         *os.File // holds binary; nil when nothing needs closing
	checksum     string
	manifest     *pluginv1.PluginManifest
	manifestJSON []byte
	signature    Signature
}

func (b *downloadedBinary) close() {
	if b.file != nil {
		_ = b.file.Close()
	}
}

// wholeBinary returns a reader of all of binary, wherever earlier reads left
// it. Plugin binaries are passed as sections, of a downloaded or uploaded
// file, so that none is read into memory.
func wholeBinary(binary *io.SectionReader) *io.SectionReader {
	return io.NewSectionReader(binary, 0, binary.Size())
}

// writeBinary copies binary to path, refusing any bytes but those with the
// checksum the package was checked by. The file behind binary can change after
// the checks: a plugin runs as the server's own user, first to report its
// manifest, and can reach the server's open files.
func writeBinary(path string, binary *io.SectionReader, checksum string) error {
	hash := sha256.New()
	if err := writeFileFrom(path, io.TeeReader(wholeBinary(binary), hash), 0o755); err != nil {
		return err
	}
	if actual := hex.EncodeToString(hash.Sum(nil)); actual != checksum {
		return packageError(fmt.Errorf("plugin binary changed after it was checked: expected %s, got %s", checksum, actual), packageChangedMessage)
	}
	return nil
}

const packageChangedMessage = "The plugin's file changed while Silo was installing it, so Silo didn't install it."

// checkReportedChecksum refuses a binary whose own manifest names another
// checksum than the one it was checked by. Building its archive then proves
// the archived bytes too: openPluginArchive holds them to the manifest's.
func checkReportedChecksum(manifest *pluginv1.PluginManifest, checksum string) error {
	if manifest.GetChecksum() == checksum {
		return nil
	}
	return packageError(fmt.Errorf("plugin manifest reports checksum %q for a binary with %s", manifest.GetChecksum(), checksum),
		"The plugin's manifest doesn't match its file, so Silo didn't install it.")
}

// downloadBinary downloads a catalog binary and checks it in an order that
// keeps an unproven first-party binary from running: the SHA-256, then the
// release signature, and only then the manifest read, which executes the
// binary. The manifest's own plugin ID and version must then be the
// catalog's, which ties the binary to the signed tag the policy named.
func (i *Installer) downloadBinary(ctx context.Context, req InstallBinaryRequest) (*downloadedBinary, error) {
	return i.downloadBinaryChecked(ctx, req, nil)
}

// downloadBinaryChecked is downloadBinary with accept, when set, run on the
// binary and its signature result before the binary runs.
func (i *Installer) downloadBinaryChecked(ctx context.Context, req InstallBinaryRequest, accept func(binary io.ReaderAt, signature Signature) error) (_ *downloadedBinary, err error) {
	file, checksum, err := fetchPackageFile(ctx, i.httpClient, req.BinaryURL, "the plugin", i.baseDir)
	if err != nil {
		return nil, err
	}

	defer func() {
		if err != nil {
			_ = file.Close()
		}
	}()
	info, err := file.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat plugin download: %w", err)
	}
	binary := io.NewSectionReader(file, 0, info.Size())

	actualChecksum := hex.EncodeToString(checksum[:])
	if actualChecksum != req.Checksum {
		return nil, packageError(fmt.Errorf("binary checksum mismatch: expected %s, got %s", req.Checksum, actualChecksum),
			"The downloaded plugin doesn't match the SHA-256 checksum its catalog lists, so Silo didn't install it.")
	}

	signature, err := i.signatures.checkBinary(ctx, req, checksum[:], func(ctx context.Context, bundleURL string) ([]byte, error) {
		return fetchSignatureBundle(ctx, i.httpClient, bundleURL)
	})
	if err != nil {
		return nil, err
	}
	if req.requireVerified && signature.State != SignatureStateVerified {
		return nil, packageError(ErrProvisionPackageUntrusted, signatureInvalidMessage)
	}
	if accept != nil {
		if err := accept(binary, signature); err != nil {
			return nil, err
		}
	}

	manifest, manifestJSON, err := i.loadManifestFromBinary(ctx, binary, actualChecksum)
	if err != nil {
		return nil, err
	}
	if err := checkReportedChecksum(manifest, actualChecksum); err != nil {
		return nil, err
	}
	if err := checkCatalogIdentity(manifest, req.PluginID, req.Version); err != nil {
		return nil, err
	}

	return &downloadedBinary{binary: binary, file: file, checksum: actualChecksum, manifest: manifest, manifestJSON: manifestJSON, signature: signature}, nil
}

// binaryReplacement is a binary package that passed every check for
// replacing an installation; only writing it is left.
type binaryReplacement struct {
	automatic     bool
	existing      *Installation
	binary        *io.SectionReader
	checksum      string
	manifest      *pluginv1.PluginManifest
	manifestBytes []byte
	archiveBytes  []byte
	installRoot   string
	capabilities  []Capability
	repositoryID  *int
	signature     Signature
}

// prepareBinary checks a binary package as a replacement for existing,
// writing nothing. Apply then replaces existing in place with it, from
// repositoryID, nil for an uploaded binary. The row then names the new source
// and the new package's signature: trust that depends on where a package came
// from, such as a first-party watch provider keeping its built-in key, must
// not carry over to a package from elsewhere.
func (i *Installer) prepareBinary(
	existing *Installation,
	binary *io.SectionReader,
	checksum string,
	manifest *pluginv1.PluginManifest,
	manifestJSON []byte,
	repositoryID *int,
	signature Signature,
	automatic bool,
) (*PreparedReplacement, error) {
	if existing == nil {
		return nil, errors.New("existing installation is required")
	}
	if binary == nil || binary.Size() == 0 {
		return nil, errors.New("binary data is required")
	}
	if checksum == "" {
		return nil, errors.New("binary checksum is required")
	}
	if manifest == nil {
		return nil, errors.New("plugin manifest is required")
	}
	if err := ValidateManifest(manifest); err != nil {
		return nil, err
	}
	if err := checkReplacementIdentity(manifest, existing); err != nil {
		return nil, err
	}

	manifestBytes, err := binaryManifestBytes(manifest, manifestJSON)
	if err != nil {
		return nil, err
	}
	archiveBytes, err := buildBinaryPluginArchive(manifestBytes, binary)
	if err != nil {
		return nil, fmt.Errorf("package plugin archive: %w", err)
	}
	installRoot, err := pluginVersionRoot(i.baseDir, manifest.GetPluginId(), manifest.GetVersion())
	if err != nil {
		return nil, err
	}
	capabilities, err := CapabilityRecordsFromManifest(manifest)
	if err != nil {
		return nil, err
	}
	replacement := &binaryReplacement{
		automatic:     automatic,
		existing:      existing,
		binary:        binary,
		checksum:      checksum,
		manifest:      manifest,
		manifestBytes: manifestBytes,
		archiveBytes:  archiveBytes,
		installRoot:   installRoot,
		capabilities:  capabilities,
		repositoryID:  repositoryID,
		signature:     signature,
	}
	return &PreparedReplacement{apply: func(ctx context.Context) (*InstallResult, error) {
		return i.writeBinaryReplacement(ctx, replacement)
	}}, nil
}

func (i *Installer) writeBinaryReplacement(ctx context.Context, r *binaryReplacement) (*InstallResult, error) {
	existing, binary, checksum, manifest := r.existing, r.binary, r.checksum, r.manifest
	manifestBytes, archiveBytes, installRoot := r.manifestBytes, r.archiveBytes, r.installRoot
	capabilities, repositoryID := r.capabilities, r.repositoryID
	if err := os.MkdirAll(installRoot, 0755); err != nil {
		return nil, fmt.Errorf("create plugin install root %q: %w", installRoot, err)
	}

	installDir, err := os.MkdirTemp(installRoot, "install-")
	if err != nil {
		return nil, fmt.Errorf("create plugin install dir in %q: %w", installRoot, err)
	}
	keepInstallDir := false
	defer func() {
		if keepInstallDir {
			return
		}
		_ = os.RemoveAll(installDir)
	}()

	binaryPath := filepath.Join(installDir, "plugin")
	manifestPath := filepath.Join(installDir, "manifest.json")

	if err := writeBinary(binaryPath, binary, checksum); err != nil {
		return nil, fmt.Errorf("write plugin binary %q: %w", binaryPath, err)
	}
	if err := os.WriteFile(manifestPath, manifestBytes, 0644); err != nil {
		return nil, fmt.Errorf("write plugin manifest %q: %w", manifestPath, err)
	}

	version := manifest.GetVersion()
	availableVersion := ""
	signature := r.signature
	if err := i.installations.Update(ctx, existing.ID, UpdateInstallationInput{
		automatic:        r.automatic,
		Version:          &version,
		InstallPath:      &binaryPath,
		AvailableVersion: &availableVersion,
		Capabilities:     capabilities,
		SetRepository:    true,
		RepositoryID:     repositoryID,
		Signature:        &signature,
		Archive:          &ArchiveInput{ManifestJSON: manifestBytes, Checksum: checksum, Bytes: archiveBytes},
		IfInstallPath:    &existing.InstallPath,
	}); err != nil {
		return nil, fmt.Errorf("update replacement plugin installation: %w", err)
	}

	if filepath.Clean(filepath.Dir(existing.InstallPath)) != filepath.Clean(installDir) {
		_ = removeInstallationFiles(i.baseDir, existing)
	}

	keepInstallDir = true

	updated := *existing
	updated.Version = version
	updated.InstallPath = binaryPath
	updated.RepositoryID = repositoryID
	updated.Signature = signature
	// Changing the version cleared the stored refused update.
	updated.UpdateFailure = nil

	return &InstallResult{
		Installation: &updated,
		Manifest:     manifest,
		BinaryPath:   binaryPath,
		ManifestPath: manifestPath,
	}, nil
}

// archiveReplacement is a zip archive that passed every check for replacing
// an installation; only writing it is left.
type archiveReplacement struct {
	automatic     bool
	existing      *Installation
	data          []byte
	reader        *zip.Reader
	manifest      *pluginv1.PluginManifest
	manifestBytes []byte
	installRoot   string
	capabilities  []Capability
	repositoryID  *int
}

// prepareArchive checks a zip archive as a replacement for existing, writing
// nothing. Every entry is read once here, so one that can't be decompressed
// is refused before the installed plugin is stopped rather than during
// extraction.
func (i *Installer) prepareArchive(existing *Installation, data []byte, req InstallArchiveRequest) (*PreparedReplacement, error) {
	if existing == nil {
		return nil, errors.New("existing installation is required")
	}
	reader, manifestBytes, manifest, err := openInstallArchive(data, req)
	if err != nil {
		return nil, err
	}
	if err := checkReplacementIdentity(manifest, existing); err != nil {
		return nil, err
	}
	for _, file := range reader.File {
		if file.FileInfo().IsDir() {
			continue
		}
		if err := copyZipFile(io.Discard, file); err != nil {
			return nil, packageError(err, "The plugin archive couldn't be read.")
		}
	}
	installRoot, err := pluginVersionRoot(i.baseDir, manifest.GetPluginId(), manifest.GetVersion())
	if err != nil {
		return nil, err
	}
	capabilities, err := CapabilityRecordsFromManifest(manifest)
	if err != nil {
		return nil, err
	}
	replacement := &archiveReplacement{
		automatic:     req.automatic,
		existing:      existing,
		data:          data,
		reader:        reader,
		manifest:      manifest,
		manifestBytes: manifestBytes,
		installRoot:   installRoot,
		capabilities:  capabilities,
		repositoryID:  req.RepositoryID,
	}
	return &PreparedReplacement{apply: func(ctx context.Context) (*InstallResult, error) {
		return i.writeArchiveReplacement(ctx, replacement)
	}}, nil
}

func (i *Installer) writeArchiveReplacement(ctx context.Context, r *archiveReplacement) (*InstallResult, error) {
	existing, data, reader, manifest := r.existing, r.data, r.reader, r.manifest
	manifestBytes, installRoot := r.manifestBytes, r.installRoot
	capabilities, repositoryID := r.capabilities, r.repositoryID
	if err := os.MkdirAll(installRoot, 0755); err != nil {
		return nil, fmt.Errorf("create plugin install root %q: %w", installRoot, err)
	}

	installDir, err := os.MkdirTemp(installRoot, "install-")
	if err != nil {
		return nil, fmt.Errorf("create plugin install dir in %q: %w", installRoot, err)
	}
	keepInstallDir := false
	defer func() {
		if keepInstallDir {
			return
		}
		_ = os.RemoveAll(installDir)
	}()

	binaryPath := filepath.Join(installDir, "plugin")
	manifestPath := filepath.Join(installDir, "manifest.json")

	if err := extractArchiveFiles(reader, installDir); err != nil {
		return nil, err
	}

	version := manifest.GetVersion()
	availableVersion := ""
	// An archive, uploaded or downloaded, carries no release signature.
	unsigned := unsignedSignature
	if err := i.installations.Update(ctx, existing.ID, UpdateInstallationInput{
		automatic:        r.automatic,
		Version:          &version,
		InstallPath:      &binaryPath,
		AvailableVersion: &availableVersion,
		Capabilities:     capabilities,
		SetRepository:    true,
		RepositoryID:     repositoryID,
		Signature:        &unsigned,
		Archive:          &ArchiveInput{ManifestJSON: manifestBytes, Checksum: manifest.GetChecksum(), Bytes: data},
		IfInstallPath:    &existing.InstallPath,
	}); err != nil {
		return nil, fmt.Errorf("update replacement plugin installation: %w", err)
	}

	if filepath.Clean(filepath.Dir(existing.InstallPath)) != filepath.Clean(installDir) {
		_ = removeInstallationFiles(i.baseDir, existing)
	}

	keepInstallDir = true

	updated := *existing
	updated.Version = version
	updated.InstallPath = binaryPath
	updated.RepositoryID = repositoryID
	updated.Signature = unsigned
	// Changing the version cleared the stored refused update.
	updated.UpdateFailure = nil

	return &InstallResult{
		Installation: &updated,
		Manifest:     manifest,
		BinaryPath:   binaryPath,
		ManifestPath: manifestPath,
	}, nil
}

func (i *Installer) installBinary(ctx context.Context, binary *io.SectionReader, checksum string, manifest *pluginv1.PluginManifest, manifestJSON []byte, repositoryID *int, signature Signature, automatic bool) (*InstallResult, error) {
	manifestBytes, err := binaryManifestBytes(manifest, manifestJSON)
	if err != nil {
		return nil, err
	}
	archiveBytes, err := buildBinaryPluginArchive(manifestBytes, binary)
	if err != nil {
		return nil, fmt.Errorf("package plugin archive: %w", err)
	}

	installRoot, err := pluginVersionRoot(i.baseDir, manifest.GetPluginId(), manifest.GetVersion())
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(installRoot, 0755); err != nil {
		return nil, fmt.Errorf("create plugin install root %q: %w", installRoot, err)
	}

	installDir, err := os.MkdirTemp(installRoot, "install-")
	if err != nil {
		return nil, fmt.Errorf("create plugin install dir in %q: %w", installRoot, err)
	}
	keepInstallDir := false
	defer func() {
		if keepInstallDir {
			return
		}
		_ = os.RemoveAll(installDir)
	}()

	binaryPath := filepath.Join(installDir, "plugin")
	manifestPath := filepath.Join(installDir, "manifest.json")

	if err := writeBinary(binaryPath, binary, checksum); err != nil {
		return nil, fmt.Errorf("write plugin binary %q: %w", binaryPath, err)
	}
	if err := os.WriteFile(manifestPath, manifestBytes, 0644); err != nil {
		return nil, fmt.Errorf("write plugin manifest %q: %w", manifestPath, err)
	}

	capabilities, err := CapabilityRecordsFromManifest(manifest)
	if err != nil {
		return nil, err
	}

	createInput := CreateInstallationInput{
		automatic:    automatic,
		PluginID:     manifest.GetPluginId(),
		Version:      manifest.GetVersion(),
		InstallPath:  binaryPath,
		Enabled:      true,
		Capabilities: capabilities,
		Signature:    signature,
		Archive:      ArchiveInput{ManifestJSON: manifestBytes, Checksum: checksum, Bytes: archiveBytes},
	}
	if repositoryID != nil {
		createInput.RepositoryID = *repositoryID
	}

	installation, err := i.installations.Create(ctx, createInput)
	if err != nil {
		return nil, fmt.Errorf("persist plugin installation: %w", err)
	}

	keepInstallDir = true

	return &InstallResult{
		Installation: installation,
		Manifest:     manifest,
		BinaryPath:   binaryPath,
		ManifestPath: manifestPath,
	}, nil
}

// binaryManifestBytes returns the manifest.json to store for a binary install:
// the plugin's own manifest output when there is one, so fields this server's
// SDK doesn't know survive for a later server that does, and otherwise the
// manifest serialized.
func binaryManifestBytes(manifest *pluginv1.PluginManifest, manifestJSON []byte) ([]byte, error) {
	if manifestJSON != nil {
		return manifestJSON, nil
	}
	manifestBytes, err := protojson.Marshal(manifest)
	if err != nil {
		return nil, fmt.Errorf("serialize plugin manifest: %w", err)
	}
	return manifestBytes, nil
}

func (i *Installer) installArchive(ctx context.Context, data []byte, req InstallArchiveRequest) (*InstallResult, error) {
	repositoryID := req.RepositoryID
	reader, manifestBytes, manifest, err := openInstallArchive(data, req)
	if err != nil {
		return nil, err
	}

	installRoot, err := pluginVersionRoot(i.baseDir, manifest.GetPluginId(), manifest.GetVersion())
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(installRoot, 0755); err != nil {
		return nil, fmt.Errorf("create plugin install root %q: %w", installRoot, err)
	}

	installDir, err := os.MkdirTemp(installRoot, "install-")
	if err != nil {
		return nil, fmt.Errorf("create plugin install dir in %q: %w", installRoot, err)
	}
	keepInstallDir := false
	defer func() {
		if keepInstallDir {
			return
		}
		_ = os.RemoveAll(installDir)
	}()

	binaryPath := filepath.Join(installDir, "plugin")
	manifestPath := filepath.Join(installDir, "manifest.json")
	capabilities, err := CapabilityRecordsFromManifest(manifest)
	if err != nil {
		return nil, err
	}

	if err := extractArchiveFiles(reader, installDir); err != nil {
		return nil, err
	}

	createInput := CreateInstallationInput{
		automatic:    req.automatic,
		PluginID:     manifest.GetPluginId(),
		Version:      manifest.GetVersion(),
		InstallPath:  binaryPath,
		Enabled:      true,
		Capabilities: capabilities,
		// An archive, uploaded or downloaded, carries no release signature.
		Signature: unsignedSignature,
		Archive:   ArchiveInput{ManifestJSON: manifestBytes, Checksum: manifest.GetChecksum(), Bytes: data},
	}
	if repositoryID != nil {
		createInput.RepositoryID = *repositoryID
	}

	installation, err := i.installations.Create(ctx, createInput)
	if err != nil {
		return nil, fmt.Errorf("persist plugin installation: %w", err)
	}

	keepInstallDir = true

	return &InstallResult{
		Installation: installation,
		Manifest:     manifest,
		BinaryPath:   binaryPath,
		ManifestPath: manifestPath,
	}, nil
}

func LoadManifestBytes(data []byte) (*pluginv1.PluginManifest, error) {
	manifest, err := publicmanifest.Load(data)
	if err != nil {
		return nil, err
	}
	if err := ValidateManifest(manifest); err != nil {
		return nil, err
	}
	return manifest, nil
}

// loadManifestFromBinary runs the plugin's manifest command and returns the
// manifest it prints, both decoded and as printed.
func (i *Installer) loadManifestFromBinary(ctx context.Context, binary *io.SectionReader, checksum string) (*pluginv1.PluginManifest, []byte, error) {
	stage, err := newProvisionPackageStage(i.baseDir)
	if err != nil {
		return nil, nil, fmt.Errorf("create temp dir for binary manifest: %w", err)
	}
	defer func() { _ = stage.remove() }()

	tmpBinary := filepath.Join(stage.dir, "plugin")
	if err := writeBinary(tmpBinary, binary, checksum); err != nil {
		return nil, nil, fmt.Errorf("write temp binary for manifest: %w", err)
	}

	execCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	manifestOut, err := pluginhost.ManifestOutput(execCtx, tmpBinary)
	if err != nil {
		if ctx.Err() != nil {
			return nil, nil, fmt.Errorf("execute plugin manifest command: %w", ctx.Err())
		}
		runErr := fmt.Errorf("execute plugin manifest command: %w", err)
		// Only a binary that ran and failed (or timed out), or that isn't an
		// executable for this platform, is the package's fault. Any other
		// start failure, such as a noexec temp directory, is the server's.
		if _, exited := errors.AsType[*exec.ExitError](err); !exited && !errors.Is(err, syscall.ENOEXEC) {
			return nil, nil, runErr
		}
		return nil, nil, packageError(runErr,
			"Silo couldn't run the plugin to read its manifest. It may be built for another platform, or the file may be damaged.")
	}

	// Fields this server's SDK doesn't know yet are dropped, as when an
	// archive's manifest.json is loaded, so a plugin built on a newer SDK
	// still installs.
	var manifest pluginv1.PluginManifest
	if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(manifestOut, &manifest); err != nil {
		return nil, nil, packageError(fmt.Errorf("parse plugin manifest output: %w", err),
			"The plugin's manifest couldn't be read.")
	}
	if err := ValidateManifest(&manifest); err != nil {
		return nil, nil, packageError(err, "The plugin's manifest is invalid: %v.", err)
	}
	if manifest.GetSiloApiVersion() != DefaultSiloAPIVersion {
		return nil, nil, unsupportedAPIVersionError(manifest.GetSiloApiVersion(), DefaultSiloAPIVersion)
	}
	return &manifest, manifestOut, nil
}

func extractZipFile(file *zip.File, root string) error {
	if err := validateRelativePath(file.Name, "plugin archive"); err != nil {
		return err
	}

	targetPath := filepath.Join(root, filepath.Clean(file.Name))
	if file.FileInfo().IsDir() {
		if err := os.MkdirAll(targetPath, 0755); err != nil {
			return fmt.Errorf("create plugin directory %q: %w", targetPath, err)
		}
		return nil
	}

	if err := os.MkdirAll(filepath.Dir(targetPath), 0755); err != nil {
		return fmt.Errorf("create plugin parent dir %q: %w", targetPath, err)
	}

	mode := os.FileMode(0644)
	if filepath.Base(file.Name) == "plugin" {
		mode = 0755
	}
	target, err := os.OpenFile(targetPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode) //nolint:gosec // G304: checked to be inside root above
	if err != nil {
		return fmt.Errorf("write plugin file %q: %w", targetPath, err)
	}
	return errors.Join(copyZipFile(target, file), target.Close())
}

// writeFileFrom is os.WriteFile for a body read from r.
func writeFileFrom(path string, r io.Reader, mode os.FileMode) error {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode) //nolint:gosec // G304: a path the installer derived
	if err != nil {
		return err
	}
	_, err = io.Copy(file, r)
	return errors.Join(err, file.Close())
}

// readZipFile reads a small entry, such as the manifest.
func readZipFile(file *zip.File) ([]byte, error) {
	var data bytes.Buffer
	if err := copyZipFile(&data, file); err != nil {
		return nil, err
	}
	return data.Bytes(), nil
}

func copyZipFile(w io.Writer, file *zip.File) error {
	reader, err := file.Open()
	if err != nil {
		return fmt.Errorf("open plugin archive entry %q: %w", file.Name, err)
	}
	defer reader.Close()
	if _, err := io.Copy(w, reader); err != nil { //nolint:gosec // G110: the reader stops at the entry's declared size, and only an administrator installs plugins
		return fmt.Errorf("read plugin archive entry %q: %w", file.Name, err)
	}
	return nil
}

func sanitizeFilesystemSegment(value string) string {
	replacer := strings.NewReplacer("/", "_", "\\", "_", ":", "_", "@", "_")
	return replacer.Replace(value)
}

// checkReplacementIdentity refuses a package that names a different plugin
// than the installation it would replace.
func checkReplacementIdentity(manifest *pluginv1.PluginManifest, existing *Installation) error {
	if manifest.GetPluginId() == existing.PluginID {
		return nil
	}
	return packageError(
		fmt.Errorf("replacement plugin id %q does not match installation %q", manifest.GetPluginId(), existing.PluginID),
		"The package is %s, not the installed %s, so Silo didn't replace it.",
		manifest.GetPluginId(), existing.PluginID,
	)
}

// checkCatalogIdentity refuses a binary whose own manifest is not the plugin
// and version the catalog listed. An empty expectation skips that half.
func checkCatalogIdentity(manifest *pluginv1.PluginManifest, pluginID, version string) error {
	if (pluginID == "" || manifest.GetPluginId() == pluginID) && (version == "" || manifest.GetVersion() == version) {
		return nil
	}
	return packageError(
		fmt.Errorf("binary manifest is %s@%s, catalog lists %s@%s", manifest.GetPluginId(), manifest.GetVersion(), pluginID, version),
		"The downloaded plugin identifies itself as %s %s, not the %s %s its catalog lists, so Silo didn't install it.",
		manifest.GetPluginId(), manifest.GetVersion(), pluginID, version,
	)
}

// openInstallArchive opens an archive being installed and refuses one the
// server can't run, that is over the unpacked size limits, or that isn't the
// plugin its catalog lists. Stored archives of existing installations are
// opened with openPluginArchive, which has no size limits, so a plugin
// installed before the limits existed can still be restored.
func openInstallArchive(data []byte, req InstallArchiveRequest) (*zip.Reader, []byte, *pluginv1.PluginManifest, error) {
	reader, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, nil, nil, packageError(fmt.Errorf("open plugin archive: %w", err), "The plugin archive couldn't be read.")
	}
	if err := checkPluginArchiveLimits(reader.File); err != nil {
		return nil, nil, nil, packageError(err, "The plugin archive has too many entries or is too large when unpacked. Silo accepts at most %d entries (files and folders), %d MiB per file, and %d MiB in total.",
			maxPluginArchiveEntries, maxPluginArchiveEntryBytes>>20, maxPluginArchiveTotalBytes>>20)
	}
	_, manifestBytes, manifest, err := readPluginArchive(reader)
	if invalid, ok := errors.AsType[*invalidManifestError](err); ok {
		return nil, nil, nil, packageError(err, "The plugin's manifest is invalid: %s", invalid.err)
	}
	if err != nil {
		return nil, nil, nil, packageError(err, "The plugin archive couldn't be read.")
	}
	if manifest.GetSiloApiVersion() != DefaultSiloAPIVersion {
		return nil, nil, nil, unsupportedAPIVersionError(manifest.GetSiloApiVersion(), DefaultSiloAPIVersion)
	}
	if err := checkCatalogIdentity(manifest, req.PluginID, req.Version); err != nil {
		return nil, nil, nil, err
	}
	return reader, manifestBytes, manifest, nil
}
