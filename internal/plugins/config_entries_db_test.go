package plugins

import (
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
)

// Removing an entry restarts the plugin on every server, as a save does. One
// that changed meanwhile, or that the environment provides, stays.
func TestRemoveConfigEntryDB(t *testing.T) {
	pool := builtinGuardTestPool(t)
	ctx := t.Context()
	cipher := instanceStateTestCipher(t)
	id := seedResidentQueryInstallation(t, pool, false)
	configs := NewRuntimeConfigStore(pool, cipher)
	const key = "server/a1"
	if err := configs.PutGlobalConfig(ctx, id, key, map[string]any{"url": "http://one"}); err != nil {
		t.Fatal(err)
	}
	rows, err := configs.ListGlobalConfigs(ctx, id)
	if err != nil || len(rows) != 1 {
		t.Fatal(rows, err)
	}
	version := rows[0].UpdatedAt
	generation := func() (n int) {
		t.Helper()
		if err := pool.QueryRow(ctx, `SELECT runtime_generation FROM plugin_installations WHERE id = $1`, id).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	own := func(fields map[string][]string) {
		t.Helper()
		if err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
			return PutProvisionOwnership(ctx, tx, id, ProvisionOwnership{Managed: true, ConfigFields: fields})
		}); err != nil {
			t.Fatal(err)
		}
	}
	before := generation()
	if removed, err := configs.DeleteGlobalConfig(ctx, id, key, version.Add(-time.Second)); removed || err != nil {
		t.Errorf("an older version: %v, %v", removed, err)
	}
	own(map[string][]string{key: {"url"}})
	if _, err := configs.DeleteGlobalConfig(ctx, id, key, version); !errors.Is(err, ErrManagedByEnvironment) {
		t.Errorf("a managed entry: %v", err)
	}
	own(nil)
	if generation() != before {
		t.Error("a refused removal restarted the plugin")
	}
	if removed, err := configs.DeleteGlobalConfig(ctx, id, key, version); !removed || err != nil || generation() != before+1 {
		t.Errorf("removal: %v, %v, generation %d after %d", removed, err, generation(), before)
	}
}

// The saved credentials in entries of a repeatable schema are protected from
// a release that would show them, like those of any other entry.
func TestReplacementProtectsRepeatedEntriesDB(t *testing.T) {
	pool := builtinGuardTestPool(t)
	ctx := t.Context()
	id := seedResidentQueryInstallation(t, pool, true)
	configs := NewRuntimeConfigStore(pool, instanceStateTestCipher(t))
	if err := configs.PutGlobalConfig(ctx, id, "server/a1", map[string]any{"token": "synthetic-credential-value"}); err != nil {
		t.Fatal(err)
	}
	schema := func(token string) *pluginv1.PluginManifest {
		return &pluginv1.PluginManifest{GlobalConfigSchema: []*pluginv1.ConfigSchema{{
			Key: "server", Repeatable: true, JsonSchema: `{"type":"object","properties":{"token":{"type":"string"` + token + `}}}`,
		}}}
	}
	writer := &ProvisionWriter{configs: configs}
	for name, tc := range map[string]struct {
		next    *pluginv1.PluginManifest
		refused bool
	}{
		"still secret": {schema(`,"writeOnly":true`), false}, "shown": {schema(""), true}, "gone": {&pluginv1.PluginManifest{}, true},
	} {
		_, err := writer.planConfigValues(ctx, pool, preparedProvision{pluginID: "silo.test", pkg: &PreparedProvisionPackage{
			Manifest: tc.next, previousManifest: schema(`,"writeOnly":true`), existing: &Installation{ID: id}, stage: &provisionPackageStage{},
		}}, id)
		if (err != nil) != tc.refused {
			t.Errorf("%s: %v", name, err)
		}
	}
}
