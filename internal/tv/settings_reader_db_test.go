package tv

import (
	"bytes"
	"context"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/database/dbtest"
	"github.com/Silo-Server/silo-server/internal/secret"
	"github.com/Silo-Server/silo-server/internal/serversettings"
)

// TestTheTVSettingsDecryptNoOtherRowDB: the TV settings are read from the
// encrypted settings store as the server reads them, beside a secret row of
// another setting that cannot be decrypted. They read: no other row is read
// or decrypted.
func TestTheTVSettingsDecryptNoOtherRowDB(t *testing.T) {
	// It writes tv.live_enabled, which every server of the database reads:
	// in a database of its own, it turns live channels on or off for no
	// other test.
	pool, err := pgxpool.New(t.Context(), dbtest.Own(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	cipher, err := secret.New(bytes.Repeat([]byte{7}, secret.MinMasterKeyLen))
	if err != nil {
		t.Fatal(err)
	}
	raw := serversettings.NewServerSettingsRepo(pool)
	const unreadable = "tvtest.unreadable_secret"
	if err := raw.Set(t.Context(), unreadable, "enc:v1:not-a-sealed-value"); err != nil {
		t.Fatal(err)
	}
	if err := raw.Set(t.Context(), SettingLiveEnabled, "true"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM server_settings WHERE key = ANY ($1)`, []string{unreadable, SettingLiveEnabled})
	})
	settings, err := NewSettingsReader(serversettings.NewEncryptedSettingsRepo(raw, cipher)).Settings(t.Context())
	if err != nil {
		t.Fatalf("the TV settings beside an unreadable secret of another setting: %v", err)
	}
	if !settings.LiveEnabled {
		t.Errorf("%+v", settings)
	}
}
