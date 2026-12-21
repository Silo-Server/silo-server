package requests

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"sync"
	"sync/atomic"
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
	if _, err = pool.Exec(t.Context(), `CREATE TABLE users(id integer PRIMARY KEY); INSERT INTO users VALUES(1),(2); CREATE TABLE media_request_targets (LIKE public.media_request_targets INCLUDING ALL)`); err != nil {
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

func raceEditorWrites(t *testing.T, write func() error, wantSuccess int) {
	t.Helper()
	var wg sync.WaitGroup
	start := make(chan struct{})
	var won atomic.Int32
	for range 12 {
		wg.Go(func() {
			<-start
			err := write()
			if err == nil {
				won.Add(1)
			} else if !errors.Is(err, ErrStaleRevision) {
				t.Errorf("write: %v", err)
			}
		})
	}
	close(start)
	wg.Wait()
	if int(won.Load()) != wantSuccess {
		t.Fatalf("successful writes %d, want %d", won.Load(), wantSuccess)
	}
}

func TestImportedRouterSettingsDatabase(t *testing.T) {
	repo := editorTestRepository(t)
	ctx := t.Context()
	// The original migration copied service options verbatim. Schema
	// editors only round-trip fields declared by the current plugin.
	for _, tc := range []struct {
		id, plugin, capability, kind, alias string
		value                               any
	}{
		{"movies", "silo.requests.arr", "arr", "radarr", "search_for_movie", false},
		{"series", "silo.requests.arr", "arr", "sonarr", "search_for_missing_episodes", "false"},
		{"other", "example.router", "arr", "radarr", "search_for_movie", false},
		{"other-capability", "silo.requests.arr", "other", "sonarr", "search_for_missing_episodes", false},
	} {
		config := map[string]any{"service_kind": tc.kind, "is_default_4k": true, "is_4k": false, "search_on_add": true, tc.alias: tc.value, "monitored": false}
		_, err := repo.pool.Exec(ctx, `INSERT INTO request_integrations(id, name, plugin_id, capability_id, plugin_config)
			VALUES ($1, $1, $2, $3, $4)`, tc.id, tc.plugin, tc.capability, config)
		if err != nil {
			t.Fatal(err)
		}
		in, err := repo.GetIntegration(ctx, tc.id)
		if err != nil {
			t.Fatal(err)
		}
		got := in.PluginConfig
		if tc.plugin != "silo.requests.arr" || tc.capability != "arr" {
			if !maps.Equal(got, config) {
				t.Errorf("changed a different router's settings: %v", got)
			}
			continue
		}
		if got["is_4k"] != true || got["search_on_add"] != false || got["monitored"] != false || got[tc.alias] != nil {
			t.Errorf("%s editor lost imported settings: %v", tc.kind, got)
		}
		route := RouteDecision{Overrides: map[string]any{"search_on_add": true}}
		if cfg := routedConfig(*in, route, Quality2160p); cfg["search_on_add"] != true || cfg[tc.alias] != nil {
			t.Errorf("%s legacy setting shadowed a route override: %v", tc.kind, cfg)
		}
	}
}

func TestEditorIntegrationsDatabase(t *testing.T) {
	repo := editorTestRepository(t)
	ctx := t.Context()
	in := Integration{ID: "editor", Name: "Editor", Enabled: true, BaseURL: "https://example.invalid", APIKeyRef: "secret-key", CapabilityID: "arr", InstallationID: new(1), PluginConfig: map[string]any{"is_default": true}}
	// The planning flag can change between the plugin probe and the write.
	restricted := in
	restricted.ProfilePolicies = map[string]ProfilePolicy{"movie:standard": {Allowed: []string{"7"}, Default: "7", Source: "source"}}
	if _, err := repo.SaveIntegrationWithDefaults(ctx, restricted, true); err == nil {
		t.Fatal("created a restriction without planning")
	}
	row, err := repo.SaveIntegrationWithDefaults(ctx, in, true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repo.UpdateIntegrationConditional(ctx, restricted, row.Revision); err == nil {
		t.Fatal("saved a restriction after planning paused")
	}
	sibling := in
	sibling.ID = "sibling"
	other, err := repo.SaveIntegrationWithDefaults(ctx, sibling, true)
	if err != nil {
		t.Fatal(err)
	}
	raceEditorWrites(t, func() error {
		edit := *row
		edit.APIKeyRef = "   "
		_, err := repo.UpdateIntegrationConditional(ctx, edit, row.Revision)
		return err
	}, 1)
	current, err := repo.GetIntegration(ctx, in.ID)
	if err != nil || current.APIKeyRef != in.APIKeyRef {
		t.Fatalf("preserved key: %+v %v", current, err)
	}
	unchanged, err := repo.GetIntegration(ctx, other.ID)
	if err != nil || unchanged.Revision != other.Revision || unchanged.PluginConfig["is_default"] != true {
		t.Fatalf("sibling default changed: %+v %v", unchanged, err)
	}
	var stored string
	if err = repo.pool.QueryRow(ctx, `SELECT api_key_ref FROM request_integrations WHERE id=$1`, in.ID).Scan(&stored); err != nil || stored == in.APIKeyRef {
		t.Fatalf("key not encrypted: %v", err)
	}
	// Startup backfill uses this table and column binding independently.
	plaintext, err := repo.cipher.Decrypt(stored, secret.RowAAD("request_integrations", "api_key_ref", in.ID))
	if err != nil || plaintext != in.APIKeyRef {
		t.Fatalf("stored key under backfill AAD = %q, %v", plaintext, err)
	}
	if _, err := repo.cipher.Decrypt(stored, apiKeyAAD(other.ID)); err == nil {
		t.Fatal("stored key decrypted with another row's AAD")
	}
	router := &fakeRouterProvider{}
	service := NewService(repo, nil, nil)
	service.SetRouterProvider(router)
	v := Viewer{IsAdmin: true}
	if _, err = service.UpdateIntegrationConditional(ctx, v, in, row.Revision); !errors.Is(err, ErrStaleRevision) || router.validateCalls != 0 {
		t.Fatalf("stale validation: %v calls=%d", err, router.validateCalls)
	}
	edit := *current
	edit.APIKeyRef = ""
	saved, err := service.UpdateIntegrationConditional(ctx, v, edit, current.Revision)
	if err != nil || router.validateCalls != 1 || saved.APIKeyRef != in.APIKeyRef {
		t.Fatalf("validated blank-key edit: %v calls=%d", err, router.validateCalls)
	}
	if _, err = repo.pool.Exec(ctx, `UPDATE request_integrations SET last_check_status='ok' WHERE id=$1`, in.ID); err != nil {
		t.Fatal(err)
	}
	if err = repo.DeleteIntegrationConditional(ctx, in.ID, saved.Revision); !errors.Is(err, ErrStaleRevision) {
		t.Fatalf("check invalidates delete: %v", err)
	}
	current, err = repo.GetIntegration(ctx, in.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = repo.pool.Exec(ctx, `INSERT INTO media_request_targets (integration_id, status, request_id, quality) VALUES($1,'queued','editor-request','1080p')`, in.ID); err != nil {
		t.Fatal(err)
	}
	if err = repo.DeleteIntegrationConditional(ctx, in.ID, current.Revision); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("live target protection: %v", err)
	}
	if _, err = repo.pool.Exec(ctx, `UPDATE media_request_targets SET status='downloading'`); err != nil {
		t.Fatal(err)
	}
	if err = repo.DeleteIntegrationConditional(ctx, in.ID, current.Revision); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("downloading target protection: %v", err)
	}
	if _, err = repo.pool.Exec(ctx, `DELETE FROM media_request_targets`); err != nil {
		t.Fatal(err)
	}
	if err = repo.DeleteIntegrationConditional(ctx, in.ID, current.Revision); err != nil {
		t.Fatal(err)
	}
	recreated, err := repo.CreateIntegration(ctx, in)
	if err != nil || recreated.Revision <= current.Revision {
		t.Fatalf("recreated generation: %+v %v", recreated, err)
	}
	if _, err = repo.UpdateIntegrationConditional(ctx, in, current.Revision); !errors.Is(err, ErrStaleRevision) {
		t.Fatalf("recreate stale update: %v", err)
	}
	raceEditorWrites(t, func() error { _, err := repo.UpdateIntegrationConditional(ctx, in, -1); return err }, 12)
	if err = repo.DeleteIntegrationConditional(ctx, in.ID, -1); err != nil {
		t.Fatal(err)
	}
	if err = repo.DeleteIntegrationConditional(ctx, in.ID, -1); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing wildcard: %v", err)
	}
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
		return errors.As(err, &ve) && ve.FieldErrors[fieldKeyRef] == integrationKeyReentry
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
