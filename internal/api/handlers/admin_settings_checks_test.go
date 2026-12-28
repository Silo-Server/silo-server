package handlers

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/s3client"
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

// Both settings writes refuse a new link lifetime that is too short, and still
// save around one stored before the minimum existed.
func TestSettingsWritesRefuseAShortLinkLifetime(t *testing.T) {
	const key = "s3.public_token_ttl"
	store := &fakeServerSettingsStore{values: map[string]string{key: "60"}}
	h := &AdminHandler{SettingsRepo: store}
	if _, err := h.UpdateAdminSettings(t.Context(), map[string]string{key: "60", "s3.public_region": "eu-west-1"}, nil); err != nil {
		t.Fatalf("save around a stored short lifetime: %v", err)
	}
	if _, err := h.UpdateAdminSettings(t.Context(), map[string]string{key: "30"}, nil); err == nil {
		t.Error("batch write accepted 30 seconds")
	}
	if _, err := h.UpdateAdminSetting(t.Context(), key, "30", nil); err == nil {
		t.Error("single write accepted 30 seconds")
	}
	if got := store.values[key]; got != "60" {
		t.Errorf("stored lifetime = %q", got)
	}
}

// A new s3.operational_* value would refill a cleared storage field, so both
// settings writes refuse it. A stored one can still be sent back or cleared.
func TestSettingsWritesRefuseNewLegacyStorageValues(t *testing.T) {
	const key = "s3.operational_region"
	store := &fakeServerSettingsStore{values: map[string]string{key: "old"}}
	h := &AdminHandler{SettingsRepo: store}
	batch := func(v string) error {
		_, err := h.UpdateAdminSettings(t.Context(), map[string]string{key: v}, nil)
		return err
	}
	single := func(v string) error {
		_, err := h.UpdateAdminSetting(t.Context(), key, v, nil)
		return err
	}
	for name, write := range map[string]func(string) error{"batch": batch, "single": single} {
		store.values[key] = "old"
		if err := write("new"); err == nil || !strings.Contains(err.Error(), "s3.public_region") {
			t.Errorf("%s: new value: error = %v, want a refusal naming s3.public_region", name, err)
		}
		for _, value := range []string{"old", ""} {
			if err := write(value); err != nil {
				t.Errorf("%s: write %q: %v", name, value, err)
			}
		}
	}
}

// deadClientAddress is a store that works while its client address doesn't.
type deadClientAddress struct{ objects map[string][]byte }

func (c deadClientAddress) HeadBucket(context.Context, string) error { return nil }

func (c deadClientAddress) PutObject(_ context.Context, _, key string, data []byte) error {
	c.objects[key] = data
	return nil
}

func (c deadClientAddress) GetObject(_ context.Context, _, key string) ([]byte, error) {
	return c.objects[key], nil
}

func (c deadClientAddress) DeleteObject(_ context.Context, _, key string) error {
	delete(c.objects, key)
	return nil
}

func (c deadClientAddress) CheckSignedEndpoint(context.Context, string, string, []byte) error {
	return errors.New("request failed")
}

// Check connection must not pass while the links apps get are dead, and must
// not leave its test object behind.
func TestS3PublicCheckFailsOnADeadClientAddress(t *testing.T) {
	objects := map[string][]byte{}
	previous := newAdminS3SettingsCheckClient
	newAdminS3SettingsCheckClient = func(s3client.BucketConfig) s3SettingsCheckClient {
		return deadClientAddress{objects: objects}
	}
	t.Cleanup(func() { newAdminS3SettingsCheckClient = previous })
	cfg := &config.Config{}
	cfg.S3.Public.Endpoint, cfg.S3.Public.Bucket = "http://minio:9000", "artwork"
	cfg.S3.Public.AccessKey, cfg.S3.Public.SecretKey = "k", "s"
	got := checkS3PublicConnection(t.Context(), cfg)
	if got.Success || got.messageKey != checkMessageS3ClientAddressFailed.key {
		t.Errorf("check = %+v, want the client address failure", got)
	}
	if len(objects) != 0 {
		t.Errorf("left test objects behind: %v", objects)
	}
}
