package main

import (
	"context"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	sdkcapability "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/capability"
	"github.com/Silo-Server/silo-server/internal/markers"
	"github.com/Silo-Server/silo-server/internal/plugins"
)

// Saving markers.share_by_default=false stops sharing on every installed
// provider whose manifest shares by default, disabled and currently fetch-only
// ones included, using only the save's own connection:
// database.max_connections may be 1.
func TestStopDefaultMarkerSharingInTxDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatalf("parse dsn: %v", err)
	}
	cfg.MaxConns = 1
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("connect test database: %v", err)
	}
	t.Cleanup(pool.Close)

	installations := plugins.NewInstallationStore(pool)
	configs := markers.NewProviderConfigStore(pool)
	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	install := func(name string, enabled bool, metadata map[string]any) string {
		t.Helper()
		installation, err := installations.Create(ctx, plugins.CreateInstallationInput{
			PluginID: "test.markers." + name + "." + suffix, Version: "1.0.0", InstallPath: t.TempDir(), Enabled: enabled,
			Capabilities: []plugins.Capability{{Type: sdkcapability.MarkerProvider, ID: "markers", Metadata: metadata}},
			Archive:      plugins.ArchiveInput{ManifestJSON: []byte("{}"), Checksum: "test", Bytes: []byte("archive")},
		})
		if err != nil {
			t.Fatalf("install %s: %v", name, err)
		}
		t.Cleanup(func() { _ = installations.Delete(context.Background(), installation.ID) })
		provider := markers.PluginProviderID(installation.ID, "markers")
		t.Cleanup(func() {
			_, _ = pool.Exec(context.Background(), `DELETE FROM marker_provider_config WHERE provider = $1`, provider)
		})
		if err := configs.Ensure(ctx, markers.ProviderConfig{
			Provider: provider, FetchEnabled: true, ContributeEnabled: true, ContributeAutoLocal: true, ContributeMinConfidence: 0.9,
		}); err != nil {
			t.Fatalf("seed %s config: %v", name, err)
		}
		return provider
	}
	sharingDisabled := install("sharing", false, map[string]any{"metadata": map[string]any{"default_contribute_enabled": true}})
	optedIn := install("opted-in", true, nil)
	fetchOnly := install("fetch-only", true, map[string]any{"metadata": map[string]any{"default_contribute_enabled": true, "supports_contribution": false}})

	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	if err := stopDefaultMarkerSharingInTx(ctx, tx); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatalf("stopDefaultMarkerSharingInTx: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit: %v", err)
	}
	if err := configs.Reload(ctx); err != nil {
		t.Fatalf("reload: %v", err)
	}
	for provider, wantSharing := range map[string]bool{sharingDisabled: false, optedIn: true, fetchOnly: false} {
		if got, _ := configs.Get(provider); got.ContributeEnabled != wantSharing || got.ContributeAutoLocal != wantSharing {
			t.Errorf("%s = %+v, want sharing %v", provider, got, wantSharing)
		}
	}
}
