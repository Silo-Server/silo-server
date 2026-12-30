package plugins

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/plugins/pluginsig/pluginsigtest"
)

const (
	provisionTestPluginID = "silo.auth.oidc"
	provisionTestOld      = "0.1.1"
	provisionTestCurrent  = "0.1.2"
)

type provisionCatalogAssets map[string][]byte

func (a provisionCatalogAssets) RoundTrip(req *http.Request) (*http.Response, error) {
	data, ok := a[req.URL.String()]
	status := http.StatusOK
	if !ok {
		status = http.StatusNotFound
	}
	return &http.Response{StatusCode: status, Body: io.NopCloser(bytes.NewReader(data)), Request: req}, nil
}

func fixtureOfficialPackage(version, digest string) CatalogPackage {
	repository, _ := officialPluginRepository(provisionTestPluginID)
	tag := "v" + version
	prefix := repository + "/releases/download/" + tag + "/"
	return CatalogPackage{
		Manifest:  packageErrorTestManifest(provisionTestPluginID, version),
		RepoURL:   repository,
		BundleURL: prefix + "plugin.sigstore.json",
		Tag:       tag,
		Binaries:  map[string]PlatformBinary{"linux/amd64": {URL: prefix + "plugin-linux-amd64", Checksum: digest}},
	}
}

func officialDescriptorURL(version string) string {
	root, _, _ := strings.CutLast(DefaultRepositoryURL, "/")
	return root + "/releases/" + provisionTestPluginID + "/" + version + ".json"
}

func putProvisionAsset(t *testing.T, assets provisionCatalogAssets, url string, value any) {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	assets[url] = data
}

func newProvisionCommitFixture(t *testing.T, pool *pgxpool.Pool) (*CatalogService, *Installer) {
	t.Helper()
	ctx := t.Context()
	repositories := NewRepositoryStore(pool)
	if _, err := repositories.ReconcileManaged(ctx); err != nil {
		t.Fatal(err)
	}
	store := NewInstallationStore(pool)
	t.Cleanup(func() {
		_, _ = pool.Exec(context.WithoutCancel(ctx), `DELETE FROM plugin_installations WHERE plugin_id = $1`, provisionTestPluginID)
	})
	sigstore, err := pluginsigtest.New()
	if err != nil {
		t.Fatal(err)
	}

	assets := provisionCatalogAssets{}
	client := &http.Client{Transport: assets}
	checker := testSignatureChecker(sigstore.TrustedMaterial, false)
	catalog := NewCatalogService(repositories, CatalogServiceOptions{HTTPClient: client, CurrentOS: "linux", CurrentArch: "amd64"})
	installer := NewInstaller(store, InstallerOptions{BaseDir: t.TempDir(), HTTPClient: client, Signatures: checker})
	var current CatalogPackage
	for _, version := range []string{provisionTestOld, provisionTestCurrent} {
		binary := manifestScript(t, packageErrorTestManifest(provisionTestPluginID, version), "")
		pkg := fixtureOfficialPackage(version, sha256Hex(binary))
		bundle, err := sigstore.Bundle(pluginsigtest.OfficialRelease(pkg.RepoURL, version,
			map[string][]byte{"plugin-linux-amd64": pluginsigtest.Digest(binary)}))
		if err != nil {
			t.Fatal(err)
		}
		assets[pkg.Binaries["linux/amd64"].URL] = binary
		assets[pkg.BundleURL] = bundle
		putProvisionAsset(t, assets, officialDescriptorURL(version), pkg)
		current = pkg
	}
	putProvisionAsset(t, assets, DefaultRepositoryURL, RepositoryIndex{Plugins: []CatalogPackage{current}})
	return catalog, installer
}

func TestProvisionPackageCommitAndRollbackDB(t *testing.T) {
	pool := builtinGuardTestPool(t)
	catalog, installer := newProvisionCommitFixture(t, pool)
	ctx := t.Context()
	store := installer.store
	prepare := func(existing *Installation, version string) *PreparedProvisionPackage {
		t.Helper()
		pkg, err := catalog.PrepareProvisionPackage(ctx, installer, ProvisionPackageRequest{
			PluginID: provisionTestPluginID, Version: version, Existing: existing,
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := pkg.Abort(); err != nil {
				t.Error(err)
			}
		})
		return pkg
	}
	fresh := prepare(nil, provisionTestOld)
	if err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		_, err := fresh.Persist(ctx, store, tx)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := fresh.Finish(ctx); err != nil {
		t.Fatal(err)
	}
	rows, err := store.ListByPluginID(ctx, provisionTestPluginID)
	if err != nil || len(rows) != 1 {
		t.Fatalf("fresh install rows = %v, error = %v", rows, err)
	}
	existing := rows[0]
	if existing.Version != provisionTestOld || !fileExists(existing.InstallPath) {
		t.Fatalf("older release did not become available: %+v", existing)
	}
	checkProvisionOfflineReuse(t, catalog.repositories, installer, existing)

	if err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		return PutProvisionOwnership(ctx, tx, existing.ID, ProvisionOwnership{Managed: true, VersionPin: provisionTestOld})
	}); err != nil {
		t.Fatal(err)
	}
	firstArchive, err := store.GetArchive(ctx, existing.ID)
	if err != nil {
		t.Fatal(err)
	}
	replacement := prepare(existing, provisionTestCurrent)
	if !replacement.ReplacesPackage() || !fileExists(existing.InstallPath) || fileExists(replacement.create.InstallPath) {
		t.Fatal("visible files changed before commit")
	}
	rollback := errors.New("rollback package test")
	if err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if _, err := replacement.Persist(ctx, store, tx); err != nil {
			return err
		}
		return rollback
	}); !errors.Is(err, rollback) {
		t.Fatalf("replacement rollback returned %v", err)
	}
	if err := replacement.Abort(); err != nil {
		t.Fatal(err)
	}
	stored, err := store.GetArchive(ctx, existing.ID)
	if err != nil || stored.Checksum != firstArchive.Checksum || !fileExists(existing.InstallPath) || fileExists(replacement.stage.dir) {
		t.Fatalf("rollback changed the installed release or retained stage files: %v", err)
	}

	replacement = prepare(existing, provisionTestCurrent)
	var replaced *Installation
	if err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		replaced, err = replacement.Persist(ctx, store, tx)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := replacement.Finish(ctx); err != nil {
		t.Fatal(err)
	}
	if replaced.ID != existing.ID || replaced.Version != provisionTestCurrent || !fileExists(replaced.InstallPath) || fileExists(existing.InstallPath) {
		t.Fatalf("committed replacement did not retire the old files: %+v", replaced)
	}
	cache := NewArchiveCacheAt(store, filepath.Join(t.TempDir(), "cold-cache"))
	manifest, err := cache.Ensure(ctx, replaced)
	if err != nil || manifest.GetVersion() != provisionTestCurrent {
		t.Fatalf("cold cache rehydration = %v, %v", manifest, err)
	}

	checkStaleProvisionPackage(t, catalog, installer, existing, replaced)
}

func checkStaleProvisionPackage(t *testing.T, catalog *CatalogService, installer *Installer, existing, replaced *Installation) {
	t.Helper()
	ctx := t.Context()
	// A package prepared from a snapshot taken before the replacement must be retried.
	request := ProvisionPackageRequest{PluginID: provisionTestPluginID, Existing: existing, Offline: true}
	if _, err := catalog.PrepareProvisionPackage(ctx, installer, request); !errors.Is(err, ErrInstallationChanged) {
		t.Fatalf("offline reuse from a stale installation returned %v, want ErrInstallationChanged", err)
	}
	if _, err := installer.store.pool.Exec(ctx, `DELETE FROM plugin_archives WHERE plugin_installation_id = $1`, replaced.ID); err != nil {
		t.Fatal(err)
	}
	request.Existing = replaced
	if _, err := catalog.PrepareProvisionPackage(ctx, installer, request); !errors.Is(err, ErrProvisionPackageUntrusted) {
		t.Fatalf("offline reuse with the current archive missing returned %v, want ErrProvisionPackageUntrusted", err)
	}
}

func checkProvisionOfflineReuse(t *testing.T, repositories *RepositoryStore, installer *Installer, existing *Installation) {
	t.Helper()
	catalog := NewCatalogService(repositories, CatalogServiceOptions{HTTPClient: &http.Client{Transport: provisionCatalogAssets{}}})
	for _, pin := range []string{"", provisionTestOld} {
		reuse, err := catalog.PrepareProvisionPackage(t.Context(), installer, ProvisionPackageRequest{
			PluginID: provisionTestPluginID, Version: pin, Existing: existing, Offline: true,
		})
		if err != nil || reuse.stage != nil || reuse.Version != provisionTestOld {
			t.Fatalf("offline reuse at pin %q = %+v, %v", pin, reuse, err)
		}
	}
	// A server API change prevents reuse, but must allow a different pin to be fetched.
	catalog.siloAPIVersion = "test-next"
	request := ProvisionPackageRequest{PluginID: provisionTestPluginID, Existing: existing, Offline: true}
	if _, err := catalog.PrepareProvisionPackage(t.Context(), installer, request); err == nil || errors.Is(err, ErrProvisionPackageNeedsFetch) {
		t.Fatalf("incompatible archive reuse returned %v", err)
	}
	request.Version = provisionTestCurrent
	if _, err := catalog.PrepareProvisionPackage(t.Context(), installer, request); !errors.Is(err, ErrProvisionPackageNeedsFetch) {
		t.Fatalf("replacement of an incompatible archive returned %v, want fetch", err)
	}
	untrusted := *existing
	untrusted.Signature.State = SignatureStateUnknown
	if _, err := catalog.PrepareProvisionPackage(t.Context(), installer, ProvisionPackageRequest{
		PluginID: provisionTestPluginID, Existing: &untrusted, Offline: true,
	}); !errors.Is(err, ErrProvisionPackageUntrusted) {
		t.Fatalf("unverified package = %v", err)
	}
}
