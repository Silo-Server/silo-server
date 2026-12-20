package main

import (
	"context"
	"fmt"
	"log"
	"log/slog"
	"strings"
	"time"

	"github.com/Silo-Server/silo-server/migrations"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/adminjob"
	"github.com/Silo-Server/silo-server/internal/api"
	"github.com/Silo-Server/silo-server/internal/backup"
	"github.com/Silo-Server/silo-server/internal/cache"
	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/database"
	"github.com/Silo-Server/silo-server/internal/nodeconfig"
	"github.com/Silo-Server/silo-server/internal/secret"
	"github.com/Silo-Server/silo-server/internal/serveridentity"
	"github.com/Silo-Server/silo-server/internal/serversettings"
)

// newBackupService builds the backup subsystem over the operational store,
// which is the default destination, with the archive key an S3 destination
// encrypts with. A deployment without an operational store (an S3 artwork
// backend with no private bucket) still gets a service, so the Backups page
// can say why there is nowhere to write, or keep backups in an S3 bucket.
func newBackupService(pool *pgxpool.Pool, bc *config.BootstrapConfig, settings *serversettings.EncryptedSettingsRepo, deps *api.Dependencies) *backup.Service {
	archiveKey, err := backup.NewArchiveKey(bc.SecretKey)
	if err != nil {
		log.Fatalf("backup archive key: %v", err)
	}
	manifestKey, err := secret.BackupManifestKey(bc.SecretKey)
	if err != nil {
		log.Fatalf("backup manifest key: %v", err)
	}
	return backup.New(backup.Options{
		Pool:                pool,
		DatabaseURL:         bc.DatabaseURL,
		Settings:            settings,
		SettingsWriter:      settings,
		Stores:              deps.Blobs,
		Destination:         backup.NewStoreDestination(deps.Blobs.Operational),
		Locker:              backup.PostgresLocker{Pool: pool},
		Status:              backup.PostgresStatus{Pool: pool},
		ServerID:            serveridentity.New(settings).ServerID,
		KeyCheck:            archiveKey.Check,
		ArchiveKey:          archiveKey,
		ManifestKey:         manifestKey,
		Cipher:              deps.SecretCipher,
		UserStoreBackend:    func() string { return deps.CurrentConfig().UserDB.Backend },
		AllowUnratedContent: config.NewUnratedContentPolicy(settings).AllowUnratedContent,
	})
}

// beforeMigrateBackup is the hook database.MigrateAtStartup runs when
// migrations are pending: the before-upgrade backup, holding the backup lock
// through the migrations. It runs before this release's schema exists, so
// it reads the server_settings rows the previous release left, with
// defaults for the rest and SILO_BACKUP_ENABLED and
// SILO_BACKUP_BEFORE_UPGRADE over their stored settings
// (withEnvBackupSettings), and publishes no status.
func beforeMigrateBackup(bc *config.BootstrapConfig, pool *pgxpool.Pool, cipher *secret.Cipher, wait time.Duration, env config.EnvSettings) func(context.Context) (database.Guard, error) {
	return func(ctx context.Context) (database.Guard, error) {
		skip := backup.SkipBeforeUpgradeFromEnv()
		opts, err := upgradeBackupOptions(ctx, pool, bc, cipher)
		if err != nil {
			if !skip {
				return nil, fmt.Errorf("preparing the backup before database migrations, so the migrations did not run: %w. "+
					"Fix the cause and start again, or set %s=true to start once without it", err, backup.SkipBeforeUpgradeEnv)
			}
			// Skipping needs only the lock the migrations run under.
			opts = backup.Options{Pool: pool, Locker: backup.PostgresLocker{Pool: pool}}
		}
		if opts.Settings != nil {
			opts.Settings = withEnvBackupSettings(opts.Settings, env)
		}
		// Rotation after the backup keeps a queued restore's source, read
		// from the admin jobs (Options.ActiveRestore). On a schema the job
		// repository cannot read, rotation is skipped with a warning; the
		// backup itself stands.
		carried, err := database.MigrationVersions(migrations.FS, "sql")
		if err != nil {
			return nil, err
		}
		svc := backup.New(opts)
		held, err := svc.BeforeUpgrade(ctx, backup.UpgradeOptions{Wait: wait, Skip: skip, Migrations: carried})
		if err != nil {
			return nil, err
		}
		return held, nil
	}
}

// envBackupSettings lays SILO_BACKUP_ENABLED and SILO_BACKUP_BEFORE_UPGRADE
// over the stored backup.enabled and backup.before_upgrade for the backup
// before migrations, which runs before startup stores the environment's
// values. Without it, either variable set to false in the same deploy as an
// upgrade would not skip that backup, nor =true take one. The other
// SILO_BACKUP_* values wait for startup to store them: that backup holds
// only the database at no scheduled time, and its rotation keeps by the
// stored count, so a lower SILO_BACKUP_KEEP removes nothing before the
// migrations succeed.
type envBackupSettings struct {
	backup.SettingsReader
	values map[string]string
}

// beforeMigrateEnvKeys are the settings the backup before migrations takes
// from the environment, and beforeMigrateEnvVars the variables that set them.
var (
	beforeMigrateEnvKeys = []string{config.BackupEnabledSettingKey, config.BackupBeforeUpgradeSettingKey}
	beforeMigrateEnvVars = []string{config.BackupEnabledEnvVar, config.BackupBeforeUpgradeEnvVar}
)

// readBeforeMigrateEnv reads the variables the backup before migrations takes
// from the environment, and only those, so a migration job's other variables
// can't stop it or drop them. Each is checked on its own: an invalid value is
// logged and leaves its stored setting in force without dropping the other.
func readBeforeMigrateEnv(getenv func(string) string) config.EnvSettings {
	valid := map[string]string{}
	for _, name := range beforeMigrateEnvVars {
		value := getenv(name)
		only := func(n string) string {
			if n == name {
				return value
			}
			return ""
		}
		if _, err := config.ReadEnvSettings(only, nil); err != nil {
			slog.Warn("the backup before migrations ignores an invalid variable and uses the stored setting", "env", name, "error", err)
			continue
		}
		valid[name] = value
	}
	env, err := config.ReadEnvSettings(func(n string) string { return valid[n] }, nil)
	if err != nil {
		// Each value passed on its own; nothing else is read.
		slog.Warn("the backup before migrations uses the stored backup settings", "error", err)
		return nil
	}
	return env
}

func withEnvBackupSettings(stored backup.SettingsReader, env config.EnvSettings) backup.SettingsReader {
	all := env.Values(config.EnvScopeStored)
	values := map[string]string{}
	for _, key := range beforeMigrateEnvKeys {
		if value, ok := all[key]; ok {
			values[key] = value
		}
	}
	if len(values) == 0 {
		return stored
	}
	return envBackupSettings{SettingsReader: stored, values: values}
}

func (s envBackupSettings) Get(ctx context.Context, key string) (string, error) {
	if value, ok := s.values[key]; ok {
		return value, nil
	}
	return s.SettingsReader.Get(ctx, key)
}

// upgradeBackupOptions builds the backup service's options from the
// configuration the database holds now, as the previous release left it.
func upgradeBackupOptions(ctx context.Context, pool *pgxpool.Pool, bc *config.BootstrapConfig, cipher *secret.Cipher) (backup.Options, error) {
	archiveKey, err := backup.NewArchiveKey(bc.SecretKey)
	if err != nil {
		return backup.Options{}, fmt.Errorf("backup archive key: %w", err)
	}
	manifestKey, err := secret.BackupManifestKey(bc.SecretKey)
	if err != nil {
		return backup.Options{}, fmt.Errorf("backup manifest key: %w", err)
	}
	settings := serversettings.NewEncryptedSettingsRepo(serversettings.NewServerSettingsRepo(pool), cipher)
	all, err := settings.GetAll(ctx)
	if err != nil {
		return backup.Options{}, fmt.Errorf("reading settings: %w", err)
	}
	cfg, err := config.LoadFromDB(all)
	if err != nil {
		return backup.Options{}, fmt.Errorf("reading settings: %w", err)
	}
	stores, err := storesFromConfig(ctx, backupStoreConfig(cfg))
	if err != nil {
		return backup.Options{}, fmt.Errorf("opening blob storage: %w", err)
	}
	return backup.Options{
		Pool:        pool,
		DatabaseURL: bc.DatabaseURL,
		Settings:    settings,
		Stores:      stores,
		Destination: backup.NewStoreDestination(stores.Operational),
		Locker:      backup.PostgresLocker{Pool: pool},
		ServerID:    serveridentity.New(settings).ServerID,
		ArchiveKey:  archiveKey,
		// Signed like every other backup, so restoring it needs no
		// --accept-lost-credentials.
		KeyCheck:         archiveKey.Check,
		ManifestKey:      manifestKey,
		UserStoreBackend: func() string { return cfg.UserDB.Backend },
	}, nil
}

// newProfileTransfer serves profile export and import, which read and write
// the PostgreSQL user store; nil on the SQLite bridge backend, so the
// capability reports not_configured there.
func newProfileTransfer(pool *pgxpool.Pool, settings *serversettings.EncryptedSettingsRepo, cfg *config.Config) *backup.ProfileTransfer {
	if cfg != nil && strings.EqualFold(strings.TrimSpace(cfg.UserDB.Backend), "sqlite") {
		return nil
	}
	return backup.NewProfileTransfer(pool, serveridentity.New(settings).ServerID)
}

// backupRestoreExecutor runs backup_restore admin jobs on the backup
// service, translating the runner's fenced transaction into the service's.
type backupRestoreExecutor struct{ svc *backup.Service }

func (e backupRestoreExecutor) ExecuteBackupRestore(ctx context.Context, run adminjob.BackupRestoreRun) (any, error) {
	return e.svc.ExecuteRestore(ctx, backup.RestoreRun{
		JobID: run.JobID, Payload: run.Payload,
		Fenced: func(ctx context.Context, fn func(pgx.Tx) (backup.FencedUpdate, error)) error {
			return run.Fenced(ctx, func(tx pgx.Tx) (adminjob.FencedUpdate, error) {
				update, err := fn(tx)
				return adminjob.FencedUpdate(update), err
			})
		},
		Published: run.Published,
	})
}

// backupScheduleRetry and backupScheduleRetryLimit bound the delay before a
// failed backup schedule sync runs again. Tests shorten them.
var (
	backupScheduleRetry      = 30 * time.Second
	backupScheduleRetryLimit = 10 * time.Minute
)

// syncBackupSchedule keeps the backup task's daily trigger on backup.time:
// now, on another server's settings write (the admin event), and on this
// server's config reloads. A failed sync, such as one that could not read
// backup.time, is retried until one succeeds, so a database error at startup
// cannot leave the task without its trigger, or on a stale one, until the
// next settings change.
func syncBackupSchedule(ctx context.Context, svc *backup.Service, mgr backup.ScheduleManager, bus cache.EventBus, watcher *nodeconfig.Watcher) {
	request := keepSynced(ctx, func() error {
		err := svc.SyncSchedule(context.WithoutCancel(ctx), mgr)
		if err != nil {
			slog.WarnContext(ctx, "updating the backup schedule failed; will retry", "component", "backup", "error", err)
		}
		return err
	}, backupScheduleRetry, backupScheduleRetryLimit)
	if bus != nil {
		_ = bus.Subscribe(ctx, cache.ChannelAdmin, func(event cache.Event) {
			if event.Type == cache.EventSettingsChanged {
				request()
			}
		})
	}
	if watcher != nil {
		watcher.OnChange(func(_, _ *config.Config) { request() })
	}
}

// keepSynced runs sync now, then in a goroutine on each call of the returned
// request, one sync at a time; requests made during a sync coalesce into one
// more. After a failure it runs sync again once the delay has passed, which
// starts at first and doubles up to limit, until a sync succeeds or ctx ends.
func keepSynced(ctx context.Context, sync func() error, first, limit time.Duration) (request func()) {
	requests := make(chan struct{}, 1)
	failed := sync() != nil
	go func() {
		var delay time.Duration
		for {
			var retry <-chan time.Time
			if failed {
				delay = min(max(2*delay, first), limit)
				retry = time.After(delay)
			} else {
				delay = 0
			}
			select {
			case <-ctx.Done():
				return
			case <-requests:
			case <-retry:
			}
			failed = sync() != nil
		}
	}()
	return func() {
		select {
		case requests <- struct{}{}:
		default:
		}
	}
}
