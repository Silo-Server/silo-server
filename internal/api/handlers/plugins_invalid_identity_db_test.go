package handlers

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/plugins"
)

// A row admitted before the host refused "." and ".." identities never loads.
// It must not fail either list: the admin list keeps it so it can be
// uninstalled, and the user settings list leaves it out.
func TestPluginListsKeepWorkingWithAnInvalidIdentityRowDB(t *testing.T) {
	pool, h := newPluginHandlerDB(t)

	pluginID := fmt.Sprintf("test.legacy-identity-%d", time.Now().UnixNano())
	installDir := t.TempDir()
	manifest := fmt.Sprintf(`{"pluginId":%q,"version":"..","checksum":"0","siloApiVersion":"v1",`+
		`"supportedPlatforms":[{"os":"linux","arch":"amd64"}]}`, pluginID)
	if err := os.WriteFile(filepath.Join(installDir, "manifest.json"), []byte(manifest), 0o600); err != nil {
		t.Fatal(err)
	}
	var legacyID int
	err := pool.QueryRow(t.Context(),
		`INSERT INTO plugin_installations (plugin_id, version, install_path, enabled, update_policy)
		 VALUES ($1, '..', $2, true, 'manual')
		 RETURNING id`,
		pluginID, filepath.Join(installDir, "plugin")).Scan(&legacyID)
	if err != nil {
		t.Fatalf("seed legacy installation: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM plugin_installations WHERE id = $1`, legacyID)
	})

	listed, err := h.ListAdminPluginInstallations(t.Context())
	if err != nil {
		t.Fatalf("admin installations list: %v", err)
	}
	found := false
	for _, inst := range listed {
		found = found || inst.ID == legacyID
	}
	if !found {
		t.Errorf("admin installations list left out legacy installation %d", legacyID)
	}

	settings, err := h.ListUserPluginSettings(t.Context())
	if err != nil {
		t.Fatalf("user plugin settings list: %v", err)
	}
	for _, view := range settings {
		if view.PluginID == pluginID {
			t.Errorf("user plugin settings list includes the unloadable installation: %+v", view)
		}
	}
}

func TestPluginSettingsSkipLegacyRouteDB(t *testing.T) {
	pool, h := newPluginHandlerDB(t)
	seed := func(path string) string {
		t.Helper()
		id := fmt.Sprintf("test.route-%d", time.Now().UnixNano())
		dir := t.TempDir()
		manifest := fmt.Sprintf(`{"pluginId":%q,"version":"1.0.0","checksum":"0","siloApiVersion":"v1",
			"supportedPlatforms":[{"os":"linux","arch":"amd64"}],
			"capabilities":[{"type":"metadata_provider.v1","id":"fixture"}],
			"httpRoutes":[{"method":"GET","path":%q,"access":"authenticated","navigable":true,"navigationKind":"user"}]}`, id, path)
		if err := os.WriteFile(filepath.Join(dir, "manifest.json"), []byte(manifest), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(t.Context(), `INSERT INTO plugin_installations (plugin_id, version, install_path, enabled, update_policy)
			VALUES ($1, '1.0.0', $2, true, 'manual')`, id, filepath.Join(dir, "plugin")); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_, _ = pool.Exec(context.Background(), `DELETE FROM plugin_installations WHERE plugin_id = $1`, id)
		})
		return id
	}
	legacy, valid := seed("/lists/"), seed("/lists")
	settings, err := h.ListUserPluginSettings(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, view := range settings {
		if view.PluginID == legacy {
			t.Error("listed a route that cannot be served")
		}
		found = found || view.PluginID == valid
	}
	if !found {
		t.Error("valid plugin missing from settings")
	}
}

// An enabled plugin whose stored archive no longer opens, on a host whose
// plugin cache is empty, never loads. The admin list keeps it, marked failed
// with the reason, the user settings list leaves it out, and turning it off
// answers with its row.
func TestPluginListsKeepWorkingWithAnUnreadableArchiveDB(t *testing.T) {
	pool, h := newPluginHandlerDB(t)

	pluginID := fmt.Sprintf("test.unreadable-archive-%d", time.Now().UnixNano())
	var brokenID int
	err := pool.QueryRow(t.Context(),
		`INSERT INTO plugin_installations (plugin_id, version, install_path, enabled, update_policy)
		 VALUES ($1, '1.0.0', $2, true, 'manual')
		 RETURNING id`,
		pluginID, filepath.Join(t.TempDir(), "plugin")).Scan(&brokenID)
	if err != nil {
		t.Fatalf("seed installation: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM plugin_installations WHERE id = $1`, brokenID)
	})
	if _, err := pool.Exec(t.Context(),
		`INSERT INTO plugin_archives (plugin_installation_id, manifest_json, checksum, archive_bytes)
		 VALUES ($1, '{}', '0', 'not a zip')`, brokenID); err != nil {
		t.Fatalf("seed damaged archive: %v", err)
	}

	listed, err := h.ListAdminPluginInstallations(t.Context())
	if err != nil {
		t.Fatalf("ListAdminPluginInstallations() error = %v", err)
	}
	var broken *PluginInstallationView
	for i := range listed {
		if listed[i].ID == brokenID {
			broken = &listed[i]
		}
	}
	switch {
	case broken == nil:
		t.Errorf("installations list left out installation %d", brokenID)
	case broken.Runtime == nil || broken.Runtime.State != string(plugins.ResidentFailed) || broken.Runtime.LastError == "":
		t.Errorf("installation %d runtime = %+v, want failed with the reason", brokenID, broken.Runtime)
	}

	if _, err := h.ListUserPluginSettings(t.Context()); err != nil {
		t.Fatalf("ListUserPluginSettings() error = %v", err)
	}

	disabled := false
	view, err := h.UpdateAdminPluginInstallation(t.Context(), brokenID, PluginInstallationUpdateInput{Enabled: &disabled})
	if err != nil {
		t.Fatalf("UpdateAdminPluginInstallation(enabled=false) error = %v", err)
	}
	if view.Enabled {
		t.Error("UpdateAdminPluginInstallation(enabled=false) answered with the plugin still enabled")
	}
}

// A replacement at the same version can reach the database before a peer
// invalidates its installation cache, or after its inventory query read the row.
func TestPluginInventoryDuringReplacementDB(t *testing.T) {
	pool, h := newPluginHandlerDB(t)
	ctx := t.Context()
	var id int
	if err := pool.QueryRow(ctx, `INSERT INTO plugin_installations (plugin_id, version, install_path, enabled, update_policy)
		VALUES ($1, '1.0.0', $2, true, 'manual') RETURNING id`,
		fmt.Sprintf("test.inventory-%d", time.Now().UnixNano()), filepath.Join(t.TempDir(), "plugin")).Scan(&id); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM plugin_installations WHERE id = $1`, id)
	})
	old, err := h.installations.GetByID(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.service.IsInstallationEnabled(ctx, id); err != nil {
		t.Fatal(err)
	}
	replacement := filepath.Join(t.TempDir(), "plugin")
	if _, err := pool.Exec(ctx, `UPDATE plugin_installations SET install_path = $2 WHERE id = $1`, id, replacement); err != nil {
		t.Fatal(err)
	}
	check := func(list []PluginInstallationView, err error) {
		t.Helper()
		if err != nil {
			t.Error(err)
			return
		}
		for _, row := range list {
			if row.ID == id && row.InstallPath == replacement {
				return
			}
		}
		t.Error("inventory did not return the replacement")
	}
	check(h.ListAdminPluginInstallations(ctx))
	check(h.buildInstallationResponses(ctx, []*plugins.Installation{old}))
}

func newPluginHandlerDB(t *testing.T) (*pgxpool.Pool, *PluginHandler) {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	pool, err := pgxpool.New(t.Context(), dsn)
	if err != nil {
		t.Fatalf("connect test database: %v", err)
	}
	t.Cleanup(pool.Close)

	repositories := plugins.NewRepositoryStore(pool)
	installations := plugins.NewInstallationStore(pool)
	configs := plugins.NewRuntimeConfigStore(pool)
	return pool, &PluginHandler{
		repositories:  repositories,
		installations: installations,
		configs:       configs,
		service:       plugins.NewService(repositories, installations, configs, nil, nil, nil),
	}
}
