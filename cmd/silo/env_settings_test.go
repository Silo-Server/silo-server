package main

import (
	"context"
	"maps"
	"testing"

	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/mail"
	"github.com/Silo-Server/silo-server/internal/serversettings"
)

type memorySettings map[string]string

func (s memorySettings) Get(_ context.Context, key string) (string, error) { return s[key], nil }
func (s memorySettings) Set(_ context.Context, key, value string) error {
	s[key] = value
	return nil
}
func (s memorySettings) GetAll(context.Context) (map[string]string, error) {
	return maps.Clone(s), nil
}
func (s memorySettings) UpdateAtomic(_ context.Context, update func(map[string]string) (map[string]string, error)) error {
	writes, err := update(maps.Clone(s))
	if err == nil {
		maps.Copy(s, writes)
	}
	return err
}

// Each start records the address in use, then applies the environment. Only a
// server that already used a private address keeps links on it.
func TestStartupKeepsLinksOnlyOnAnUpgradedServersAddress(t *testing.T) {
	const address, other = "http://192.168.1.20:8080", "http://192.168.1.21:8080"
	start := func(t *testing.T, store memorySettings, publicURL string) string {
		t.Helper()
		repo := serversettings.NewEncryptedSettingsRepo(store, nil)
		if err := keepPublicURL(t.Context(), repo); err != nil {
			t.Fatal(err)
		}
		env, err := config.ReadEnvSettings(func(name string) string {
			if name == "SILO_PUBLIC_URL" {
				return publicURL
			}
			return ""
		}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := applyEnvSettings(t.Context(), repo, map[string]string{}, env, deploymentAIProviders{}, ""); err != nil {
			t.Fatal(err)
		}
		return mail.AccountLinkBase(t.Context(), repo, "")
	}
	const key = config.ServerPublicURLSettingKey
	for _, tc := range []struct {
		name   string
		stored memorySettings
		starts []string // SILO_PUBLIC_URL on each start
		want   string
	}{
		{"upgraded", memorySettings{key: address}, []string{"", ""}, address},
		{"upgraded, address from the environment", memorySettings{key: address}, []string{address + "/", address}, address},
		{"upgraded, then another address in the environment and back", memorySettings{key: address}, []string{address, other, address}, ""},
		{"new", memorySettings{}, []string{""}, ""},
		{"new with a private address in the environment", memorySettings{}, []string{address, address}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got string
			for _, publicURL := range tc.starts {
				got = start(t, tc.stored, publicURL)
			}
			if got != tc.want {
				t.Fatalf("links use %q, want %q", got, tc.want)
			}
		})
	}
}
