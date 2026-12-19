package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"

	"github.com/Silo-Server/silo-server/internal/backup"
	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/database"
	"github.com/Silo-Server/silo-server/internal/secret"
	"github.com/Silo-Server/silo-server/internal/serveridentity"
	"github.com/Silo-Server/silo-server/internal/taskmanager"
	"github.com/Silo-Server/silo-server/migrations"
)

// oldSchemaVersion is a release's schema from before plugin_installations
// (031) and every backup table. Every Go migration is newer.
const oldSchemaVersion = 30

// guardCheck runs check when the migrations' lock is released, after goose
// Up returned.
type guardCheck struct {
	database.Guard
	check func()
}

func (g guardCheck) Release(ctx context.Context) {
	g.check()
	g.Guard.Release(ctx)
}

// oldSchemaDatabase is a new database an older release left at
// oldSchemaVersion, with only the artwork folder set. newDatabase makes an
// empty one beside it.
type oldSchemaDatabase struct {
	pool         *pgxpool.Pool
	url, artwork string
	settingsRows int64
	tools        backup.Tools
	newDatabase  func() string
}

func newOldSchemaDatabase(t *testing.T) oldSchemaDatabase {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()
	var db oldSchemaDatabase
	var err error
	if db.tools, err = backup.FindTools(ctx); err != nil {
		t.Skipf("PostgreSQL client tools: %v", err)
	}
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(admin.Close)
	db.newDatabase = func() string {
		name := "silo_before_migrate_" + randomSuffix(t)
		if _, err := admin.Exec(ctx, `CREATE DATABASE "`+name+`"`); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = admin.Exec(context.Background(), `DROP DATABASE IF EXISTS "`+name+`" WITH (FORCE)`) })
		url, err := backup.WithDatabase(dsn, name)
		if err != nil {
			t.Fatal(err)
		}
		return url
	}
	db.url = db.newDatabase()
	if db.pool, err = pgxpool.New(ctx, db.url); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.pool.Close)
	sub, err := fs.Sub(migrations.FS, "sql")
	if err != nil {
		t.Fatal(err)
	}
	provider, err := goose.NewProvider(goose.DialectPostgres, stdlib.OpenDBFromPool(db.pool), sub, goose.WithTableName("public.goose_db_version"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = provider.Close() }()
	if _, err := provider.UpTo(ctx, oldSchemaVersion); err != nil {
		t.Fatal(err)
	}
	db.artwork = t.TempDir()
	if _, err := db.pool.Exec(ctx, `INSERT INTO server_settings (key, value) VALUES ('artwork.local_path', $1)`, db.artwork); err != nil {
		t.Fatal(err)
	}
	if err := db.pool.QueryRow(ctx, `SELECT count(*) FROM server_settings`).Scan(&db.settingsRows); err != nil {
		t.Fatal(err)
	}
	return db
}

// beforeUpgradeSource opens the one before-upgrade backup at the default
// destination under the identity the backup minted, and checks its manifest:
// the old schema version, a plain db.dump alone, plugin_installations absent,
// and the minted identity among the settings rows.
func (db oldSchemaDatabase) beforeUpgradeSource(t *testing.T) *backup.Source {
	t.Helper()
	var serverID string
	if err := db.pool.QueryRow(t.Context(), `SELECT value FROM server_settings WHERE key = $1`, serveridentity.Key).Scan(&serverID); err != nil || serverID == "" {
		t.Fatalf("server identity %q, %v; want one minted by the backup", serverID, err)
	}
	folders, err := filepath.Glob(filepath.Join(db.artwork, "backups", serverID, "*-before-upgrade"))
	if err != nil || len(folders) != 1 {
		t.Fatalf("before-upgrade folders %v, %v; want one", folders, err)
	}
	src, err := backup.OpenSource(folders[0])
	if err != nil {
		t.Fatal(err)
	}
	m := src.Manifest
	if m.GooseVersion != oldSchemaVersion || m.RestoreSet != nil || len(m.Objects) != 1 || m.Objects[0].Name != backup.DumpName || m.Encrypted {
		t.Fatalf("manifest: schema %d, restore set %v, objects %+v, encrypted %v; want schema %d and a plain db.dump alone",
			m.GooseVersion, m.RestoreSet, m.Objects, m.Encrypted, oldSchemaVersion)
	}
	inventory := map[string]backup.TableCount{}
	for _, table := range m.Tables {
		inventory[table.Name] = table
	}
	if inventory["plugin_installations"].Present || inventory["server_settings"].Rows != db.settingsRows+1 {
		t.Fatalf("inventory = %+v, want plugin_installations absent and %d server_settings rows", m.Tables, db.settingsRows+1)
	}
	return src
}

// TestBeforeMigrateBackupOnAnOldSchemaDB runs the startup sequence through
// the server's wiring on a database an older release left, with only the
// artwork folder set: settings take their defaults, the server identity is
// minted, and the backup reads only what the old schema has, records absent
// tables, holds the database alone, and restores. The backup lock is held
// through the migrations, so another server's nightly run skips.
func TestBeforeMigrateBackupOnAnOldSchemaDB(t *testing.T) {
	db := newOldSchemaDatabase(t)
	ctx := t.Context()
	bc := &config.BootstrapConfig{DatabaseURL: db.url, SecretKey: []byte("before-migrate-wiring-key-0123456789abcdef")}
	cipher, err := secret.New(bc.SecretKey)
	if err != nil {
		t.Fatal(err)
	}
	hook := beforeMigrateBackup(bc, db.pool, cipher, time.Minute, nil)
	otherServer := backup.New(backup.Options{Pool: db.pool, Locker: backup.PostgresLocker{Pool: db.pool}})
	var checked bool
	err = database.MigrateAtStartup(ctx, db.pool, migrations.FS, "sql", database.StartupOptions{
		BeforeMigrate: func(ctx context.Context) (database.Guard, error) {
			guard, err := hook(ctx)
			if err != nil {
				return nil, err
			}
			return guardCheck{Guard: guard, check: func() {
				checked = true
				var migrated bool
				if err := db.pool.QueryRow(ctx, `SELECT to_regclass('public.backup_status') IS NOT NULL`).Scan(&migrated); err != nil || !migrated {
					t.Errorf("the lock was released before the migrations finished (%v)", err)
				}
				if result, err := otherServer.RunTask(ctx, nil); err != nil || result.Skipped != backup.SkippedBusy {
					t.Errorf("another server's nightly run during the migrations = %+v, %v; want %q", result, err, backup.SkippedBusy)
				}
			}}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !checked {
		t.Fatal("the migrations did not run under the backup lock")
	}
	// It is signed like every backup, so it verifies under the key.
	src := db.beforeUpgradeSource(t)
	keyCheck, err := secret.KeyCheckValue(bc.SecretKey)
	if err != nil {
		t.Fatal(err)
	}
	manifestKey, err := secret.BackupManifestKey(bc.SecretKey)
	if err != nil {
		t.Fatal(err)
	}
	validate := backup.ValidateOptions{KeyCheck: keyCheck, ManifestKey: manifestKey}
	if err := backup.VerifyBackup(ctx, src, backup.PGLoader{Tools: db.tools}, db.newDatabase(), validate, io.Discard); err != nil {
		t.Fatalf("verify the before-upgrade backup: %v", err)
	}
	restoreOldSchemaBackup(t, db, bc.SecretKey, src.Folder())
}

// restoreOldSchemaBackup restores the before-upgrade backup of an older
// schema with the command, into a separate database and then in place of
// the migrated live one: every step after the load meets the backup's
// schema, not the binary's, and must not fail on what that schema lacks.
func restoreOldSchemaBackup(t *testing.T, db oldSchemaDatabase, secretKey []byte, folder string) {
	t.Helper()
	ctx := t.Context()
	t.Setenv("SECRET_KEY", string(secretKey))
	t.Setenv("DATABASE_URL", db.url)
	t.Setenv("REDIS_URL", "")
	for _, name := range []string{"SECRET_KEY_FILE", "DATABASE_URL_FILE", "REDIS_URL_FILE"} {
		t.Setenv(name, "")
	}
	noEnv := filepath.Join(t.TempDir(), "no.env")
	run := func(args ...string) string {
		t.Helper()
		var out bytes.Buffer
		if err := runBackupCommand(ctx, append(args, "-env", noEnv), &out); err != nil {
			t.Fatalf("silo backup %v: %v\n%s", args, err, out.String())
		}
		return out.String()
	}
	// The schema lacks most credential tables and some columns of the
	// others: the step replacing the backup's credentials still runs.
	credentialsReplaced := func(out string) {
		t.Helper()
		if strings.Contains(out, "Skipped replacing the backup's credentials") {
			t.Fatalf("the restore kept the backup's credentials:\n%s", out)
		}
	}
	into := passwordless(t, db.newDatabase())
	credentialsReplaced(run("restore", "--from", folder, "--into", into, "--database-only"))
	// A swap needs the live database to itself.
	db.pool.Close()
	t.Chdir(t.TempDir())
	out := run("restore", "--from", folder)
	credentialsReplaced(out)
	if !strings.Contains(out, "Restored ") {
		t.Fatalf("swap restore output:\n%s", out)
	}
	restored, err := pgxpool.New(ctx, db.url)
	if err != nil {
		t.Fatal(err)
	}
	defer restored.Close()
	var version int64
	if err := restored.QueryRow(ctx, `SELECT max(version_id) FROM goose_db_version WHERE is_applied`).Scan(&version); err != nil || version != oldSchemaVersion {
		t.Fatalf("restored schema version %d (%v), want the backup's %d", version, err, oldSchemaVersion)
	}
}

// passwordless moves a test database URL's password to PGPASSWORD, as the
// commands require.
func passwordless(t *testing.T, raw string) string {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	if password, ok := u.User.Password(); ok {
		t.Setenv("PGPASSWORD", password)
		u.User = url.User(u.User.Username())
	}
	return u.String()
}

type storedBackupSettings map[string]string

func (s storedBackupSettings) Get(_ context.Context, key string) (string, error) { return s[key], nil }

// SILO_BACKUP_ENABLED set in the deploy that also upgrades applies to the
// backup taken before the migrations, which runs before startup stores it; the
// other SILO_BACKUP_* variables wait for startup.
func TestEnvBackupSettingsOverlayStored(t *testing.T) {
	values := map[string]string{"SILO_BACKUP_ENABLED": "false", "SILO_BACKUP_KEEP": "1"}
	env, err := config.ReadEnvSettings(func(name string) string { return values[name] }, nil)
	if err != nil {
		t.Fatal(err)
	}
	// Only SILO_BACKUP_ENABLED applies before startup stores the rest: a
	// lower keep must not rotate copies away before the migrations succeed.
	settings := withEnvBackupSettings(storedBackupSettings{"backup.enabled": "true", "backup.keep": "9"}, env)
	for key, want := range map[string]string{"backup.enabled": "false", "backup.keep": "9"} {
		if got, _ := settings.Get(t.Context(), key); got != want {
			t.Errorf("%s = %q, want %q", key, got, want)
		}
	}
}

// flakySettings fails its first failures reads, as a database error at
// startup would, then reads values.
type flakySettings struct {
	mu       sync.Mutex
	failures int
	values   map[string]string
}

func (f *flakySettings) Get(_ context.Context, key string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failures > 0 {
		f.failures--
		return "", errors.New("connection reset")
	}
	return f.values[key], nil
}

func (f *flakySettings) setBackupTime(value string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.values[config.BackupTimeSettingKey] = value
}

// scheduleRecorder is a backup.ScheduleManager that reports each trigger
// update.
type scheduleRecorder struct {
	mu       sync.Mutex
	triggers []taskmanager.TriggerConfig
	updates  chan []taskmanager.TriggerConfig
}

func (r *scheduleRecorder) GetTaskInfo(string) taskmanager.TaskInfo {
	r.mu.Lock()
	defer r.mu.Unlock()
	return taskmanager.TaskInfo{Triggers: r.triggers}
}

func (r *scheduleRecorder) UpdateTriggers(_ string, triggers []taskmanager.TriggerConfig) error {
	r.mu.Lock()
	r.triggers = triggers
	r.mu.Unlock()
	r.updates <- triggers
	return nil
}

// TestSyncBackupScheduleRetriesAnUnreadableBackupTime: when backup.time
// cannot be read at startup, the schedule sync runs again on its own and
// installs the configured time, without waiting for a settings change.
func TestSyncBackupScheduleRetriesAnUnreadableBackupTime(t *testing.T) {
	retry, limit := backupScheduleRetry, backupScheduleRetryLimit
	backupScheduleRetry, backupScheduleRetryLimit = time.Millisecond, 4*time.Millisecond
	t.Cleanup(func() { backupScheduleRetry, backupScheduleRetryLimit = retry, limit })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	settings := &flakySettings{failures: 2, values: map[string]string{config.BackupTimeSettingKey: "22:00"}}
	mgr := &scheduleRecorder{updates: make(chan []taskmanager.TriggerConfig, 4)}
	syncBackupSchedule(ctx, backup.New(backup.Options{Settings: settings}), mgr, nil, nil)

	select {
	case triggers := <-mgr.updates:
		if len(triggers) != 1 || triggers[0].TimeOfDay != "22:00" {
			t.Fatalf("backup triggers = %+v, want daily at 22:00", triggers)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the backup schedule was never installed after backup.time became readable")
	}
}

func TestSyncBackupScheduleReconcilesMissedSettingsEvent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		settings := &flakySettings{values: map[string]string{config.BackupTimeSettingKey: "22:00"}}
		mgr := &scheduleRecorder{updates: make(chan []taskmanager.TriggerConfig, 4)}
		checkTime := func(want string) {
			t.Helper()
			triggers := mgr.GetTaskInfo(backup.TaskKey).Triggers
			if len(triggers) != 1 || triggers[0].TimeOfDay != want {
				t.Fatalf("backup triggers = %+v, want daily at %s", triggers, want)
			}
		}
		advance := func(delay time.Duration) {
			//nolint:forbidigo // synctest advances the fake clock without a wall-clock delay.
			time.Sleep(delay)
			synctest.Wait()
		}
		syncBackupSchedule(ctx, backup.New(backup.Options{Settings: settings}), mgr, nil, nil)
		synctest.Wait()
		checkTime("22:00")

		// Another server writes the setting while this server misses the event.
		settings.setBackupTime("23:00")
		advance(10*time.Minute - time.Second)
		checkTime("22:00")
		advance(time.Second)
		checkTime("23:00")

		cancel()
		synctest.Wait()
		settings.setBackupTime("21:00")
		advance(10 * time.Minute)
		checkTime("23:00")
	})
}

func TestKeepSyncedDiscardsQueuedRequestOnCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		releaseSync := make(chan struct{})
		calls := 0
		request := keepSynced(ctx, func() error {
			calls++
			if calls == 2 {
				<-releaseSync
			}
			return nil
		}, time.Second, time.Minute, 10*time.Minute)

		request()
		synctest.Wait()
		if calls != 2 {
			t.Fatalf("sync calls after request = %d, want 2", calls)
		}

		request()
		cancel()
		close(releaseSync)
		synctest.Wait()
		if calls != 2 {
			t.Fatalf("sync calls after cancellation = %d, want 2", calls)
		}
	})
}
