package plugins

import (
	"context"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
)

// Failure text reaches logs, task result data, and the task error, so a
// credential assignment nested in a diagnostic must be masked before it is
// recorded.
func TestAutoUpdateSummaryMasksCredentialsInFailures(t *testing.T) {
	var summary AutoUpdateSummary
	summary.recordFailuref("process plugin update %s: %v", "silo.example",
		errors.New("rpc error: code = Unauthenticated desc = api_key=sk-live-123 rejected"))
	if summary.FailedOperations != 1 || len(summary.Failures) != 1 {
		t.Fatalf("summary = %+v, want one recorded failure", summary)
	}
	got := summary.Failures[0]
	if strings.Contains(got, "sk-live-123") {
		t.Fatalf("failure = %q, want the api key masked", got)
	}
	if !strings.Contains(got, "silo.example") || !strings.Contains(got, "Unauthenticated") {
		t.Fatalf("failure = %q, want the plugin and reason kept", got)
	}
}

func TestAutoUpdateDefaultsInstallTheIntroDBWithoutReenablingExistingInstallations(t *testing.T) {
	for _, existing := range []bool{false, true} {
		name := "new installation"
		if existing {
			name = "existing disabled installation"
		}
		t.Run(name, func(t *testing.T) {
			installations := &fakeAutoUpdateInstallations{}
			if existing {
				installations.list = []*Installation{{PluginID: "silo.theintrodb", Enabled: false}}
			}
			catalog := &fakeAutoUpdateCatalog{
				entries: []CatalogEntry{{
					RepositoryID: 7,
					SourceKind:   RepositorySourceSilo,
					Manifest: &pluginv1.PluginManifest{
						PluginId: "silo.theintrodb",
						Version:  "1.0.0",
					},
				}},
				resolved: &ResolvedCatalogInstall{
					RepositoryID: 7,
					ArchiveURL:   "https://plugins.example.test/theintrodb",
					Checksum:     "test-checksum",
				},
			}
			installer := &fakeAutoUpdateInstaller{}
			service := NewAutoUpdateService(&fakeAutoUpdateRepositories{}, installations, catalog, installer, nil, nil)
			summary, err := service.Check(t.Context(), AutoUpdateOptions{AutoInstallDefaults: true})
			if err != nil {
				t.Fatal(err)
			}
			if existing {
				if summary.DefaultPluginsInstalled != 0 || len(installer.binary) != 0 || len(installations.updates) != 0 {
					t.Fatal("default installation changed an existing disabled plugin")
				}
				return
			}
			if summary.DefaultPluginsInstalled != 1 || len(installer.binary) != 1 {
				t.Fatalf("TheIntroDB installs = %d, binary requests = %d, want 1 each", summary.DefaultPluginsInstalled, len(installer.binary))
			}
			if len(catalog.resolveRequests) != 1 || catalog.resolveRequests[0].PluginID != "silo.theintrodb" {
				t.Fatalf("resolved plugins = %+v, want TheIntroDB", catalog.resolveRequests)
			}
		})
	}
}

// A quiet retry with no provider connections should not contact a catalog.
func TestRequiredOnlySkipsCatalogWhenNoProviderNeedsInstallation(t *testing.T) {
	catalog := &fakeAutoUpdateCatalog{entries: []CatalogEntry{{RepositoryID: 7}}}
	service := NewAutoUpdateService(&fakeAutoUpdateRepositories{}, &fakeAutoUpdateInstallations{}, catalog, &fakeAutoUpdateInstaller{}, nil, nil)
	service.SetRequiredPlugins(func(context.Context) ([]string, error) { return nil, nil })
	summary, err := service.Check(t.Context(), AutoUpdateOptions{RequiredOnly: true})
	if err != nil || summary.CatalogEntries != 0 {
		t.Fatalf("unexpected catalog check: entries=%d, err=%v", summary.CatalogEntries, err)
	}
}

func TestRequiredPluginsRetryAfterStartupFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 25*time.Hour)
		defer cancel()
		service := NewAutoUpdateService(nil, nil, nil, nil, nil, nil)
		start := time.Now()
		var attempts []time.Duration
		service.SetRequiredPlugins(func(context.Context) ([]string, error) {
			attempts = append(attempts, time.Since(start))
			if len(attempts) == 1 {
				return nil, errors.New("provider store unavailable")
			}
			return nil, nil
		})
		service.RunRequired(ctx)
		if len(attempts) != 2 || attempts[0] != 0 || attempts[1] != 24*time.Hour {
			t.Fatalf("provider checks at %v, want startup and one day later", attempts)
		}
	})
}

func TestRequiredOnlyRespectsProviderRemovalDuringCatalogLookup(t *testing.T) {
	const id = "silo.provider"
	catalog := &fakeAutoUpdateCatalog{
		entries: []CatalogEntry{{
			RepositoryID: 7,
			SourceKind:   RepositorySourceSilo,
			Manifest:     &pluginv1.PluginManifest{PluginId: id, Version: "1.0.0"},
		}},
		resolved: &ResolvedCatalogInstall{RepositoryID: 7, ArchiveURL: "https://plugins.example.test/provider", Checksum: "test-checksum"},
	}
	installer := &fakeAutoUpdateInstaller{}
	service := NewAutoUpdateService(&fakeAutoUpdateRepositories{}, &fakeAutoUpdateInstallations{}, catalog, installer, nil, nil)
	service.SetRequiredPlugins(func(context.Context) ([]string, error) {
		// A peer finished the migration and the admin removed the provider
		// while the catalog was resolving the install.
		if len(catalog.resolveRequests) > 0 {
			return nil, nil
		}
		return []string{id}, nil
	})
	summary, err := service.Check(t.Context(), AutoUpdateOptions{RequiredOnly: true})
	if err != nil || summary.FailedOperations != 0 || len(catalog.resolveRequests) != 1 || len(installer.binary) != 0 {
		t.Fatalf("lookups = %d, installs = %d, summary = %+v, error = %v", len(catalog.resolveRequests), len(installer.binary), summary, err)
	}
}
