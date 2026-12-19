package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The one-time YAML import writes what it maps straight into server_settings,
// with no machine-managed check of its own. It maps a fixed set of fields, so
// a silo.yaml cannot plant stream signing keys, whatever it spells.
func TestYAMLImportCannotWriteTheStreamSigningKeys(t *testing.T) {
	path := filepath.Join(t.TempDir(), "silo.yaml")
	yaml := "auth:\n  jwt_secret: from-yaml\n  stream_signing_keys: forged\nauth.stream_signing_keys: forged\nstream_signing_keys: forged\n"
	if err := os.WriteFile(path, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	settings, err := YAMLToSettingsMap(path)
	if err != nil {
		t.Fatal(err)
	}
	if settings["auth.jwt_secret"] != "from-yaml" {
		t.Fatal("the fixture's auth section was not read")
	}
	for key, value := range settings {
		if key == StreamSigningKeysSettingKey || strings.Contains(value, "forged") {
			t.Fatalf("the import writes %s = %q", key, value)
		}
	}
}
