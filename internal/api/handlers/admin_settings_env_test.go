package handlers

import (
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/blobstore"
	"github.com/Silo-Server/silo-server/internal/config"
)

func readEnv(t *testing.T, env map[string]string) config.EnvSettings {
	t.Helper()
	settings, err := config.ReadEnvSettings(func(name string) string { return env[name] }, nil)
	if err != nil {
		t.Fatal(err)
	}
	return settings
}

// Once artwork is written, its location moves only through a managed
// transition, from the environment as from an admin save.
func TestCheckEnvironmentSettingsKeepsRecordedStorage(t *testing.T) {
	root := t.TempDir()
	stored := map[string]string{
		"artwork.storage_backend":    "local",
		"artwork.local_path":         root,
		blobstore.IdentitySettingKey: "local|" + root,
	}
	_, err := CheckEnvironmentSettings(stored, readEnv(t, map[string]string{"SILO_ARTWORK_PATH": t.TempDir()}), false)
	if err == nil || !strings.Contains(err.Error(), "SILO_ARTWORK_PATH") {
		t.Errorf("moving recorded storage: error = %v, want a refusal naming SILO_ARTWORK_PATH", err)
	}
	if _, err := CheckEnvironmentSettings(stored, readEnv(t, map[string]string{"SILO_ARTWORK_PATH": root, "SILO_S3_PUBLIC_REGION": "eu-west-1"}), false); err != nil {
		t.Errorf("recorded location with other storage settings: %v", err)
	}
}

// An invalid network range is refused wherever the setting can be set, and a
// valid list is stored in canonical form.
func TestLocalNetworksSettingValidation(t *testing.T) {
	const key, valid, canonical = "clientip.local_networks", "2001:db8:1::/48,100.64.0.0/10 ,", "2001:db8:1::/48, 100.64.0.0/10"
	save := map[string]func(*AdminHandler, string) error{
		"single": func(h *AdminHandler, value string) error {
			_, err := h.UpdateAdminSetting(t.Context(), key, value, nil)
			return err
		},
		"batch": func(h *AdminHandler, value string) error {
			_, err := h.UpdateAdminSettings(t.Context(), map[string]string{key: value}, nil)
			return err
		},
	}
	for name, save := range save {
		store := newSerializedSettingsStore(map[string]string{})
		h := &AdminHandler{SettingsRepo: store}
		for _, invalid := range []string{"2001:db8:1::5", "100.64.0.0/33", "home"} {
			if err := save(h, invalid); err == nil || !strings.Contains(err.Error(), key) {
				t.Errorf("%s save of %q: error = %v, want a refusal naming %s", name, invalid, err, key)
			}
		}
		if err := save(h, valid); err != nil || store.values[key] != canonical {
			t.Errorf("%s save of %q: stored %q, error %v, want %q", name, valid, store.values[key], err, canonical)
		}
	}
	if _, err := CheckEnvironmentSettings(nil, readEnv(t, map[string]string{"SILO_LOCAL_NETWORKS": "home"}), false); err == nil || !strings.Contains(err.Error(), "SILO_LOCAL_NETWORKS") {
		t.Errorf("invalid environment value: error = %v, want a refusal naming SILO_LOCAL_NETWORKS", err)
	}
}
