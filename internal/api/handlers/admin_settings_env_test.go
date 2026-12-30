package handlers

import (
	"errors"
	"maps"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/blobstore"
	"github.com/Silo-Server/silo-server/internal/catalog"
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

// TestMeilisearchWithoutURL: a save cannot leave Meilisearch selected without
// a URL, but the environment asking for that must not stop startup.
func TestMeilisearchWithoutURL(t *testing.T) {
	const provider, url = catalog.SearchSettingProvider, catalog.SearchSettingMeilisearchURL
	const address = "http://meilisearch:7700"
	for _, tc := range []struct {
		name    string
		stored  map[string]string
		save    map[string]string
		refused bool
	}{
		{"select without a URL", nil, map[string]string{provider: "meilisearch"}, true},
		{"select with a URL", nil, map[string]string{provider: "meilisearch", url: address}, false},
		{"clear the URL in use", map[string]string{provider: "meilisearch", url: address}, map[string]string{url: ""}, true},
		{"unrelated save on a server already without one", map[string]string{provider: "meilisearch"}, map[string]string{"branding.server_name": "Home"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := &AdminHandler{SettingsRepo: &fakeServerSettingsStore{values: maps.Clone(tc.stored)}}
			_, err := h.UpdateAdminSettings(t.Context(), tc.save, nil)
			if len(tc.save) == 1 {
				for key, value := range tc.save {
					single := &AdminHandler{SettingsRepo: &fakeServerSettingsStore{values: maps.Clone(tc.stored)}}
					if _, singleErr := single.UpdateAdminSetting(t.Context(), key, value, nil); (singleErr != nil) != (err != nil) {
						t.Errorf("single-key save: %v, batch save: %v; want the same answer", singleErr, err)
					}
				}
			}
			apiErr, ok := errors.AsType[*APIError](err)
			if refused := ok && apiErr.Code == adminInvalidSettingsCode; refused != tc.refused || (err != nil && !refused) {
				t.Errorf("save: %v, want refused = %v", err, tc.refused)
			}
		})
	}
	if _, err := CheckEnvironmentSettings(nil, readEnv(t, map[string]string{"SILO_SEARCH_PROVIDER": "meilisearch"}), false); err != nil {
		t.Errorf("startup with SILO_SEARCH_PROVIDER alone: %v", err)
	}
}
