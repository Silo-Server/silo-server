package backup

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/backup/backuptest"
	"github.com/Silo-Server/silo-server/internal/blobstore"
	"github.com/Silo-Server/silo-server/internal/config"
)

// The before-upgrade sequence on an older release's schema, through the
// server's own wiring, is cmd/silo's TestBeforeMigrateBackupOnAnOldSchemaDB.

// unreadableSettings fails reads of one key, as a database error after the
// startup settings load would.
type unreadableSettings struct {
	*mapSettings
	key string
}

func (u unreadableSettings) Get(ctx context.Context, key string) (string, error) {
	if key == u.key {
		return "", errors.New("connection reset")
	}
	return u.mapSettings.Get(ctx, key)
}

// upgradeOptions is a service over a test database of its own writing to a
// directory of its own, under a server id of its own.
func upgradeOptions(t *testing.T) (Options, blobstore.Store) {
	t.Helper()
	pool, dsn := backuptest.Database(t)
	tools := testTools(t)
	store, err := blobstore.NewFilesystem(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	serverID := "upgrade-" + randomHex(t, 4)
	return Options{
		Pool: pool, DatabaseURL: dsn, Settings: &mapSettings{values: map[string]string{}},
		Stores: blobstore.Stores{Assets: store, Operational: store}, Destination: NewStoreDestination(store),
		Locker:    PostgresLocker{Pool: pool},
		ServerID:  func(context.Context) (string, error) { return serverID, nil },
		FindTools: func(context.Context, int) (Tools, error) { return tools, nil },
	}, store
}

func storedObjects(t *testing.T, store blobstore.Store) []blobstore.ObjectInfo {
	t.Helper()
	objects, _, err := store.List(t.Context(), RootPrefix, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	return objects
}

// TestBeforeUpgradeFailsClosedOrSkipsDB: a backup that fails, or a setting
// that cannot be read, returns the reason with the override and gives the
// lock back; only settings that were read can skip it, and each skip writes
// nothing and keeps the lock for the migrations. A nightly run that cannot
// read its destination fails rather than writing to the default one.
func TestBeforeUpgradeFailsClosedOrSkipsDB(t *testing.T) {
	ctx := t.Context()
	archiveKey, err := NewArchiveKey([]byte("before-upgrade-skip-key-0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	unconfirmedS3 := func(o *Options) *mapSettings {
		o.ArchiveKey = archiveKey
		return &mapSettings{values: map[string]string{
			config.BackupDestinationSettingKey: DestinationS3,
			config.BackupS3EndpointSettingKey:  "http://127.0.0.1:1", config.BackupS3BucketSettingKey: testBucket,
		}}
	}

	failures := map[string]func(*Options){
		"failing destination": func(o *Options) {
			o.Destination = failingDestination{Destination: o.Destination, failName: DumpName}
		},
		"unreadable backup.enabled": func(o *Options) {
			o.Settings = unreadableSettings{&mapSettings{values: map[string]string{}}, config.BackupEnabledSettingKey}
		},
		"unreadable backup.before_upgrade": func(o *Options) {
			o.Settings = unreadableSettings{&mapSettings{values: map[string]string{}}, config.BackupBeforeUpgradeSettingKey}
		},
		"unreadable key acknowledgement": func(o *Options) {
			o.Settings = unreadableSettings{unconfirmedS3(o), config.BackupS3KeyAcknowledgedSettingKey}
		},
	}
	for name, configure := range failures {
		t.Run(name, func(t *testing.T) {
			opts, store := upgradeOptions(t)
			configure(&opts)
			held, err := New(opts).BeforeUpgrade(ctx, UpgradeOptions{})
			if err == nil {
				held.Release(ctx)
				t.Fatal("BeforeUpgrade succeeded")
			}
			if !strings.Contains(err.Error(), SkipBeforeUpgradeEnv) {
				t.Errorf("error %q does not name %s", err, SkipBeforeUpgradeEnv)
			}
			other, err := opts.Locker.TryLock(ctx)
			if err != nil {
				t.Fatalf("the lock was kept after the failure: %v", err)
			}
			other.Release(ctx)
			if name != "failing destination" {
				if objects := storedObjects(t, store); len(objects) != 0 {
					t.Fatalf("destination holds %+v, want nothing", objects)
				}
			}
		})
	}

	skips := map[string]func(*Options, *UpgradeOptions){
		SkipBeforeUpgradeEnv: func(_ *Options, u *UpgradeOptions) { u.Skip = true },
		"backups off": func(o *Options, _ *UpgradeOptions) {
			o.Settings = &mapSettings{values: map[string]string{config.BackupEnabledSettingKey: "false"}}
		},
		"backup before upgrades off": func(o *Options, _ *UpgradeOptions) {
			o.Settings = &mapSettings{values: map[string]string{config.BackupBeforeUpgradeSettingKey: "false"}}
		},
		"SQLite user store":    func(o *Options, _ *UpgradeOptions) { o.UserStoreBackend = func() string { return "sqlite" } },
		"no destination":       func(o *Options, _ *UpgradeOptions) { o.Destination = nil },
		"S3 key not confirmed": func(o *Options, _ *UpgradeOptions) { o.Settings = unconfirmedS3(o) },
	}
	for name, configure := range skips {
		t.Run(name, func(t *testing.T) {
			opts, store := upgradeOptions(t)
			var upgrade UpgradeOptions
			configure(&opts, &upgrade)
			held, err := New(opts).BeforeUpgrade(ctx, upgrade)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := opts.Locker.TryLock(ctx); !errors.Is(err, ErrBusy) {
				t.Errorf("TryLock after a skip = %v, want ErrBusy: the migrations run under the lock", err)
			}
			held.Release(ctx)
			if objects := storedObjects(t, store); len(objects) != 0 {
				t.Fatalf("destination holds %+v, want nothing", objects)
			}
		})
	}

	t.Run("nightly with an unreadable destination", func(t *testing.T) {
		opts, store := upgradeOptions(t)
		opts.Settings = unreadableSettings{unconfirmedS3(&opts), config.BackupDestinationSettingKey}
		held, err := opts.Locker.TryLock(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer held.Release(ctx)
		if _, err := New(opts).Backup(ctx, held, KindNightly, "", nil); err == nil {
			t.Fatal("the nightly backup ran without reading its destination")
		}
		if objects := storedObjects(t, store); len(objects) != 0 {
			t.Fatalf("the default destination holds %+v, want nothing", objects)
		}
	})
}

// TestBeforeUpgradeRetriesDB: a retry of an upgrade whose migrations failed
// keeps the backup the first attempt took while it is the newest, within
// upgradeReuseWindow, over the same applied migrations; otherwise it takes
// another. Rotation keeps every copy of an upgrade that has not completed,
// and lets them go once a later upgrade finds all their migrations applied.
func TestBeforeUpgradeRetriesDB(t *testing.T) {
	const p1, p2, p3, next = 99990001, 99990002, 99990003, 99990004
	type attempt struct {
		// apply is what the failed attempt before this one left applied.
		apply []int64
		// after is how long after the first attempt this one runs.
		after time.Duration
	}
	tests := []struct {
		name     string
		attempts []attempt
		want     int
	}{
		{name: "a failed migration retried twice", attempts: []attempt{{}, {after: time.Minute}, {after: 2 * time.Minute}}, want: 1},
		{name: "migrations applied between attempts", attempts: []attempt{{}, {apply: []int64{p1}, after: time.Minute}, {apply: []int64{p2}, after: 2 * time.Minute}}, want: 3},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			opts, store := upgradeOptions(t)
			start := time.Now().UTC().Truncate(time.Second)
			now := start
			opts.Now = func() time.Time { return now }
			svc := New(opts)
			_, applied, err := appliedMigrations(ctx, opts.Pool)
			if err != nil {
				t.Fatal(err)
			}
			binary := append(slices.Clone(applied), p1, p2, p3)
			apply := func(versions ...int64) {
				t.Helper()
				for _, v := range versions {
					if _, err := opts.Pool.Exec(ctx, `INSERT INTO goose_db_version (version_id, is_applied) VALUES ($1, true)`, v); err != nil {
						t.Fatal(err)
					}
				}
			}
			upgrade := func() {
				t.Helper()
				held, err := svc.BeforeUpgrade(ctx, UpgradeOptions{Migrations: binary})
				if err != nil {
					t.Fatal(err)
				}
				held.Release(ctx)
			}
			serverID, _ := opts.ServerID(ctx)
			upgradeCopies := func() int {
				t.Helper()
				folders, err := svc.folders(ctx, target{Destination: NewStoreDestination(store)}, serverID)
				if err != nil {
					t.Fatal(err)
				}
				n := 0
				for _, f := range folders {
					if f.kind == KindBeforeUpgrade && f.manifest != nil {
						n++
					}
				}
				return n
			}
			for _, a := range tt.attempts {
				apply(a.apply...)
				now = start.Add(a.after)
				upgrade()
			}
			if got := upgradeCopies(); got != tt.want {
				t.Fatalf("before-upgrade backups after the attempts = %d, want %d", got, tt.want)
			}
			// The upgrade completes, and the next one rotates as usual.
			_, applied, err = appliedMigrations(ctx, opts.Pool)
			if err != nil {
				t.Fatal(err)
			}
			for _, v := range []int64{p1, p2, p3} {
				if _, found := slices.BinarySearch(applied, v); !found {
					apply(v)
				}
			}
			binary = append(binary, next)
			now = now.Add(time.Minute)
			upgrade()
			if got, want := upgradeCopies(), min(tt.want+1, beforeUpgradeKeep); got != want {
				t.Fatalf("before-upgrade backups after the next upgrade = %d, want %d", got, want)
			}
		})
	}
}

// A server can serve writes between two starts with the exact same
// episode-sort migrations pending. The first dump no longer covers them.
func TestDeferredEpisodeSortNeedsFreshBackup(t *testing.T) {
	now := time.Now()
	m := validTestManifest()
	beforeUpgrade(&m)
	m.AppliedMigrations = []int64{20261227083827}
	for _, pending := range [][]int64{{20261228094857, 20261229182459}, {20261229182459}} {
		m.Upgrade = &UpgradeRecord{Pending: pending}
		previous := folder{id: m.ID, kind: m.Kind, at: now.Add(-time.Minute), manifest: &m, verified: true}
		if got := earlierUpgradeBackup([]folder{previous}, m.Upgrade, m.AppliedMigrations, now); got != "" {
			t.Errorf("reused %s after startup with %v deferred", got, pending)
		}
	}
}
