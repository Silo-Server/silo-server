package plugins

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/types/known/structpb"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"

	"github.com/Silo-Server/silo-server/internal/pluginhost"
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

type importTestPlugin struct{ *fakePluginClient }

func (*importTestPlugin) RequestSystem(string) (*pluginhost.RequestSystemClient, error) {
	return &pluginhost.RequestSystemClient{}, nil
}

// A failed rules import must leave no credentials, and retrying a successful
// import must never replace settings an administrator has since changed.
func TestImportRequestConfigDB(t *testing.T) {
	ctx, pool := t.Context(), builtinGuardTestPool(t)
	id := seedResidentQueryInstallation(t, pool, true)
	store := NewInstallationStore(pool)
	installed, err := store.GetByID(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	m := testPluginManifest(t, installed.PluginID, installed.Version)
	m.Capabilities = []*pluginv1.CapabilityDescriptor{
		{Type: "request_router.v1", Id: "router"},
		{Type: "request_system.v1", Id: "requests", RequestSystem: &pluginv1.RequestSystemDescriptor{Revision: 1, ImportFromRouter: "router"}},
	}
	m.Metadata, err = structpb.NewStruct(map[string]any{"configuration_check": true})
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"main", "extra"} {
		m.GlobalConfigSchema = append(m.GlobalConfigSchema, &pluginv1.ConfigSchema{
			Key: key, CheckBeforeSave: true, DestinationFields: []string{"url"},
			JsonSchema: `{"type":"object","properties":{"url":{"type":"string"},"api_key":{"type":"string","writeOnly":true}}}`,
		})
	}
	path := writeInstalledPluginManifest(t, m)
	if _, err = pool.Exec(ctx, "UPDATE plugin_installations SET install_path=$2 WHERE id=$1", id, path); err != nil {
		t.Fatal(err)
	}
	check := &fakeConfigurationChecksClient{resp: &pluginv1.TestConfigurationResponse{Message: "synthetic-credential"}}
	configs := NewRuntimeConfigStore(pool, instanceStateTestCipher(t))
	client := &importTestPlugin{&fakePluginClient{manifest: m, configurationChecks: pluginhost.NewConfigurationChecksClient(check)}}
	s := &Service{installations: store, configs: configs, host: &fakeServiceHost{startResult: client}}
	target := RequestSystem{
		PluginID: installed.PluginID, InstallationID: id, runtime: runtimeOf(installed),
		CapabilityID: "requests", ImportFromRouter: "router",
	}
	entries := map[string]map[string]any{
		"main":  {"url": "https://first.example", "api_key": "synthetic-credential"},
		"extra": {"url": "https://second.example", "api_key": "other"},
	}
	save := func(pgx.Tx) error { return nil }
	// Replacing a plugin can change just the path, leaving its version and
	// runtime generation the same.
	if err := s.ImportRequestConfig(ctx, target, entries, nil, save); !errors.Is(err, ErrInstallationChanged) {
		t.Fatalf("replaced package: %v", err)
	}
	target.runtime.installPath = path
	if err := s.ImportRequestConfig(ctx, target, entries, nil, save); !isInvalidConfig(err) || strings.Contains(err.Error(), "synthetic-credential") {
		t.Fatalf("unsafe rejection: %v", err)
	}
	if len(check.lastReq.GetConfig()) != 2 || !check.lastReq.GetBeforeSave() {
		t.Fatal("plugin did not check both staged entries together")
	}
	check.resp.Ok = true
	conflict := errors.New("routes changed")
	if err := s.ImportRequestConfig(ctx, target, entries, func(*pluginhost.RequestSystemClient) error { return conflict }, save); !errors.Is(err, conflict) {
		t.Fatalf("refused route override: %v", err)
	}
	if err := s.ImportRequestConfig(ctx, target, entries, nil, func(pgx.Tx) error { return conflict }); !errors.Is(err, conflict) {
		t.Fatalf("failed rules import: %v", err)
	}
	if rows, err := configs.ListGlobalConfigs(ctx, id); err != nil || len(rows) != 0 {
		t.Fatalf("found %d entries after failed import: %v", len(rows), err)
	}
	if err := s.ImportRequestConfig(ctx, target, entries, nil, save); err != nil {
		t.Fatal(err)
	}
	after, err := store.GetByID(ctx, id)
	if err != nil || after.RuntimeGeneration != installed.RuntimeGeneration+1 {
		t.Fatalf("generation did not advance once: %v", err)
	}
	if err := s.ImportRequestConfig(ctx, target, entries, nil, save); !errors.Is(err, ErrInstallationChanged) {
		t.Fatalf("stale plan: %v", err)
	}
	target.runtime = runtimeOf(after)
	entries["main"]["api_key"] = "changed"
	if err := s.ImportRequestConfig(ctx, target, entries, nil, save); !errors.Is(err, ErrImportConfigured) {
		t.Fatalf("overwriting settings: %v", err)
	}
	rows, err := configs.ListGlobalConfigs(ctx, id)
	if err != nil || len(rows) != 2 || rows[1].Value["api_key"] != "synthetic-credential" {
		t.Fatalf("saved credentials did not survive the retry: %v", err)
	}
	var encrypted int
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM plugin_runtime_configs WHERE plugin_installation_id=$1 AND config_value ? $2", id, encryptedRuntimeConfigField).Scan(&encrypted); err != nil || encrypted != 2 {
		t.Fatalf("%d encrypted rows: %v", encrypted, err)
	}
}
