package api

import (
	"bytes"
	"context"
	"maps"
	"testing"

	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/config"
)

type mapSettings map[string]string

func (m mapSettings) Get(_ context.Context, key string) (string, error) { return m[key], nil }
func (m mapSettings) Set(_ context.Context, key, value string) error    { m[key] = value; return nil }
func (m mapSettings) GetAll(context.Context) (map[string]string, error) {
	return maps.Clone(map[string]string(m)), nil
}

// A node's configuration is built from every setting but the stored stream
// signing keys: a document gets the public halves from the token service,
// and the private ones never reach the code that builds it.
func TestNodeConfigSettingsLeaveOutTheStreamSigningKeys(t *testing.T) {
	stored := auth.NewStreamSigningKeysFromSeed(bytes.Repeat([]byte{9}, 32))
	settings, err := nodeConfigSettings(mapSettings{
		config.StreamSigningKeysSettingKey: stored,
		config.StorageTransitionTargetKey:  "staged",
		"server.log_level":                 "debug",
	})(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(settings) != 1 || settings["server.log_level"] != "debug" {
		t.Fatalf("node configuration settings = %v, want the log level alone", settings)
	}
}
