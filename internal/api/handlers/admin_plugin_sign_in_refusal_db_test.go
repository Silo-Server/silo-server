package handlers

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/plugins"
)

// lastSignInProviderFixture seeds an enabled sign-in provider installation
// that is the only one, with password sign-in off, so removing it is refused.
// set writes a server setting, restored when the test ends.
func lastSignInProviderFixture(t *testing.T) (*pgxpool.Pool, int, func(key, value string)) {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	var others int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM plugin_auth_bindings WHERE enabled`).Scan(&others); err != nil {
		t.Fatal(err)
	}
	if others > 0 {
		t.Skipf("%d enabled sign-in bindings already in the database", others)
	}
	for _, key := range []string{config.AuthLocalPasswordLoginSettingKey, config.ServerPublicURLSettingKey} {
		var saved *string
		_ = pool.QueryRow(ctx, `SELECT value FROM server_settings WHERE key = $1`, key).Scan(&saved)
		t.Cleanup(func() {
			if saved == nil {
				_, _ = pool.Exec(context.Background(), `DELETE FROM server_settings WHERE key = $1`, key)
				return
			}
			_, _ = pool.Exec(context.Background(), `UPDATE server_settings SET value = $2 WHERE key = $1`, key, *saved)
		})
	}
	set := func(key, value string) {
		t.Helper()
		if _, err := pool.Exec(ctx, `INSERT INTO server_settings (key, value) VALUES ($1, $2)
			ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value`, key, value); err != nil {
			t.Fatal(err)
		}
	}
	set(config.ServerPublicURLSettingKey, "https://silo.example.test")
	set(config.AuthLocalPasswordLoginSettingKey, "false")

	var id int
	if err := pool.QueryRow(ctx, `INSERT INTO plugin_installations (plugin_id, version, install_path, enabled, update_policy, kind)
		VALUES ($1, '0', '/nonexistent/refused-before-stop', true, 'manual', 'plugin') RETURNING id`,
		fmt.Sprintf("refused-before-stop-%d", time.Now().UnixNano())).Scan(&id); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM plugin_installations WHERE id = $1`, id) })
	if _, err := pool.Exec(ctx, `INSERT INTO plugin_capabilities (plugin_installation_id, capability_type, capability_id, metadata)
		VALUES ($1, 'auth_provider.v1', 'oidc', '{"auth_modes":["oauth2"]}')`, id); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO plugin_auth_bindings (plugin_installation_id, capability_id, enabled) VALUES ($1, 'oidc', true)`, id); err != nil {
		t.Fatal(err)
	}
	return pool, id, set
}

// TestPluginDisableAndUninstallRefusedBeforeStopDB: disable and uninstall
// write first and stop the plugin only once the write has committed, so a
// refused change (the last provider people can sign in with, while password
// sign-in is off) never stops it, and a permitted one stops it with the row
// already changed. Stopping first would leave the provider stopped, and
// sign-in down for everyone, whenever the write is then refused.
func TestPluginDisableAndUninstallRefusedBeforeStopDB(t *testing.T) {
	pool, id, set := lastSignInProviderFixture(t)
	ctx := t.Context()

	var stopped []int
	// rowAtStop records whether the row was still there and enabled when the
	// plugin was stopped.
	var rowAtStop []string
	h := &PluginHandler{
		installations: plugins.NewInstallationStore(pool),
		configs:       plugins.NewRuntimeConfigStore(pool, nil),
		service:       &plugins.Service{},
		stopForTest: func(installationID int) error {
			stopped = append(stopped, installationID)
			var enabled *bool
			_ = pool.QueryRow(context.Background(), `SELECT enabled FROM plugin_installations WHERE id = $1`, installationID).Scan(&enabled)
			switch {
			case enabled == nil:
				rowAtStop = append(rowAtStop, "gone")
			case *enabled:
				rowAtStop = append(rowAtStop, "enabled")
			default:
				rowAtStop = append(rowAtStop, "disabled")
			}
			return nil
		},
	}
	if _, err := h.UpdateAdminPluginInstallation(ctx, id, PluginInstallationUpdateInput{Enabled: new(false)}); !errors.Is(err, auth.ErrSignInProviderRequired) {
		t.Fatalf("disable = %v, want ErrSignInProviderRequired", err)
	}
	if err := h.DeleteAdminPluginInstallation(ctx, id); !errors.Is(err, auth.ErrSignInProviderRequired) {
		t.Fatalf("uninstall = %v, want ErrSignInProviderRequired", err)
	}
	if len(stopped) != 0 {
		t.Fatalf("refused changes stopped installations %v", stopped)
	}

	// With password sign-in on, both are allowed and stop the plugin only
	// after the row changed.
	set(config.AuthLocalPasswordLoginSettingKey, "true")
	// The response is built from the plugin's manifest, which this test row
	// has none of; the change itself is what is checked.
	if _, err := h.UpdateAdminPluginInstallation(ctx, id, PluginInstallationUpdateInput{Enabled: new(false)}); errors.Is(err, auth.ErrSignInProviderRequired) {
		t.Fatalf("disable with password sign-in on = %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE plugin_installations SET enabled = true WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
	if err := h.DeleteAdminPluginInstallation(ctx, id); err != nil {
		t.Fatalf("uninstall with password sign-in on = %v", err)
	}
	if want := []string{"disabled", "gone"}; !slices.Equal(rowAtStop, want) {
		t.Fatalf("row when the plugin stopped = %v, want %v", rowAtStop, want)
	}
}

// TestPluginUninstallRefusedMovesNoAccountDB: an uninstall of a provider whose
// group rules are on disables it before moving any account, so when the
// uninstall is refused (the last provider while password sign-in is off) the
// accounts keep the access group the rules gave them, and when it is allowed
// they go to the fallback group before the delete removes their identities.
func TestPluginUninstallRefusedMovesNoAccountDB(t *testing.T) {
	pool, id, set := lastSignInProviderFixture(t)
	ctx := t.Context()
	suffix := strconv.FormatInt(time.Now().UnixNano(), 10)
	var fallback, gold int64
	for label, group := range map[string]*int64{"fallback": &fallback, "gold": &gold} {
		if err := pool.QueryRow(ctx, `INSERT INTO access_groups (name) VALUES ($1) RETURNING id`, "uninstall-"+label+"-"+suffix).Scan(group); err != nil {
			t.Fatal(err)
		}
	}
	var userID int
	if err := pool.QueryRow(ctx, `INSERT INTO users (username, role, access_group_id, access_group_pinned)
		VALUES ($1, 'user', $2, false) RETURNING id`, "uninstall-"+suffix, gold).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanup := context.Background()
		_, _ = pool.Exec(cleanup, `DELETE FROM plugin_installations WHERE id = $1`, id)
		_, _ = pool.Exec(cleanup, `DELETE FROM users WHERE id = $1`, userID)
		_, _ = pool.Exec(cleanup, `DELETE FROM access_groups WHERE id = ANY($1)`, []int64{fallback, gold})
	})
	if _, err := pool.Exec(ctx, `INSERT INTO plugin_auth_identities (plugin_installation_id, external_subject, user_id) VALUES ($1, $2, $3)`,
		id, "subject-"+suffix, userID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO plugin_auth_group_mappings (plugin_installation_id, state, fallback_access_group_id, source)
		VALUES ($1, 'on', $2, 'src-1')`, id, fallback); err != nil {
		t.Fatal(err)
	}
	groupOf := func() int64 {
		t.Helper()
		var group int64
		if err := pool.QueryRow(ctx, `SELECT access_group_id FROM users WHERE id = $1`, userID).Scan(&group); err != nil {
			t.Fatal(err)
		}
		return group
	}
	h := &PluginHandler{
		installations: plugins.NewInstallationStore(pool),
		configs:       plugins.NewRuntimeConfigStore(pool, nil),
		service:       &plugins.Service{},
		stopForTest:   func(int) error { return nil },
		groupMappings: auth.NewAccountResolver(pool, nil, nil),
	}

	if err := h.DeleteAdminPluginInstallation(ctx, id); !errors.Is(err, auth.ErrSignInProviderRequired) {
		t.Fatalf("uninstall = %v, want ErrSignInProviderRequired", err)
	}
	if got := groupOf(); got != gold {
		t.Fatalf("refused uninstall moved the account to %d, want it kept in %d", got, gold)
	}
	var state string
	var enabled bool
	if err := pool.QueryRow(ctx, `SELECT m.state, p.enabled FROM plugin_auth_group_mappings m
		JOIN plugin_installations p ON p.id = m.plugin_installation_id WHERE p.id = $1`, id).Scan(&state, &enabled); err != nil {
		t.Fatal(err)
	}
	if state != auth.GroupMappingOn || !enabled {
		t.Fatalf("after the refused uninstall: mapping %q, enabled %v; want on and enabled", state, enabled)
	}

	set(config.AuthLocalPasswordLoginSettingKey, "true")
	// A save can turn the rules on after the uninstall checked them. The
	// delete itself then refuses, so the cascade can't drop the mapping
	// with its accounts still in their tiers.
	if err := h.installations.DeleteThen(ctx, id, nil); !errors.Is(err, plugins.ErrInstallationBusy) {
		t.Fatalf("delete with the rules on = %v, want ErrInstallationBusy", err)
	}
	if got := groupOf(); got != gold {
		t.Fatalf("refused delete moved the account to %d, want it kept in %d", got, gold)
	}
	if err := h.DeleteAdminPluginInstallation(ctx, id); err != nil {
		t.Fatalf("uninstall with password sign-in on = %v", err)
	}
	if got := groupOf(); got != fallback {
		t.Fatalf("uninstall left the account in %d, want the fallback group %d", got, fallback)
	}
}
