package handlers

import (
	"context"
	"net/http"
	"testing"

	"github.com/jackc/pgx/v5"
)

type fakeServerSettingsStore struct {
	values       map[string]string
	setCalls     int
	setManyCalls int
	atomicCalls  int
}

func (f *fakeServerSettingsStore) Get(_ context.Context, key string) (string, error) {
	return f.values[key], nil
}

func (f *fakeServerSettingsStore) Set(_ context.Context, key, value string) error {
	f.setCalls++
	if f.values == nil {
		f.values = map[string]string{}
	}
	f.values[key] = value
	return nil
}

func (f *fakeServerSettingsStore) SetMany(_ context.Context, values map[string]string) error {
	f.setManyCalls++
	if f.values == nil {
		f.values = map[string]string{}
	}
	for key, value := range values {
		f.values[key] = value
	}
	return nil
}

func (f *fakeServerSettingsStore) UpdateAtomic(
	ctx context.Context,
	update func(current map[string]string) (map[string]string, error),
) error {
	f.atomicCalls++
	current, err := f.GetAll(ctx)
	if err != nil {
		return err
	}
	writes, err := update(current)
	if err != nil || len(writes) == 0 {
		return err
	}
	return f.SetMany(ctx, writes)
}

func (f *fakeServerSettingsStore) GetAll(context.Context) (map[string]string, error) {
	cloned := make(map[string]string, len(f.values))
	for key, value := range f.values {
		cloned[key] = value
	}
	return cloned, nil
}

func TestAdminGetEffectiveSettingsReturnsRuntimeDefaultsAndRedactsSecrets(t *testing.T) {
	handler := &AdminHandler{
		SettingsRepo: &fakeServerSettingsStore{values: map[string]string{
			"server.log_level":         "debug",
			"tmdb.api_key":             "never-return-this",
			"clientip.trusted_proxies": "10.0.0.0/8",
		}},
		BootstrapSensitiveConfigured: map[string]bool{
			"clientip.trusted_proxies": true,
			"redis.url":                true,
		},
		BootstrapSensitiveValues: map[string]string{
			"clientip.trusted_proxies": "192.0.2.0/24, 2001:db8::/32",
			"redis.url":                "redis://private.example.invalid:6379",
		},
	}

	values := effectiveSettingsOf(t, handler)

	if values["server.log_level"] != "debug" {
		t.Fatalf("server.log_level = %q, want debug", values["server.log_level"])
	}
	if values["database.max_connections"] != "20" || values["playback.transcode_enabled"] != "true" {
		t.Fatalf("runtime defaults missing: max_connections=%q transcode_enabled=%q", values["database.max_connections"], values["playback.transcode_enabled"])
	}
	if _, leaked := values["tmdb.api_key"]; leaked {
		t.Fatal("effective settings leaked tmdb.api_key")
	}
	if got := values["clientip.trusted_proxies"]; got != "192.0.2.0/24, 2001:db8::/32" {
		t.Fatalf("clientip.trusted_proxies = %q, want active environment value", got)
	}
}

// A sensitive setting is never read back, and a write of one answers without
// the value.
func TestAdminSettingsSensitiveValuesStayOutOfResponses(t *testing.T) {
	const key = "watchsync.simkl.client_secret"
	handler := &AdminHandler{SettingsRepo: &fakeServerSettingsStore{values: map[string]string{key: "stored-watch-provider-secret"}}}
	_, err := handler.ReadAdminSetting(t.Context(), key)
	requireAdminError(t, err, http.StatusNotFound, "")

	const submittedSecret = "submitted-watch-provider-secret"
	settings := &fakeServerSettingsStore{values: map[string]string{"watchsync.simkl.client_id": "configured-client-id"}}
	response, err := (&AdminHandler{SettingsRepo: settings}).UpdateAdminSetting(t.Context(), key, submittedSecret, nil)
	if err != nil {
		t.Fatal(err)
	}
	if settings.values[key] != submittedSecret {
		t.Fatalf("stored value = %q, want submitted secret", settings.values[key])
	}
	if response.Key != key || response.Value != "" {
		t.Fatalf("response = %+v, want key with empty value", response)
	}
	batch, err := (&AdminHandler{SettingsRepo: settings}).UpdateAdminSettings(t.Context(), map[string]string{key: submittedSecret + "-2"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, leaked := batch.Values[key]; leaked {
		t.Fatalf("batch response = %#v, want the secret left out", batch.Values)
	}
}

func TestAdminSettingsPostgresPoolChanges(t *testing.T) {
	const key = "database.max_connections"
	store := &fakeServerSettingsStore{values: map[string]string{key: "10000"}}
	h := &AdminHandler{SettingsRepo: store}
	ctx := t.Context()
	if _, err := h.UpdateAdminSettings(ctx, map[string]string{key: "10000", "branding.server_name": "Test"}, nil); err != nil {
		t.Fatalf("saving alongside the legacy limit: %v", err)
	}
	if _, err := h.UpdateAdminSettings(ctx, map[string]string{key: "7", "branding.server_name": "Rejected"}, nil); err == nil {
		t.Error("batch accepted a pool below the minimum")
	}
	if _, err := h.UpdateAdminSetting(ctx, key, "181", nil); err == nil {
		t.Error("single write accepted a pool above the maximum")
	}
	if store.values[key] != "10000" || store.values["branding.server_name"] != "Test" {
		t.Fatal("rejected changes modified stored settings")
	}
	for _, limit := range []string{"8", "180"} {
		if _, err := h.UpdateAdminSetting(ctx, key, limit, nil); err != nil {
			t.Fatalf("saving %s: %v", limit, err)
		}
	}
}

// restoreSettingsStore runs a restore's write in the caller's transaction.
type restoreSettingsStore struct{ *fakeServerSettingsStore }

func (s restoreSettingsStore) UpdateAtomicWithTx(ctx context.Context, tx pgx.Tx, update func(map[string]string, pgx.Tx) (map[string]string, error)) error {
	return s.UpdateAtomic(ctx, func(current map[string]string) (map[string]string, error) { return update(current, tx) })
}

// A backup made before the range narrowed must still restore.
func TestRestoreKeepsPostgresPoolOutsideNewRange(t *testing.T) {
	const key = "database.max_connections"
	store := &fakeServerSettingsStore{values: map[string]string{key: "20"}}
	h := &AdminHandler{SettingsRepo: restoreSettingsStore{store}}
	if _, _, err := h.ApplyAdminSettingsInTx(t.Context(), struct{ pgx.Tx }{}, map[string]string{key: "500"}, nil); err != nil {
		t.Fatalf("restoring a pool of 500: %v", err)
	}
	if store.values[key] != "500" {
		t.Fatalf("pool = %q, want the restored 500", store.values[key])
	}
}
