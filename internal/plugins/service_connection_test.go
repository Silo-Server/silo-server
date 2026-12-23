package plugins

import (
	"context"
	"reflect"
	"slices"
	"testing"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
)

type fakeServiceConfigStore struct {
	configsByInstallation map[int][]*RuntimeConfig
	puts                  []putGlobalConfigCall
	putErr                error
	casFailures           int
	casCalls              int
	concurrentUpdates     map[string]any
}

type putGlobalConfigCall struct {
	installationID int
	key            string
	value          map[string]any
}

func TestSetGlobalConfigWithClearsPreservesAndExplicitlyClearsNestedSecretObject(t *testing.T) {
	manifest := connectionTestManifest(t, "silo.metadb", "0.0.36")
	manifest.GlobalConfigSchema[0].JsonSchema = `{
		"type":"object",
		"properties":{
			"connection":{
				"type":"object",
				"properties":{
					"api_key":{"type":"string","format":"password"},
					"endpoint":{"type":"string"}
				},
				"additionalProperties":false
			},
			"region":{"type":"string"}
		},
		"additionalProperties":false
	}`
	manifest.GlobalConfigSchema[0].AdminForm = nil
	service, store := connectionConfigService(t, manifest, map[string]any{
		"connection": map[string]any{
			"api_key":  "clawrouter-e2e-secret",
			"endpoint": "https://old.example.invalid",
		},
		"region": "old",
	})

	err := service.SetGlobalConfigWithClears(
		context.Background(),
		7,
		"connection",
		map[string]any{
			"connection": map[string]any{
				"api_key":  "",
				"endpoint": "",
			},
			"region": "new",
		},
		nil,
	)
	if err != nil {
		t.Fatal(err)
	}
	if len(store.puts) != 1 {
		t.Fatalf("put calls = %d, want 1", len(store.puts))
	}
	connection := store.puts[0].value["connection"].(map[string]any)
	if connection["api_key"] != "clawrouter-e2e-secret" ||
		connection["endpoint"] != "" {
		t.Fatalf("persisted connection = %#v", connection)
	}

	err = service.SetGlobalConfigWithClears(
		context.Background(),
		7,
		"connection",
		map[string]any{"region": "new"},
		[]string{"connection"},
	)
	if err != nil {
		t.Fatal(err)
	}
	if len(store.puts) != 2 {
		t.Fatalf("put calls = %d, want 2", len(store.puts))
	}
	if _, present := store.puts[1].value["connection"]; present {
		t.Fatalf("explicitly cleared connection remained: %#v", store.puts[1].value)
	}
}

// stagedSavedPassword is the stored bind_password in
// TestStagedConfigReusesSecretsOnlyWithSavedSettings.
const stagedSavedPassword = "saved-bind-password"

type stagedSecretCase struct {
	name         string
	submitted    map[string]any
	clearSecrets []string
	requireToken bool
	wantPassword any // nil: absent
	wantToken    any
	// wantServerKey is servers.main.key; the zero value means it was
	// not checked, because the row leaves servers out.
	wantServerKey any
	wantErr       bool
	// sameSettings rows keep undeclared stored fields.
	sameSettings bool
}

func stagedSecretStored() map[string]any {
	return map[string]any{
		"urls":            "ldaps://directory.example.invalid",
		"bind_dn":         "cn=silo,dc=example,dc=invalid",
		"bind_password":   stagedSavedPassword,
		"ca_pem":          "",
		"start_tls":       false,
		"connect_timeout": float64(10),
		"plugin_owned":    "retained",
		"service": map[string]any{
			"endpoint": "https://api.example.invalid",
			"token":    "saved-token",
		},
		"servers": map[string]any{
			"main": map[string]any{"url": "https://api.example.invalid", "key": "saved-server-key"},
		},
	}
}

// stagedSecretSubmission is the stored entry as the admin form sends it back,
// secrets left out, after edit.
func stagedSecretSubmission(edit func(map[string]any)) map[string]any {
	value := map[string]any{
		"urls":            "ldaps://directory.example.invalid",
		"bind_dn":         "cn=silo,dc=example,dc=invalid",
		"ca_pem":          "",
		"connect_timeout": 10,
		"service":         map[string]any{"endpoint": "https://api.example.invalid"},
	}
	if edit != nil {
		edit(value)
	}
	return value
}

func stagedSecretSchema(requireToken bool) string {
	required := ""
	if requireToken {
		required = `,"required":["token"]`
	}
	return `{
		"type":"object",
		"properties":{
			"urls":{"type":"string"},
			"bind_dn":{"type":"string"},
			"bind_password":{"type":"string","writeOnly":true},
			"ca_pem":{"type":"string"},
			"start_tls":{"type":"boolean","default":false},
			"page_size":{"type":"number","default":100},
			"connect_timeout":{"type":"number"},
			"service":{
				"type":"object",
				"properties":{
					"endpoint":{"type":"string"},
					"token":{"type":"string","writeOnly":true}
				}` + required + `
			},
			"servers":{
				"type":"object",
				"additionalProperties":{
					"type":"object",
					"properties":{
						"url":{"type":"string"},
						"key":{"type":"string","writeOnly":true}
					}
				}
			}
		}
	}`
}

var stagedSecretCases = []stagedSecretCase{
	{
		name:         "saved settings with the secret left out",
		sameSettings: true,
		submitted:    stagedSecretSubmission(nil),
		wantPassword: stagedSavedPassword,
		wantToken:    "saved-token",
	},
	{
		name:      "one secret typed, another left out",
		submitted: stagedSecretSubmission(func(v map[string]any) { v["bind_password"] = "typed-password" }),
		// The typed secret may itself be a destination, so the
		// other stored secrets stay behind.
		wantPassword: "typed-password",
	},
	{
		name:      "changed server",
		submitted: stagedSecretSubmission(func(v map[string]any) { v["urls"] = "ldap://elsewhere.example.invalid:389" }),
	},
	{
		name:      "changed nested endpoint",
		submitted: stagedSecretSubmission(func(v map[string]any) { v["service"] = map[string]any{"endpoint": "https://elsewhere.example.invalid"} }),
	},
	{
		name:         "saved settings with a cleared secret",
		sameSettings: true,
		submitted:    stagedSecretSubmission(nil),
		clearSecrets: []string{"bind_password"},
		wantToken:    "saved-token",
	},
	{
		// Matching the stored key must not bring back the other stored
		// secrets, or the result would confirm the guess.
		name: "stored key guessed inside an object of secrets",
		submitted: stagedSecretSubmission(func(v map[string]any) {
			v["servers"] = map[string]any{"main": map[string]any{"url": "https://api.example.invalid", "key": "saved-server-key"}}
		}),
		wantServerKey: "saved-server-key",
	},
	{
		name: "changed URL inside an object of secrets",
		submitted: stagedSecretSubmission(func(v map[string]any) {
			v["servers"] = map[string]any{"main": map[string]any{"url": "https://elsewhere.example.invalid", "key": ""}}
		}),
		wantServerKey: nil,
	},
	{
		name:         "changed server with a required secret left out",
		submitted:    stagedSecretSubmission(func(v map[string]any) { v["urls"] = "ldap://elsewhere.example.invalid" }),
		requireToken: true,
		wantErr:      true,
	},
}

// TestStagedConfigReusesSecretsOnlyWithSavedSettings: a connection test
// fills a blank secret from the stored entry only while every other setting
// matches what was saved, so a staged destination never receives a saved
// credential (issue #2796).
func TestStagedConfigReusesSecretsOnlyWithSavedSettings(t *testing.T) {
	for _, tc := range stagedSecretCases {
		t.Run(tc.name, func(t *testing.T) {
			manifest := connectionTestManifest(t, "silo.auth.ldap", "0.1.0")
			manifest.GlobalConfigSchema[0].JsonSchema = stagedSecretSchema(tc.requireToken)
			manifest.GlobalConfigSchema[0].AdminForm = nil
			service, _ := connectionConfigService(t, manifest, stagedSecretStored())

			staged, err := service.prepareStagedGlobalConfig(t.Context(), 7, manifest, "connection", tc.submitted, tc.clearSecrets, func(err error) error { return err })
			if tc.wantErr {
				if err == nil {
					t.Fatalf("staged = %#v, want a validation error", staged)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got, present := staged["bind_password"]; (tc.wantPassword == nil && present) || (tc.wantPassword != nil && got != tc.wantPassword) {
				t.Fatalf("bind_password = %#v (present %v), want %#v", got, present, tc.wantPassword)
			}
			serviceValue, _ := staged["service"].(map[string]any)
			if got, present := serviceValue["token"]; (tc.wantToken == nil && present) || (tc.wantToken != nil && got != tc.wantToken) {
				t.Fatalf("service.token = %#v (present %v), want %#v", got, present, tc.wantToken)
			}
			if _, sent := tc.submitted["servers"]; sent {
				servers, _ := staged["servers"].(map[string]any)
				main, _ := servers["main"].(map[string]any)
				got := main["key"]
				if tc.wantServerKey == nil && got == "" {
					got = nil // a blank key is no key
				}
				if got != tc.wantServerKey {
					t.Fatalf("servers.main.key = %#v, want %#v", main["key"], tc.wantServerKey)
				}
			}
			if got, present := staged["plugin_owned"]; present != tc.sameSettings {
				t.Fatalf("undeclared stored field = %#v (present %v), want present %v", got, present, tc.sameSettings)
			}
		})
	}
}

func TestSetGlobalConfigRetriesConcurrentMerge(t *testing.T) {
	manifest := connectionTestManifest(t, "silo.metadb", "0.0.36")
	manifest.GlobalConfigSchema[0].JsonSchema = `{
		"type":"object",
		"properties":{"display_name":{"type":"string"}}
	}`
	manifest.GlobalConfigSchema[0].AdminForm = nil
	service, store := connectionConfigService(t, manifest, map[string]any{
		"display_name": "old",
		"plugin_state": map[string]any{"cursor": "old"},
	})
	store.casFailures = 1
	store.concurrentUpdates = map[string]any{
		"plugin_state": map[string]any{"cursor": "concurrent"},
	}

	err := service.SetGlobalConfig(
		context.Background(),
		7,
		"connection",
		map[string]any{"display_name": "new"},
	)
	if err != nil {
		t.Fatal(err)
	}
	if store.casCalls != 2 {
		t.Fatalf("CAS calls = %d, want 2", store.casCalls)
	}
	if len(store.puts) != 1 {
		t.Fatalf("successful writes = %d, want 1", len(store.puts))
	}
	if store.puts[0].value["display_name"] != "new" {
		t.Fatalf("display_name = %#v, want new", store.puts[0].value["display_name"])
	}
	wantState := map[string]any{"cursor": "concurrent"}
	if !reflect.DeepEqual(store.puts[0].value["plugin_state"], wantState) {
		t.Fatalf(
			"plugin_state = %#v, want concurrent update %#v",
			store.puts[0].value["plugin_state"],
			wantState,
		)
	}
}

func (f *fakeServiceConfigStore) ListGlobalConfigs(
	_ context.Context,
	installationID int,
) ([]*RuntimeConfig, error) {
	configs := f.configsByInstallation[installationID]
	result := make([]*RuntimeConfig, 0, len(configs))
	for _, config := range configs {
		if config == nil {
			continue
		}
		cloned := *config
		cloned.Value = cloneConfigMap(config.Value)
		result = append(result, &cloned)
	}
	return result, nil
}

func (f *fakeServiceConfigStore) PutGlobalConfig(
	_ context.Context,
	installationID int,
	key string,
	value map[string]any,
) error {
	f.puts = append(f.puts, putGlobalConfigCall{
		installationID: installationID,
		key:            key,
		value:          cloneConfigMap(value),
	})
	return f.putErr
}

func (f *fakeServiceConfigStore) DeleteGlobalConfig(_ context.Context, installationID int, key string, _ time.Time) (bool, error) {
	f.configsByInstallation[installationID] = slices.DeleteFunc(f.configsByInstallation[installationID], func(config *RuntimeConfig) bool { return config.Key == key })
	return true, nil
}

func (f *fakeServiceConfigStore) CompareAndSwapGlobalConfig(
	_ context.Context,
	installationID int,
	key string,
	value map[string]any,
	expectedUpdatedAt *time.Time,
) (bool, error) {
	f.casCalls++
	if f.putErr != nil {
		return false, f.putErr
	}
	configs := f.configsByInstallation[installationID]
	var existing *RuntimeConfig
	for _, config := range configs {
		if config != nil && config.Key == key {
			existing = config
			break
		}
	}
	if f.casFailures > 0 {
		f.casFailures--
		if existing != nil {
			for field, update := range f.concurrentUpdates {
				existing.Value[field] = cloneConfigValue(update)
			}
			existing.UpdatedAt = existing.UpdatedAt.Add(time.Second)
		}
		return false, nil
	}
	switch {
	case existing == nil && expectedUpdatedAt != nil:
		return false, nil
	case existing != nil && (expectedUpdatedAt == nil ||
		!existing.UpdatedAt.Equal(*expectedUpdatedAt)):
		return false, nil
	}
	if existing == nil {
		existing = &RuntimeConfig{
			InstallationID: installationID,
			Key:            key,
		}
		f.configsByInstallation[installationID] = append(configs, existing)
	}
	existing.Value = cloneConfigValue(value).(map[string]any)
	existing.UpdatedAt = existing.UpdatedAt.Add(time.Second)
	f.puts = append(f.puts, putGlobalConfigCall{
		installationID: installationID,
		key:            key,
		value:          cloneConfigValue(value).(map[string]any),
	})
	return true, nil
}

// connectionConfigService serves manifest as installation 7 with stored saved
// under its "connection" key.
func connectionConfigService(t *testing.T, manifest *pluginv1.PluginManifest, stored map[string]any) (*Service, *fakeServiceConfigStore) {
	t.Helper()
	store := &fakeServiceConfigStore{configsByInstallation: map[int][]*RuntimeConfig{
		7: {{InstallationID: 7, Key: "connection", Value: stored}},
	}}
	return &Service{installations: installedPluginStore(t, 7, manifest), configs: store}, store
}

func connectionTestManifest(t *testing.T, pluginID, version string) *pluginv1.PluginManifest {
	t.Helper()

	manifest := testPluginManifest(t, pluginID, version)
	manifest.GlobalConfigSchema = []*pluginv1.ConfigSchema{
		{
			Key:        "connection",
			Title:      "Connection",
			Required:   true,
			JsonSchema: `{"type":"object","properties":{"api_key":{"type":"string"}},"required":["api_key"],"additionalProperties":false}`,
		},
	}
	return manifest
}
