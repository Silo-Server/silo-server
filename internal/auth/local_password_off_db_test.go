package auth

import (
	"context"
	"testing"
)

// exec runs one statement or fails the test.
func (e *externalSignInEnv) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := e.pool.Exec(t.Context(), sql, args...); err != nil {
		t.Fatal(err)
	}
}

// authInstallation seeds an auth plugin installation with one capability
// whose auth_modes are modes (no capability row when empty) and its binding.
func (e *externalSignInEnv) authInstallation(t *testing.T, label, capability, modes string, enabled bool) int {
	t.Helper()
	var id int
	if err := e.pool.QueryRow(t.Context(), `INSERT INTO plugin_installations (plugin_id, version, install_path, enabled, update_policy, kind)
		VALUES ($1, '0', '/nonexistent/'||$1, true, 'manual', 'plugin') RETURNING id`, e.name(label)).Scan(&id); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = e.pool.Exec(context.Background(), `DELETE FROM plugin_installations WHERE id = $1`, id)
	})
	if modes != "" {
		e.exec(t, `INSERT INTO plugin_capabilities (plugin_installation_id, capability_type, capability_id, metadata)
			VALUES ($1, 'auth_provider.v1', $2, jsonb_build_object('auth_modes', jsonb_build_array($3::text)))`, id, capability, modes)
	}
	e.exec(t, `INSERT INTO plugin_auth_bindings (plugin_installation_id, capability_id, enabled) VALUES ($1, $2, $3)`, id, capability, enabled)
	return id
}
