package requests

import (
	"context"
	"os"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Old credentials may be unreadable after restoring a backup on another
// server. Connection pickers must still work, without loading the keys.
func TestSavedConnectionPickerNeedsNoCredentialsDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	pool, err := pgxpool.New(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	id := uuid.NewString()
	_, err = pool.Exec(t.Context(), `INSERT INTO request_integrations (id,name,capability_id,base_url,api_key_ref,plugin_config)
		VALUES ($1,'Old server','router','https://service.example','enc:v1:???','{"service_kind":"movie","private":"value"}')`, id)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if _, err := pool.Exec(context.Background(), `DELETE FROM request_integrations WHERE id=$1`, id); err != nil {
			t.Error(err)
		}
	}()
	list, err := NewRepository(pool, nil, nil).ListIntegrations(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range list {
		if item.ID == id {
			if item.BaseURL != "" || item.APIKeyRef != "" || len(item.PluginConfig) != 1 || item.PluginConfig["service_kind"] != "movie" {
				t.Fatal("expected only connection picker metadata")
			}
			return
		}
	}
	t.Fatal("saved server missing from the picker")
}
