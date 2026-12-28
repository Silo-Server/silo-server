package handlers

import (
	"context"
	"testing"

	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/publicurl"
)

// This store deliberately returns the same map to detect mutation by readers.
type sharedAdminInspectionStore struct{ fakeServerSettingsStore }

func (s *sharedAdminInspectionStore) GetAll(context.Context) (map[string]string, error) {
	return s.values, nil
}
func TestAdminSettingsInspectionRedactionDoesNotMutateStore(t *testing.T) {
	s := &sharedAdminInspectionStore{fakeServerSettingsStore{values: map[string]string{"tmdb.api_key": "synthetic-secret", "ai.chatgpt.credentials": `{"refresh_token":"synthetic"}`, "server.log_level": "debug"}}}
	h := &AdminHandler{SettingsRepo: s}
	for _, effective := range []bool{false, true} {
		values, err := h.InspectAdminSettings(t.Context(), effective)
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := values["tmdb.api_key"]; ok {
			t.Fatal("secret returned")
		}
		if _, ok := values["ai.chatgpt.credentials"]; ok {
			t.Fatal("ChatGPT credentials returned")
		}
		if s.values["tmdb.api_key"] != "synthetic-secret" {
			t.Fatal("shared store mutated")
		}
		if effective && values["database.max_connections"] != "20" {
			t.Fatal("runtime default missing")
		}
	}
	status, err := h.InspectAdminSensitiveSettings(t.Context())
	if err != nil || len(status.Configured) != 1 || status.Configured[0] != "tmdb.api_key" {
		t.Fatal(status, err)
	}
}

func TestInspectAdminPublicURL(t *testing.T) {
	const kept, confirmed = "http://192.168.1.20:8080", "http://silo.local"
	h := &AdminHandler{SettingsRepo: &sharedAdminInspectionStore{fakeServerSettingsStore{values: map[string]string{
		config.ServerPublicURLSettingKey:           kept,
		config.PublicURLPrivateKeptSettingKey:      kept,
		config.PublicURLPrivateConfirmedSettingKey: confirmed,
	}}}}
	for address, want := range map[string]AdminPublicURLStatus{
		kept:                     {Address: kept, Reach: publicurl.ReachPrivate, LinksAvailable: true},
		"/":                      {Reach: publicurl.ReachUnusable},
		"  ":                     {Reach: publicurl.ReachUnset},
		confirmed + "/":          {Address: confirmed, Reach: publicurl.ReachPrivate, Confirmed: true, LinksAvailable: true},
		"http://10.0.0.2":        {Address: "http://10.0.0.2", Reach: publicurl.ReachPrivate},
		"http://localhost":       {Address: "http://localhost", Reach: publicurl.ReachThisMachine},
		"https://silo.test.com/": {Address: "https://silo.test.com", Reach: publicurl.ReachPublic, LinksAvailable: true},
	} {
		if got, err := h.InspectAdminPublicURL(t.Context(), &address); err != nil || got != want {
			t.Errorf("InspectAdminPublicURL(%q) = %+v, %v, want %+v", address, got, err, want)
		}
	}
	saved := AdminPublicURLStatus{Address: kept, Reach: publicurl.ReachPrivate, LinksAvailable: true}
	if got, err := h.InspectAdminPublicURL(t.Context(), nil); err != nil || got != saved {
		t.Errorf("saved address = %+v, %v, want %+v", got, err, saved)
	}
}

// Answering the confirmation either way ends the exception for an upgraded
// server's address, through both write paths. config tests a changed address,
// which needs a database to save.
func TestSavingEndsTheKeptPublicURL(t *testing.T) {
	const kept = "http://192.168.1.20:8080"
	const url, confirmed = config.ServerPublicURLSettingKey, config.PublicURLPrivateConfirmedSettingKey
	for _, tc := range []struct {
		name  string
		saves [][2]string
		links bool
	}{
		{"same address", [][2]string{{url, kept + "/"}}, true},
		{"another setting", [][2]string{{"branding.server_name", "Test"}}, true},
		{"confirmed, then not", [][2]string{{confirmed, kept}, {confirmed, ""}}, false},
	} {
		for _, single := range []bool{true, false} {
			store := &fakeServerSettingsStore{values: map[string]string{url: kept, config.PublicURLPrivateKeptSettingKey: kept}}
			h := &AdminHandler{SettingsRepo: store}
			for _, save := range tc.saves {
				if err := saveAdminSetting(t, h, save[0], save[1], single); err != nil {
					t.Fatalf("%s: %v", tc.name, err)
				}
			}
			if got, err := h.InspectAdminPublicURL(t.Context(), nil); err != nil || got.LinksAvailable != tc.links {
				t.Errorf("%s (single %v): links available %v, %v, want %v", tc.name, single, got.LinksAvailable, err, tc.links)
			}
		}
	}
}
