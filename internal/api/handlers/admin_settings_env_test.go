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

// A link lifetime below the minimum that is already stored must not stop a
// server that worked before the minimum existed; a new one is refused.
func TestCheckEnvironmentSettingsKeepsAStoredShortLinkLifetime(t *testing.T) {
	env := map[string]string{"SILO_S3_PUBLIC_TOKEN_TTL": "60"}
	if _, err := CheckEnvironmentSettings(map[string]string{"s3.public_token_ttl": "60"}, readEnv(t, env), false); err != nil {
		t.Errorf("stored lifetime: %v", err)
	}
	if _, err := CheckEnvironmentSettings(nil, readEnv(t, env), false); err == nil || !strings.Contains(err.Error(), "SILO_S3_PUBLIC_TOKEN_TTL") {
		t.Errorf("new lifetime: error = %v, want a refusal naming SILO_S3_PUBLIC_TOKEN_TTL", err)
	}
}
