package handlers

import (
	"maps"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/config"
)

// TestSettingsWritesRefuseWhatNothingReads: both settings writes refuse a
// value that could never take effect, without writing the rest of the batch,
// and still accept rows an older version left behind when a client sends them
// back unchanged or clears them.
func TestSettingsWritesRefuseWhatNothingReads(t *testing.T) {
	const backend, sqlite = "userdb.backend", "sqlite"
	for _, tc := range []struct {
		name       string
		stored     map[string]string
		running    string
		key, value string
		refusal    string // part of the message; empty when the save is accepted
	}{
		{name: "misspelled", key: "playback.hw_acel", value: "auto", refusal: "not a setting"},
		{name: "misspelled default", key: "defaults.ui.next_up_mod", value: "x", refusal: "not a setting"},
		{name: "retired", key: "opslog.enabled", value: "false", refusal: "not a setting"},
		{name: "retired secret", key: "s3.user_db_secret_key", value: "x", refusal: "not a setting"},
		{name: "retired request key", key: "requests.radarr.api_key", value: "x", refusal: "not a setting"},
		{name: "listen address", key: "server.listen", value: ":9000", refusal: "PORT"},
		{name: "mode", key: "server.mode", value: "api", refusal: "MODE"},
		{name: "Jellyfin listen address", key: "jellyfin_compat.listen", value: ":9001", refusal: "JF_PORT"},
		{name: "database", key: "database.url", value: "postgres://elsewhere", refusal: "DATABASE_URL_FILE"},
		{name: "SQLite on PostgreSQL", running: "postgres", key: backend, value: sqlite, refusal: "sqlite"},
		{
			name: "SQLite on PostgreSQL with a row", stored: map[string]string{backend: "postgres"},
			running: "postgres", key: backend, value: sqlite, refusal: "sqlite",
		},
		{name: "SQLite kept", stored: map[string]string{backend: sqlite}, running: sqlite, key: backend, value: sqlite},
		{
			name: "SQLite restored before the restart", stored: map[string]string{backend: "postgres"},
			running: sqlite, key: backend, value: sqlite,
		},
		{name: "leaving SQLite", stored: map[string]string{backend: sqlite}, running: sqlite, key: backend, value: "postgres"},
		{
			name: "old row sent back", stored: map[string]string{"scanner.schedule": "*/15 * * * *"},
			key: "scanner.schedule", value: "*/15 * * * *",
		},
		{
			name: "old row changed", stored: map[string]string{"scanner.schedule": "*/15 * * * *"},
			key: "scanner.schedule", value: "0 * * * *", refusal: "not a setting",
		},
		{name: "old row cleared", stored: map[string]string{"server.listen": ":9000"}, key: "server.listen", value: ""},
		{name: "old switch cleared", stored: map[string]string{"s3.user_db_path_style": "true"}, key: "s3.user_db_path_style", value: ""},
		{name: "no default", key: "audiobooks.abs.login_disabled", value: "true"},
		{name: "administrator default", key: "defaults.ui.next_up_mode", value: ""},
	} {
		for _, single := range []bool{true, false} {
			store := &fakeServerSettingsStore{values: maps.Clone(tc.stored)}
			h := &AdminHandler{SettingsRepo: store, Config: &config.Config{UserDB: config.UserDBConfig{Backend: tc.running}}}
			err := saveAdminSetting(t, h, tc.key, tc.value, single)
			if tc.refusal == "" {
				if err != nil {
					t.Errorf("%s (single %v): %v", tc.name, single, err)
				}
				if got := store.values[tc.key]; got != tc.value {
					t.Errorf("%s (single %v): stored %q, want %q", tc.name, single, got, tc.value)
				}
				continue
			}
			if adminErrorStatus(err) != 400 || !strings.Contains(err.Error(), tc.refusal) {
				t.Errorf("%s (single %v): err = %v, want a 400 naming %q", tc.name, single, err, tc.refusal)
			}
			if !maps.Equal(store.values, tc.stored) {
				t.Errorf("%s (single %v): stored %v after a refusal", tc.name, single, store.values)
			}
		}
	}
}

// TestRefusedSettingKeepsTheWholeBatchUnwritten: a valid value next to a
// refused one is not saved either.
func TestRefusedSettingKeepsTheWholeBatchUnwritten(t *testing.T) {
	stored := map[string]string{"branding.server_name": "Casa"}
	store := &fakeServerSettingsStore{values: maps.Clone(stored)}
	_, err := (&AdminHandler{SettingsRepo: store}).UpdateAdminSettings(t.Context(),
		map[string]string{"branding.server_name": "Villa", "playback.hw_acel": "auto"}, nil)
	requireAdminError(t, err, 400, "")
	if !maps.Equal(store.values, stored) {
		t.Fatalf("stored %v after a refusal", store.values)
	}
}

// TestClearingADeadSettingAsksForNoRestart: the rows an administrator may
// clear sit in namespaces whose live settings need a restart, but nothing
// reads them.
func TestClearingADeadSettingAsksForNoRestart(t *testing.T) {
	for key, stored := range map[string]string{
		"s3.user_db_path_style": "true",
		"database.url":          "postgres://elsewhere",
	} {
		h := &AdminHandler{SettingsRepo: &fakeServerSettingsStore{values: map[string]string{key: stored}}}
		result, err := h.UpdateAdminSettings(t.Context(), map[string]string{key: ""}, nil)
		if err != nil {
			t.Fatalf("clear %s: %v", key, err)
		}
		if result.RestartRequired {
			t.Errorf("clearing %s asks for a restart", key)
		}
	}
}
