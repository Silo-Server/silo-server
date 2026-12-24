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
