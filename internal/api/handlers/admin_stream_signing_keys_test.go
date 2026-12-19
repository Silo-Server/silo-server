package handlers

import (
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/serversettings"
)

// The stream signing keys hold private keys the server generates itself. An
// administrator can neither read them, in any settings view, nor write them:
// one who could set them could mint stream tokens for any proxy.
func TestSigningKeyEncryptedHiddenAndMachineManaged(t *testing.T) {
	const key = auth.StreamSigningKeysSettingKey
	if key != "auth.stream_signing_keys" {
		t.Fatalf("the setting is named %q: a stored value is bound to its name and can never be renamed", key)
	}
	if !serversettings.SensitiveSettingKeys[key] {
		t.Fatal("the setting is not encrypted at rest")
	}
	stored := auth.NewStreamSigningKeysFromSeed([]byte(strings.Repeat("k", 32)))
	if stored == "" {
		t.Fatal("no key set")
	}
	store := &fakeServerSettingsStore{values: map[string]string{key: stored, "server.log_level": "debug"}}
	h := &AdminHandler{SettingsRepo: store}
	ctx := t.Context()

	for _, effective := range []bool{false, true} {
		values, err := h.InspectAdminSettings(ctx, effective)
		if err != nil {
			t.Fatal(err)
		}
		if _, shown := values[key]; shown || values["server.log_level"] != "debug" {
			t.Fatalf("settings inspection (effective=%v) shows the signing keys, or lost the other settings", effective)
		}
	}
	snapshot, err := h.InspectAdminSettingsSnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	validatorStored, validatorEffective := snapshot.ValidatorValues()
	for name, view := range map[string]map[string]string{
		"visible stored": snapshot.VisibleStored, "visible effective": snapshot.VisibleEffective,
		"validator stored": validatorStored, "validator effective": validatorEffective,
	} {
		if _, shown := view[key]; shown {
			t.Errorf("the %s settings carry the signing keys", name)
		}
	}
	status, err := h.InspectAdminSensitiveSettings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, configured := range status.Configured {
		if configured == key {
			t.Error("the sensitive settings status names the signing keys")
		}
	}
	if _, err := h.ReadAdminSetting(ctx, key); err == nil {
		t.Error("the signing keys can be read by name")
	} else if apiErr, ok := errors.AsType[*APIError](err); !ok || apiErr.Status != http.StatusNotFound {
		t.Errorf("reading the signing keys by name = %v, want 404", err)
	}

	replacement := auth.NewStreamSigningKeysFromSeed([]byte(strings.Repeat("x", 32)))
	for _, value := range []string{replacement, ""} {
		_, singleErr := h.UpdateAdminSetting(ctx, key, value, nil)
		_, batchErr := h.UpdateAdminSettings(ctx, map[string]string{key: value, "server.log_level": "info"}, nil)
		for _, err := range []error{singleErr, batchErr} {
			apiErr, ok := errors.AsType[*APIError](err)
			if !ok || apiErr.Status != http.StatusBadRequest || !strings.Contains(apiErr.Message, "managed internally") {
				t.Fatalf("writing the signing keys through admin settings: %v", err)
			}
		}
	}
	if store.setCalls != 0 || store.setManyCalls != 0 || store.values[key] != stored || store.values["server.log_level"] != "debug" {
		t.Fatal("admin settings changed the signing keys, or part of a refused batch")
	}
}
