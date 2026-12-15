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
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		service := NewAutoUpdateService(nil, nil, nil, nil, nil, nil)
		attempts := 0
		service.SetRequiredPlugins(func(context.Context) ([]string, error) {
			attempts++
			if attempts == 1 {
				return nil, errors.New("provider store unavailable")
			}
			return nil, nil
		})
		go service.RunRequired(ctx)
		synctest.Wait()
		if attempts != 1 {
			t.Fatalf("startup attempts = %d, want 1", attempts)
		}
		time.Sleep(24 * time.Hour) //nolint:forbidigo // Advance the synctest clock to the daily retry without waiting in real time.
		synctest.Wait()
		if attempts != 2 {
			t.Fatalf("attempts after one day = %d, want 2", attempts)
		}
	})
}
