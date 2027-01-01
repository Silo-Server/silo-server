package database

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/migrations"
)

// startupTestDatabase is an empty database of its own: the bootstrap and the
// wrapper lock are per database.
func startupTestDatabase(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(admin.Close)
	name := fmt.Sprintf("silo_migrate_startup_%d", time.Now().UnixNano())
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+pgx.Identifier{name}.Sanitize()); err != nil {
		t.Fatal(err)
	}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.Database = name
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		pool.Close()
		if _, err := admin.Exec(context.Background(), "DROP DATABASE "+pgx.Identifier{name}.Sanitize()+" WITH (FORCE)"); err != nil {
			t.Error(err)
		}
	})
	return pool
}

// legacyInstall makes pool a legacy install that applied versions through
// schema_versions only: their tables exist, goose has never run.
func legacyInstall(t *testing.T, pool *pgxpool.Pool, versions ...int) {
	t.Helper()
	execSQL(t, pool, `CREATE TABLE schema_versions (version integer PRIMARY KEY, applied_at timestamptz NOT NULL DEFAULT now())`)
	for _, v := range versions {
		execSQL(t, pool, fmt.Sprintf(`INSERT INTO schema_versions (version) VALUES (%d)`, v))
		execSQL(t, pool, fmt.Sprintf(`CREATE TABLE legacy_%d (id integer)`, v))
	}
}

func execSQL(t *testing.T, pool *pgxpool.Pool, sql string) {
	t.Helper()
	if _, err := pool.Exec(t.Context(), sql); err != nil {
		t.Fatal(err)
	}
}

func tablePresent(t *testing.T, pool *pgxpool.Pool, name string) bool {
	t.Helper()
	var present bool
	if err := pool.QueryRow(t.Context(), `SELECT to_regclass($1) IS NOT NULL`, "public."+name).Scan(&present); err != nil {
		t.Fatal(err)
	}
	return present
}

// startupMigrations creates legacy_1 and legacy_2; extra is appended to
// migration 2.
func startupMigrations(pool *pgxpool.Pool, extra string) func() (*migrationProvider, error) {
	files := fstest.MapFS{
		"1_one.sql": {Data: []byte("-- +goose Up\nCREATE TABLE legacy_1 (id integer);\n")},
		"2_two.sql": {Data: []byte("-- +goose Up\nCREATE TABLE legacy_2 (id integer);\n" + extra)},
	}
	return func() (*migrationProvider, error) { return openMigrationProvider(pool, files, ".", nil) }
}

func noBackupExpected(t *testing.T) func(context.Context) (Guard, error) {
	return func(context.Context) (Guard, error) {
		t.Error("the backup before migrations ran with nothing to migrate")
		return nil, nil
	}
}

type testGuard struct {
	lost     chan struct{}
	released atomic.Bool
}

func newTestGuard() *testGuard               { return &testGuard{lost: make(chan struct{})} }
func (g *testGuard) Lost() <-chan struct{}   { return g.lost }
func (g *testGuard) Release(context.Context) { g.released.Store(true) }

// TestStartupMigrationSequenceDB: the legacy bootstrap runs before the
// pending check, so a legacy install is not taken for pending; a new
// database migrates with no backup; pending migrations on an existing schema
// run after the backup, under its guard; and a failing backup stops startup
// with nothing migrated.
func TestStartupMigrationSequenceDB(t *testing.T) {
	backupErr := errors.New("destination unavailable")
	tests := []struct {
		name       string
		legacy     []int
		backup     func(t *testing.T, pool *pgxpool.Pool) (Guard, error)
		wantBackup bool
		wantErr    error
		wantTwo    bool
	}{
		{name: "legacy versions only", legacy: []int{1, 2}, wantTwo: true},
		{name: "new database", wantTwo: true},
		{
			name: "pending on an existing schema", legacy: []int{1}, wantBackup: true, wantTwo: true,
			backup: func(t *testing.T, pool *pgxpool.Pool) (Guard, error) {
				if tablePresent(t, pool, "legacy_2") {
					t.Error("the backup ran after the migration")
				}
				return newTestGuard(), nil
			},
		},
		{
			name: "failing backup", legacy: []int{1}, wantBackup: true, wantErr: backupErr,
			backup: func(*testing.T, *pgxpool.Pool) (Guard, error) { return nil, backupErr },
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			pool := startupTestDatabase(t)
			if tc.legacy != nil {
				legacyInstall(t, pool, tc.legacy...)
			}
			opts := StartupOptions{BeforeMigrate: noBackupExpected(t)}
			var ran bool
			var guard Guard
			if tc.backup != nil {
				opts.BeforeMigrate = func(context.Context) (Guard, error) {
					ran = true
					var err error
					guard, err = tc.backup(t, pool)
					return guard, err
				}
			}
			err := migrateAtStartup(t.Context(), pool, opts, startupMigrations(pool, ""))
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("migrateAtStartup = %v, want %v", err, tc.wantErr)
			}
			if ran != tc.wantBackup {
				t.Errorf("backup ran = %v, want %v", ran, tc.wantBackup)
			}
			if got := tablePresent(t, pool, "legacy_2"); got != tc.wantTwo {
				t.Errorf("migration 2 applied = %v, want %v", got, tc.wantTwo)
			}
			if g, ok := guard.(*testGuard); ok && !g.released.Load() {
				t.Error("the guard was not released")
			}
		})
	}
}

// startupWaitTimeout bounds every wait on a test channel here, so a server
// that fails or stalls fails the test instead of hanging the package.
const startupWaitTimeout = 2 * time.Minute

// awaitStartup receives a server's result, failing after startupWaitTimeout.
func awaitStartup(t *testing.T, ch <-chan error, what string) error {
	t.Helper()
	select {
	case err := <-ch:
		return err
	case <-time.After(startupWaitTimeout):
		t.Fatalf("waited %s for %s", startupWaitTimeout, what)
		return nil
	}
}

// TestStartupMigrationsSerializeServersDB: while one server backs up and
// migrates, another waits for the wrapper and then finds nothing pending;
// one whose wait runs out fails naming SILO_MIGRATION_WAIT. The waiting
// server holds no snapshot, so the first server's migrations can build an
// index concurrently, which waits for every older snapshot.
func TestStartupMigrationsSerializeServersDB(t *testing.T) {
	pool := startupTestDatabase(t)
	legacyInstall(t, pool, 1)
	// The second server logs that it is waiting just before it first asks
	// for the lock. Enough rows keep the build below running past that
	// request, so a waiter that held a snapshot would stall it.
	execSQL(t, pool, `CREATE TABLE cic_probe AS SELECT generate_series(1, 100000) AS id`)
	ctx := t.Context()
	entered, release := make(chan struct{}), make(chan struct{})
	first := make(chan error, 1)
	go func() {
		first <- migrateAtStartup(ctx, pool, StartupOptions{BeforeMigrate: func(context.Context) (Guard, error) {
			close(entered)
			select {
			case <-release:
			case <-ctx.Done():
			}
			return nil, nil
		}}, startupMigrations(pool, ""))
	}()
	select {
	case <-entered:
	case err := <-first:
		t.Fatalf("the first server returned %v before it reached its backup", err)
	case <-time.After(startupWaitTimeout):
		t.Fatal("the first server never reached its backup")
	}

	err := migrateAtStartup(ctx, pool, StartupOptions{Wait: 200 * time.Millisecond, BeforeMigrate: noBackupExpected(t)}, startupMigrations(pool, ""))
	if err == nil || !strings.Contains(err.Error(), migrationWaitEnv) {
		t.Fatalf("a server whose wait ran out = %v, want an error naming %s", err, migrationWaitEnv)
	}

	logger, logs := newMigrationTestLogger()
	logs.writes = make(chan string, 16)
	second := make(chan error, 1)
	go func() {
		second <- migrateAtStartup(ctx, pool, StartupOptions{Wait: time.Minute, BeforeMigrate: noBackupExpected(t), Logger: logger}, startupMigrations(pool, ""))
	}()
	timeout := time.After(10 * time.Second)
	for waiting := false; !waiting; {
		select {
		case line := <-logs.writes:
			waiting = strings.Contains(line, "another server is migrating the database")
		case err := <-second:
			t.Fatalf("the second server finished while the first held the wrapper: %v", err)
		case <-timeout:
			t.Fatal("the second server never waited for the wrapper lock")
		}
	}
	buildCtx, cancelBuild := context.WithTimeout(ctx, 10*time.Second)
	defer cancelBuild()
	if _, err := pool.Exec(buildCtx, `CREATE INDEX CONCURRENTLY cic_probe_idx ON cic_probe (id)`); err != nil {
		t.Fatalf("building an index concurrently while the second server waits: %v", err)
	}
	select {
	case err := <-second:
		t.Fatalf("the second server finished while the first held the wrapper: %v", err)
	default:
	}
	close(release)
	if err := awaitStartup(t, first, "the first server"); err != nil {
		t.Fatalf("first server: %v", err)
	}
	if err := awaitStartup(t, second, "the second server"); err != nil {
		t.Fatalf("second server: %v", err)
	}
	if !tablePresent(t, pool, "legacy_2") {
		t.Error("migration 2 was not applied")
	}
}

// TestStartupMigrationsStopWhenALockSessionEndsDB: when the wrapper's
// session ends during the backup, or the guard's during goose Up, the work
// in flight is canceled, nothing is migrated, and startup fails.
func TestStartupMigrationsStopWhenALockSessionEndsDB(t *testing.T) {
	t.Run("wrapper during the backup", func(t *testing.T) {
		pool := startupTestDatabase(t)
		legacyInstall(t, pool, 1)
		opts := StartupOptions{CheckInterval: 50 * time.Millisecond, BeforeMigrate: func(ctx context.Context) (Guard, error) {
			execSQL(t, pool, fmt.Sprintf(`SELECT pg_terminate_backend(pid) FROM pg_locks
				WHERE locktype = 'advisory' AND granted AND objsubid = 1 AND classid::bigint = %d AND objid::bigint = %d
				  AND database = (SELECT oid FROM pg_database WHERE datname = current_database())`,
				int64(uint64(migrationWrapperLockID)>>32), int64(uint64(migrationWrapperLockID)&0xffffffff)))
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(30 * time.Second):
				return nil, errors.New("the backup was not canceled")
			}
		}}
		err := migrateAtStartup(t.Context(), pool, opts, startupMigrations(pool, ""))
		if !errors.Is(err, ErrMigrationLockLost) {
			t.Fatalf("migrateAtStartup = %v, want ErrMigrationLockLost", err)
		}
		if tablePresent(t, pool, "legacy_2") {
			t.Error("migration 2 ran after the wrapper was lost")
		}
	})
	t.Run("guard during migrations", func(t *testing.T) {
		pool := startupTestDatabase(t)
		legacyInstall(t, pool, 1)
		guard := newTestGuard()
		opts := StartupOptions{BeforeMigrate: func(context.Context) (Guard, error) {
			time.AfterFunc(300*time.Millisecond, func() { close(guard.lost) })
			return guard, nil
		}}
		started := time.Now()
		err := migrateAtStartup(t.Context(), pool, opts, startupMigrations(pool, "SELECT pg_sleep(30);\n"))
		if !errors.Is(err, ErrMigrationLockLost) {
			t.Fatalf("migrateAtStartup = %v, want ErrMigrationLockLost", err)
		}
		if elapsed := time.Since(started); elapsed > 20*time.Second {
			t.Errorf("the migration ran on for %s after the guard was lost", elapsed)
		}
		if tablePresent(t, pool, "legacy_2") {
			t.Error("migration 2 committed after the guard was lost")
		}
		if !guard.released.Load() {
			t.Error("the guard was not released")
		}
	})
}

// Before file-order serving, moving an ordinary anchor refreshed the anchor
// alone. An upgrade must repair siblings that lost or gained the span even
// when there is no alternate numbering or unlisted episode.
func TestEpisodeSpanUpgradeDB(t *testing.T) {
	ctx := t.Context()
	pool := startupTestDatabase(t)
	p, err := newMigrationProvider(pool, migrations.FS, "sql")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()
	if _, err := p.UpTo(ctx, 20261228181333); err != nil {
		t.Fatal(err)
	}
	seedEpisodeSpans(t, pool)
	execSQL(t, pool, moveEpisodeAnchors)
	before := checkEpisodeSpanMoves(t, pool, 2000, 800)
	if _, err := p.UpTo(ctx, 20261229060507); err != nil {
		t.Fatal(err)
	}
	if checkEpisodeSpanMoves(t, pool, 800, 2000) != before {
		t.Error("migration rewrote a correct span")
	}
	var mismatches int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM episode_catalog_entries
		WHERE episode_id LIKE 'second%' AND file_sort_override IS DISTINCT FROM (max_bitrate=2000)`).Scan(&mismatches); err != nil || mismatches != 0 {
		t.Fatalf("wrong direct-file overrides: %d, err %v", mismatches, err)
	}
}

// The migration must let older writers finish and see their commits even
// under a repeatable read default. Moves made with the old triggers leave
// no repair markers.
func TestEpisodeSpanUpgradeDuringMoveDB(t *testing.T) {
	for _, tc := range []struct {
		name, isolation string
		relink          bool
	}{
		{"read committed", "read committed", false},
		{"repeatable read", "repeatable read", false},
		{"move then relink", "read committed", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool := startupTestDatabase(t)
			p, err := newMigrationProvider(pool, migrations.FS, "sql")
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = p.Close() }()
			// Apply the concurrent index migration first, or it waits for the
			// transaction this test holds open.
			if _, err := p.UpTo(t.Context(), 20261229043156); err != nil {
				t.Fatal(err)
			}
			seedEpisodeSpans(t, pool)
			if tc.relink {
				execSQL(t, pool, `INSERT INTO media_files(content_id,media_folder_id,file_path,bitrate)
					VALUES('show',1,'/late',500)`)
			}
			cfg := pool.Config()
			cfg.ConnConfig.RuntimeParams["default_transaction_isolation"] = tc.isolation
			migrator, err := pgxpool.NewWithConfig(t.Context(), cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer migrator.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			writer, err := pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = writer.Rollback(context.Background()) }()
			if _, err := writer.Exec(ctx, moveEpisodeAnchors); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() {
				done <- MigrateAtStartup(ctx, migrator, migrations.FS, "sql", StartupOptions{RequireAll: true})
			}()
			for {
				var blocked bool
				if err := writer.QueryRow(ctx, `SELECT EXISTS (
					SELECT FROM pg_locks WHERE relation='episodes'::regclass
					AND NOT granted AND pg_backend_pid()=ANY(pg_blocking_pids(pid)))`).Scan(&blocked); err != nil {
					t.Fatal(err)
				}
				if blocked {
					break
				}
				select {
				case err := <-done:
					t.Fatalf("migration ended before waiting for the move: %v", err)
				case <-time.After(10 * time.Millisecond):
				}
			}
			// Older numbering transactions move episodes before relinking
			// files. The migration must release any partial file locks.
			if tc.relink {
				tag, err := writer.Exec(ctx, `UPDATE media_files SET episode_id='anchor1' WHERE file_path='/late'`)
				if err != nil || tag.RowsAffected() != 1 {
					t.Fatalf("relink: %v, err %v", tag, err)
				}
			}
			if err := writer.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			if err := awaitStartup(t, done, "episode span upgrade"); err != nil {
				t.Fatal(err)
			}
			checkEpisodeSpanMoves(t, pool, 800, 2000)
			var pending int
			if err := pool.QueryRow(ctx, "SELECT count(*) FROM episode_catalog_span_reconcile").Scan(&pending); err != nil || pending != 0 {
				t.Fatalf("expected no pending repairs after upgrade, got %d, err %v", pending, err)
			}
		})
	}
}

const moveEpisodeAnchors = `UPDATE episodes SET episode_number=5-episode_number WHERE content_id IN ('anchor1','anchor2')`

func seedEpisodeSpans(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	execSQL(t, pool, `
		INSERT INTO media_folders(id,type,name,enabled) VALUES(1,'series','Shows',true);
		INSERT INTO media_items(content_id,type,title,status) VALUES('show','series','Show','matched');
		INSERT INTO media_item_libraries(content_id,media_folder_id) VALUES('show',1);
		INSERT INTO episodes(content_id,series_id,season_number,episode_number,title)
		SELECT 'anchor'||s,'show',s,CASE WHEN s=2 THEN 4 ELSE 1 END,'Anchor' FROM generate_series(1,3) s
		UNION ALL SELECT 'second'||s,'show',s,2,'Second' FROM generate_series(1,3) s;
		INSERT INTO episode_libraries(episode_id,media_folder_id) SELECT content_id,1 FROM episodes;
		INSERT INTO media_files(content_id,episode_id,media_folder_id,file_path,bitrate)
		SELECT 'show','second'||s,1,'/second'||s,800 FROM generate_series(1,3) s;
		INSERT INTO media_files(content_id,episode_id,media_folder_id,file_path,bitrate,multi_episode_start,multi_episode_end)
		SELECT 'show','anchor'||s,1,'/anchor'||s,2000,1,2 FROM generate_series(1,3) s`)
}

func checkEpisodeSpanMoves(t *testing.T, pool *pgxpool.Pool, lost, gained int) string {
	t.Helper()
	var unchanged string
	for i, want := range []struct{ cached, live int }{{lost, 800}, {gained, 2000}, {2000, 2000}} {
		id := fmt.Sprintf("second%d", i+1)
		var cached, live int
		if err := pool.QueryRow(t.Context(), `SELECT max_bitrate,xmin::text,
			(SELECT max(bitrate) FROM episode_serving_files(episode_id,media_folder_id))
			FROM episode_catalog_entries WHERE episode_id=$1`, id).Scan(&cached, &unchanged, &live); err != nil {
			t.Fatal(err)
		}
		if cached != want.cached || live != want.live {
			t.Errorf("%s: cached %d, live %d, want cached %d and live %d", id, cached, live, want.cached, want.live)
		}
	}
	return unchanged // The third season's span never moved.
}

// Upgrade the two real migrations in an isolated database. Holding a writer
// through startup must leave both pending, while holding an index build
// must leave just that version pending. The next startup finishes the work.
func TestBusyEpisodeSortStartupDB(t *testing.T) {
	ctx := t.Context()
	pool := startupTestDatabase(t)
	p, err := newMigrationProvider(pool, migrations.FS, "sql")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()
	if _, err := p.UpTo(ctx, 20261227083827); err != nil {
		t.Fatal(err)
	}
	t.Setenv(migrationTimeoutEnv, "5s")
	boot := func(lock string, want int64, opts StartupOptions) {
		t.Helper()
		if lock != "" {
			tx, err := pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(context.Background()) }()
			if _, err := tx.Exec(ctx, lock); err != nil {
				t.Fatal(err)
			}
		}
		if err := MigrateAtStartup(ctx, pool, migrations.FS, "sql", opts); err != nil {
			t.Fatal(err)
		}
		var got int64
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM goose_db_version
			WHERE is_applied AND version_id IN (20261228094857, 20261229182459)`).Scan(&got); err != nil || got != want {
			t.Fatalf("applied %d episode sort migrations, want %d, err = %v", got, want, err)
		}
	}
	// An entry writer defers the optional direct sort keys while allowing
	// the required migrations on media_files and media_items to finish.
	// Then exercise the file writer with only the sort pending.
	seedEpisodeSpans(t, pool)
	execSQL(t, pool, moveEpisodeAnchors)
	checkEpisodeSpanMoves(t, pool, 2000, 800)
	boot("LOCK episode_catalog_entries IN ROW EXCLUSIVE MODE", 0, StartupOptions{})
	checkEpisodeSpanMoves(t, pool, 800, 2000)
	const writer = "LOCK media_files IN ROW EXCLUSIVE MODE"
	boot(writer, 0, StartupOptions{})
	// On another busy boot, avoid a redundant pre-upgrade backup.
	boot(writer, 0, StartupOptions{BeforeMigrate: noBackupExpected(t)})
	boot("", 2, StartupOptions{})
	if _, err := p.ApplyVersion(ctx, 20261229182459, false); err != nil {
		t.Fatal(err)
	}
	boot("LOCK episode_catalog_entries IN SHARE UPDATE EXCLUSIVE MODE", 1, StartupOptions{})
	boot("", 2, StartupOptions{})
}
