package main

import (
	"bytes"
	"context"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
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
	tools, err := backup.FindTools(t.Context())
	if err != nil {
		t.Skipf("PostgreSQL client tools: %v", err)
	}
	db := newOldSchemaDatabaseWithoutTools(t)
	db.tools = tools
	return db
}

func newOldSchemaDatabaseWithoutTools(t *testing.T) oldSchemaDatabase {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()
	var db oldSchemaDatabase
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

// SILO_BACKUP_ENABLED and SILO_BACKUP_BEFORE_UPGRADE set in the deploy that
// also upgrades apply to the backup taken before the migrations, which runs
// before startup stores them, each on its own and either way; an invalid one
// leaves its stored setting without dropping the other. The other
// SILO_BACKUP_* variables wait for startup: a lower keep must not rotate
// copies away before the migrations succeed.
func TestEnvBackupSettingsOverlayStored(t *testing.T) {
	cases := map[string]struct {
		stored string // backup.before_upgrade
		env    map[string]string
		want   map[string]string
	}{
		"both, with keep": {
			stored: "true",
			env:    map[string]string{"SILO_BACKUP_ENABLED": "false", "SILO_BACKUP_BEFORE_UPGRADE": "false", "SILO_BACKUP_KEEP": "1"},
			want:   map[string]string{"backup.enabled": "false", "backup.before_upgrade": "false", "backup.keep": "9"},
		},
		"before upgrade alone, on over a stored off": {
			stored: "false",
			env:    map[string]string{"SILO_BACKUP_BEFORE_UPGRADE": "true"},
			want:   map[string]string{"backup.enabled": "true", "backup.before_upgrade": "true"},
		},
		"an invalid one keeps the other": {
			stored: "false",
			env:    map[string]string{"SILO_BACKUP_ENABLED": "false", "SILO_BACKUP_BEFORE_UPGRADE": "maybe"},
			want:   map[string]string{"backup.enabled": "false", "backup.before_upgrade": "false"},
		},
		"an invalid one keeps a stored on": {
			stored: "true",
			env:    map[string]string{"SILO_BACKUP_BEFORE_UPGRADE": "maybe"},
			want:   map[string]string{"backup.enabled": "true", "backup.before_upgrade": "true"},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			stored := storedBackupSettings{"backup.enabled": "true", "backup.before_upgrade": tc.stored, "backup.keep": "9"}
			env := readBeforeMigrateEnv(func(name string) string { return tc.env[name] })
			settings := withEnvBackupSettings(stored, env)
			for key, want := range tc.want {
				if got, _ := settings.Get(t.Context(), key); got != want {
					t.Errorf("%s = %q, want %q", key, got, want)
				}
			}
		})
	}
}

// savedBackupTime is backup.time as another server may change it.
type savedBackupTime struct{ atomic.Value }

func (s *savedBackupTime) Get(context.Context, string) (string, error) { return s.Load().(string), nil }

// taskSchedule is a backup.ScheduleManager that counts trigger updates.
type taskSchedule struct {
	triggers []taskmanager.TriggerConfig
	updates  int
}

func (s *taskSchedule) GetTaskInfo(string) taskmanager.TaskInfo {
	return taskmanager.TaskInfo{Triggers: s.triggers}
}

func (s *taskSchedule) UpdateTriggers(_ string, triggers []taskmanager.TriggerConfig) error {
	s.triggers, s.updates = triggers, s.updates+1
	return nil
}

// A server that misses another server's backup.time change picks it up at the
// next resync. A resync that finds no change leaves the armed trigger alone:
// replacing it as it fires would drop that night's backup.
func TestSyncBackupScheduleCatchesUpAfterAMissedEvent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		saved := &savedBackupTime{}
		saved.Store("22:00")
		schedule := &taskSchedule{}
		syncBackupSchedule(t.Context(), backup.New(backup.Options{Settings: saved}), schedule, nil, nil)
		resync := func(want string, updates int) {
			t.Helper()
			time.Sleep(10 * time.Minute) //nolint:forbidigo // synctest's fake clock
			synctest.Wait()
			if got := schedule.triggers[0].TimeOfDay; got != want || schedule.updates != updates {
				t.Fatalf("trigger at %s after %d updates, want %s after %d", got, schedule.updates, want, updates)
			}
		}
		resync("22:00", 1)
		saved.Store("23:00")
		resync("23:00", 2)
	})
}
