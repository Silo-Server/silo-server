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

// A server that already ran on an address Silo no longer accepts still starts
// after an upgrade; a new one is refused.
func TestCheckEnvironmentSettingsKeepsStartingOnAnOldPublicURL(t *testing.T) {
	const old = "http://0.0.0.0:8080"
	env := readEnv(t, map[string]string{"SILO_PUBLIC_URL": old + "/"})
	checked, err := CheckEnvironmentSettings(map[string]string{config.ServerPublicURLSettingKey: old}, env, false)
	if err != nil || len(checked) != 1 || checked[0].Value != old {
		t.Errorf("address already stored: %v, %v", checked, err)
	}
	if _, err := CheckEnvironmentSettings(map[string]string{}, env, false); err == nil || !strings.Contains(err.Error(), "SILO_PUBLIC_URL") {
		t.Errorf("new address: error = %v, want a refusal naming SILO_PUBLIC_URL", err)
	}
}
