package backup

import (
	"bytes"
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/backup/backuptest"
	"github.com/Silo-Server/silo-server/internal/blobstore"
	"github.com/Silo-Server/silo-server/internal/database"
	"github.com/Silo-Server/silo-server/internal/plugins"
	"github.com/Silo-Server/silo-server/internal/secret"
	"github.com/Silo-Server/silo-server/internal/serveridentity"
	"github.com/Silo-Server/silo-server/migrations"
)

const (
	pluginProvisionID         = 10001
	pluginProvisionDeployment = "provision-restore-test"
	pluginProvisionBackupHold = "backup-hold"
	pluginProvisionLiveHold   = "live-hold"
)

// A full restore puts plugin provisioning on hold under a new ID, whatever hold
// the backup or the live server had, so the server's declaration can't turn
// external sign-in or account creation back on before an admin reviews it. A
// backup of this deployment keeps the live ownership, with automatic account
// creation off; one made under another key keeps no ownership or bindings.
func TestRestorePluginProvisioningDB(t *testing.T) {
	tools := testTools(t)
	master := []byte("provision-restore-test-key-0123456789abcdef")
	versions, err := database.MigrationVersions(migrations.FS, "sql")
	if err != nil {
		t.Fatal(err)
	}
	validateUnder := func(t *testing.T, key []byte) ValidateOptions {
		t.Helper()
		keyCheck, err := secret.KeyCheckValue(key)
		if err != nil {
			t.Fatal(err)
		}
		return ValidateOptions{KeyCheck: keyCheck, ManifestKey: manifestKeyOf(t, key), BinaryMigrations: versions}
	}
	// Each restore renames the live database after its time, so the two differ.
	restoreTime := time.Now()
	for i, scenario := range []struct {
		name    string
		lostKey bool
	}{
		{name: "same deployment"},
		{name: "lost key", lostKey: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			ctx := t.Context()
			source, sourceURL := backuptest.Database(t)
			seedPluginProvisionRestore(t, source, "1.0.0")
			dbExec(t, source, `INSERT INTO server_settings (key, value) VALUES ($1, $2)`, plugins.ProvisionRestoreHoldKey, pluginProvisionBackupHold)
			dbExec(t, source, `UPDATE access_groups SET max_streams = 0 WHERE is_default`)
			validate := validateUnder(t, master)
			src := backupPluginProvisionRestore(t, source, sourceURL, tools, validate)

			destination, dstURL := backuptest.Database(t)
			seedPluginProvisionRestore(t, destination, "2.0.0")
			dbExec(t, destination, `UPDATE access_groups SET max_streams = 1 WHERE is_default`)
			if scenario.lostKey {
				dbExec(t, destination, `INSERT INTO server_settings (key, value) VALUES ($1, $2)`, plugins.ProvisionRestoreHoldKey, pluginProvisionLiveHold)
				validate = validateUnder(t, []byte("unrelated-provision-key-0123456789abcdef"))
				validate.AcceptLostCredentials, validate.AcceptSuperuser = true, true
			}
			destination.Close()
			var out bytes.Buffer
			swapPluginProvisionRestore(t, src, dstURL, tools, SwapOptions{
				LiveURL: dstURL, DatabaseOnly: true, Validate: validate, WorkDir: t.TempDir(), JournalKey: manifestKeyOf(t, master), Out: &out,
				Now: func() time.Time { return restoreTime.Add(time.Duration(i) * time.Second) },
			})

			restored, err := pgxpool.New(ctx, dstURL)
			if err != nil {
				t.Fatal(err)
			}
			defer restored.Close()
			hold, err := plugins.ProvisionRestoreHold(ctx, restored)
			if err != nil || hold == "" || hold == pluginProvisionBackupHold || hold == pluginProvisionLiveHold || !bytes.Contains(out.Bytes(), []byte(hold)) {
				t.Fatalf("restored hold = %q (%v), want a fresh ID in the restore report:\n%s", hold, err, out.String())
			}
			var owners, bindings, provisioning int
			if err := restored.QueryRow(ctx, `SELECT
				(SELECT count(*) FROM plugin_provision_ownership WHERE version_pin = '2.0.0'),
				(SELECT count(*) FROM plugin_auth_bindings),
				(SELECT count(*) FROM plugin_auth_bindings WHERE auto_provision)`).Scan(&owners, &bindings, &provisioning); err != nil {
				t.Fatal(err)
			}
			want := 1
			if scenario.lostKey {
				want = 0
			}
			if owners != want || bindings != want || provisioning != 0 {
				t.Fatalf("restored %d ownership rows and %d bindings, %d creating accounts; want %d, %d and 0", owners, bindings, provisioning, want, want)
			}
		})
	}
}

// seedPluginProvisionRestore gives a deployment one provisioned sign-in plugin,
// pinned to version pin, that creates accounts.
func seedPluginProvisionRestore(t *testing.T, pool *pgxpool.Pool, pin string) {
	t.Helper()
	dbExec(t, pool, `INSERT INTO plugin_installations (id, plugin_id, version, install_path, enabled)
		VALUES ($1, 'silo.auth.oidc', $2, '/plugins/oidc', true)`, pluginProvisionID, pin)
	dbExec(t, pool, `INSERT INTO plugin_provision_ownership (plugin_installation_id, version_pin) VALUES ($1, $2)`, pluginProvisionID, pin)
	dbExec(t, pool, `INSERT INTO plugin_auth_bindings (id, plugin_installation_id, capability_id, auto_provision, callback_mode)
		VALUES (10001, $1, 'oidc', true, 'stable')`, pluginProvisionID)
	dbExec(t, pool, `INSERT INTO server_settings (key, value) VALUES ($1, $2)`, serveridentity.Key, pluginProvisionDeployment)
}

func backupPluginProvisionRestore(t *testing.T, pool *pgxpool.Pool, dbURL string, tools Tools, validate ValidateOptions) *Source {
	t.Helper()
	root := t.TempDir()
	store, err := blobstore.NewFilesystem(root)
	if err != nil {
		t.Fatal(err)
	}
	svc := New(Options{
		Pool: pool, DatabaseURL: dbURL, Destination: NewStoreDestination(store),
		Locker: PostgresLocker{Pool: pool}, KeyCheck: validate.KeyCheck, ManifestKey: validate.ManifestKey,
		ServerID:  func(_ context.Context) (string, error) { return pluginProvisionDeployment, nil },
		FindTools: func(context.Context, int) (Tools, error) { return tools, nil },
	})
	result, err := backupUnderLock(t, svc, KindBeforeUpgrade)
	if err != nil {
		t.Fatal(err)
	}
	return openTestSource(t, filepath.Join(root, "backups", pluginProvisionDeployment, result.ID))
}

// swapPluginProvisionRestore restores src over the live database at dstURL and
// drops the previous one when the test ends.
func swapPluginProvisionRestore(t *testing.T, src *Source, dstURL string, tools Tools, opts SwapOptions) {
	t.Helper()
	ctl, err := ConnectControl(t.Context(), dstURL)
	if err != nil {
		t.Fatal(err)
	}
	var previous string
	opts.Journaled = func(stamp string) { previous = "silo_before_restore_" + stamp }
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		defer func() { _ = ctl.Close(cleanup) }()
		if previous == "" {
			return
		}
		if err := ctl.Drop(cleanup, previous); err != nil {
			t.Errorf("dropping the previous database %s: %v", previous, err)
		}
	})
	live, err := databaseName(dstURL)
	if err != nil {
		t.Fatal(err)
	}
	waitForClosedClients(t, ctl, live)
	if err := RestoreSwap(t.Context(), src, PGLoader{Tools: tools}, ctl, opts); err != nil {
		t.Fatal(err)
	}
}
