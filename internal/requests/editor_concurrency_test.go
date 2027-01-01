package requests

import (
	"context"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/secret"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func editorTestRepository(t *testing.T) *Repository {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	admin, err := pgxpool.New(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(admin.Close)
	schema := fmt.Sprintf("request_editor_%d", time.Now().UnixNano())
	quoted := pgx.Identifier{schema}.Sanitize()
	if _, err = admin.Exec(t.Context(), `CREATE SCHEMA `+quoted); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = admin.Exec(context.Background(), `DROP SCHEMA `+quoted+` CASCADE`) })
	config, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	config.ConnConfig.RuntimeParams["search_path"] = schema + ",public"
	pool, err := pgxpool.NewWithConfig(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	for _, table := range []string{"request_settings", "request_user_limits", "request_integrations", "request_routing", "request_discover_layout"} {
		var count int
		if err = admin.QueryRow(t.Context(), `SELECT count(*) FROM pg_trigger WHERE tgrelid=$1::regclass AND tgname=$2`, "public."+table, table+"_revision").Scan(&count); err != nil || count != 1 {
			t.Fatalf("production revision trigger %s: %d %v", table, count, err)
		}
		if _, err = pool.Exec(t.Context(), `CREATE TABLE `+table+` (LIKE public.`+table+` INCLUDING ALL); CREATE TRIGGER editor_revision BEFORE INSERT OR UPDATE ON `+table+` FOR EACH ROW EXECUTE FUNCTION public.advance_request_editor_revision()`); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = pool.Exec(t.Context(), `CREATE TABLE users(id integer PRIMARY KEY); INSERT INTO users VALUES(1),(2); CREATE TABLE media_request_targets(integration_id text,status text,request_id text)`); err != nil {
		t.Fatal(err)
	}
	// The servers name installations 1 and 2; keep them in this schema so a
	// delete sees them installed whatever the shared database holds.
	if _, err = pool.Exec(t.Context(), `
		CREATE TABLE plugin_installations (LIKE public.plugin_installations INCLUDING ALL);
		CREATE TABLE plugin_capabilities (LIKE public.plugin_capabilities INCLUDING ALL);
		INSERT INTO plugin_installations (id, plugin_id, version, install_path) VALUES
			(1, 'silo.requests.arr', '1.0.0', '/plugins/arr'), (2, 'example.requests.local', '1.0.0', '/plugins/local');
		INSERT INTO plugin_capabilities (plugin_installation_id, capability_type, capability_id) VALUES
			(1, 'request_router.v1', 'arr'), (2, 'request_router.v1', 'local')`); err != nil {
		t.Fatal(err)
	}
	cipher, err := secret.New([]byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	return NewRepository(pool, cipher)
}

// A blank key keeps the saved key only for the address it was saved for. The
// write checks this under the row lock, on both save paths, so a key saved
// after validation, or an address changed since, never ends up paired with
// another address.
func TestIntegrationKeyStaysWithItsAddressDatabase(t *testing.T) {
	repo := editorTestRepository(t)
	ctx := t.Context()
	keyed := Integration{ID: "keyed", Name: "Keyed", Enabled: true, BaseURL: "http://radarr.invalid:7878/", APIKeyRef: "secret-key", CapabilityID: "arr", InstallationID: new(1)}
	if _, err := repo.SaveIntegrationWithDefaults(ctx, keyed, true); err != nil {
		t.Fatal(err)
	}
	keyless := Integration{ID: "keyless", Name: "Keyless", Enabled: true, CapabilityID: "local", InstallationID: new(2)}
	if _, err := repo.SaveIntegrationWithDefaults(ctx, keyless, true); err != nil {
		t.Fatal(err)
	}
	refused := func(err error) bool {
		var ve *ValidationError
		return errors.As(err, &ve) && ve.FieldErrors[integrationKeyField] == integrationKeyReentry
	}

	// The same address, written another way, keeps the key.
	same := keyed
	same.APIKeyRef, same.BaseURL = "", "radarr.invalid:7878"
	if _, err := repo.SaveIntegrationWithDefaults(ctx, same, false); err != nil {
		t.Fatalf("same address: %v", err)
	}
	// Another address without the key is refused, and the row is unchanged.
	moved := keyed
	moved.APIKeyRef, moved.BaseURL = "", "http://elsewhere.invalid"
	if _, err := repo.SaveIntegrationWithDefaults(ctx, moved, false); !refused(err) {
		t.Fatalf("new address without the key: %v, want the re-enter error", err)
	}
	current, err := repo.GetIntegration(ctx, keyed.ID)
	if err != nil || current.BaseURL != same.BaseURL || current.APIKeyRef != keyed.APIKeyRef {
		t.Fatalf("after the refused save: %+v %v", current, err)
	}
	edit := *current
	edit.APIKeyRef, edit.BaseURL = "", "http://elsewhere.invalid"
	if _, err = repo.UpdateIntegrationConditional(ctx, edit, current.Revision); !refused(err) {
		t.Fatalf("conditional save of a new address without the key: %v, want the re-enter error", err)
	}
	// Clearing the address is a change of address too.
	cleared := *current
	cleared.APIKeyRef, cleared.BaseURL = "", ""
	if _, err = repo.SaveIntegrationWithDefaults(ctx, cleared, false); !refused(err) {
		t.Fatalf("cleared address without the key: %v, want the re-enter error", err)
	}
	// With the key typed again, the address can change.
	moved.APIKeyRef = keyed.APIKeyRef
	if _, err = repo.SaveIntegrationWithDefaults(ctx, moved, false); err != nil {
		t.Fatalf("new address with the key: %v", err)
	}
	// A server saved without a key has none to keep, so its address can change.
	keyless.BaseURL = "http://local.invalid"
	if _, err = repo.SaveIntegrationWithDefaults(ctx, keyless, false); err != nil {
		t.Fatalf("keyless server's new address: %v", err)
	}
}
