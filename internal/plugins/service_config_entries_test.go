package plugins

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
)

// An entry of a repeatable schema is checked, masked and saved like any other,
// under a key Silo makes.
func TestRepeatedConfigEntries(t *testing.T) {
	yes := &pluginv1.TestConfigurationResponse{Ok: true}
	manifest := &pluginv1.PluginManifest{}
	service, rpc, store := checkedConfig(t, nil, yes, func(schema *pluginv1.ConfigSchema) {
		schema.Key, schema.Required, schema.Repeatable, schema.NameField = "server", false, true, "folder"
		schema.AdminForm.Fields[2] = &pluginv1.AdminFormField{Key: "folder", Control: pluginv1.AdminFormControl_ADMIN_FORM_CONTROL_TEXT, Required: true}
		manifest.GlobalConfigSchema = []*pluginv1.ConfigSchema{schema}
	})
	store.configsByInstallation[7] = nil
	ctx := t.Context()
	saved := func() []*RuntimeConfig { return store.configsByInstallation[7] }

	key, err := service.AddGlobalConfigEntry(ctx, 7, "server", map[string]any{"url": "http://one", "api_key": "k"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(key, "server/") || rpc.lastReq.GetEditedKey() != key || !rpc.lastReq.GetBeforeSave() || len(saved()) != 1 || saved()[0].Key != key {
		t.Fatalf("added %q, asked %v, stored %v", key, rpc.lastReq, saved())
	}
	if secrets := GlobalConfigSecretFields(manifest, key); !reflect.DeepEqual(secrets, []string{"api_key"}) {
		t.Errorf("secret fields = %v", secrets)
	}
	// Another address does not get the saved key.
	if err := service.SetGlobalConfigWithClears(ctx, 7, key, map[string]any{"url": "http://two", "api_key": ""}, nil); err != nil {
		t.Fatal(err)
	}
	if want := (map[string]any{"url": "http://two"}); !reflect.DeepEqual(saved()[0].Value, want) {
		t.Errorf("stored %v, want %v", saved()[0].Value, want)
	}

	// The plugin can refuse a removal, such as of a server still in use.
	yes.Ok, yes.Message = false, "Still in use."
	if refused, ok := errors.AsType[*ConnectionTestError](service.RemoveGlobalConfigEntry(ctx, 7, key)); !ok || refused.Message != "Still in use." || len(saved()) != 1 {
		t.Errorf("refused removal: %v, stored %v", refused, saved())
	}
	if entry := rpc.lastReq.GetConfig(); len(entry) != 1 || len(entry[0].GetValue().GetFields()) != 0 {
		t.Errorf("a removal was checked with %v", entry)
	}
	yes.Ok = true
	if err := service.RemoveGlobalConfigEntry(ctx, 7, key); err != nil || len(saved()) != 0 {
		t.Errorf("removal: %v, stored %v", err, saved())
	}

	// Saving an edit of one that is gone does not bring it back.
	if err := service.SetGlobalConfig(ctx, 7, key, map[string]any{"url": "http://one"}); !errors.Is(err, ErrConfigEntryNotFound) {
		t.Errorf("edit of a removed entry = %v", err)
	}
	if err := service.RemoveGlobalConfigEntry(ctx, 7, key); !errors.Is(err, ErrConfigEntryNotFound) {
		t.Errorf("second removal = %v", err)
	}
	for _, other := range []string{"server/a", "elsewhere"} {
		if _, err := service.AddGlobalConfigEntry(ctx, 7, other, nil); !isInvalidConfig(err) {
			t.Errorf("adding to %q = %v", other, err)
		}
	}
	for range maxRepeatedEntries {
		if _, err := service.AddGlobalConfigEntry(ctx, 7, "server", map[string]any{"url": "http://one"}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := service.AddGlobalConfigEntry(ctx, 7, " server ", map[string]any{"url": "http://one"}); !isInvalidConfig(err) {
		t.Errorf("one too many = %v", err)
	}
}

func isInvalidConfig(err error) bool {
	_, ok := errors.AsType[*ConfigValidationError](err)
	return ok
}
