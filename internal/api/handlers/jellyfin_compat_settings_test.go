package handlers

import (
	"errors"
	"maps"
	"net/http"
	"testing"
)

func TestJellyfinCompatPatchWithUnusableAddressStoresNothing(t *testing.T) {
	stored := map[string]string{"jellyfin_compat.public_url": "http://192.168.1.20:8096", "jellyfin_compat.server_name": "Before"}
	for _, address := range []string{"http://0.0.0.0:8096", "https://media.example.org:80960"} {
		store := newSerializedSettingsStore(maps.Clone(stored))
		h := &AdminHandler{SettingsRepo: store}
		name := "After"
		_, err := h.UpdateAdminJellyfinCompatSettings(t.Context(), AdminJellyfinCompatSettingsPatch{PublicURL: &address, ServerName: &name},
			func(AdminSettingsSnapshot) error { return nil })
		refusal, ok := errors.AsType[*APIError](err)
		if !ok || refusal.Status != http.StatusBadRequest || refusal.Field != "public_url" {
			t.Errorf("%s: error = %v, want a 400 naming public_url", address, err)
		}
		if !maps.Equal(store.values, stored) {
			t.Errorf("%s: stored %v, want no change", address, store.values)
		}
	}
}
