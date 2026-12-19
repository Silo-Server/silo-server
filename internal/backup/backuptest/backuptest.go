// Package backuptest gives a database test that runs pg_dump or pg_restore a
// database of its own.
//
// pg_dump reads every schema of the database it dumps, and other packages'
// tests create and drop schemas in the shared SILO_TEST_DATABASE_URL database
// while they run: a schema dropped between pg_dump's catalog read and its
// table locks fails the dump. A test that dumps or restores therefore runs on
// a private copy of a migrated template database. Tests that only read and
// write rows stay on the shared database.
package backuptest

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/database"
	"github.com/Silo-Server/silo-server/internal/database/pgurl"
	"github.com/Silo-Server/silo-server/migrations"
)

const (
	dbpinsTemplateURLEnv = "DBPINS_TEST_TEMPLATE_URL"
	dbpinsRunEnv         = "DBPINS_TEST_RUN"
)

// The template is migrated once per test binary (or copied from the run's
// already-migrated dbpins template) and copied for each test.
var (
	templateOnce   sync.Once
	templateName   string
	errTemplate    error
	templateCopyMu sync.Mutex
)

// Database creates a migrated database for the test alone, on the server
// SILO_TEST_DATABASE_URL names, and returns a pool on it and its URL. The
// database is dropped, its connections terminated, when the test ends. It
// skips the test when SILO_TEST_DATABASE_URL is not set. A package that calls
// it runs its tests through Main.
func Database(t testing.TB) (*pgxpool.Pool, string) {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	templateOnce.Do(func() { templateName, errTemplate = createTemplate(dsn) })
	if errTemplate != nil {
		t.Fatalf("migrated template database: %v", errTemplate)
	}
	name, err := uniqueName("silo_backuptest_")
	if err != nil {
		t.Fatal(err)
	}
	templateCopyMu.Lock()
	err = createDatabaseFromTemplate(t.Context(), dsn, name, templateName)
	templateCopyMu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := dropDatabase(dsn, name); err != nil {
			t.Errorf("dropping the test database: %v", err)
		}
	})
	dbURL, err := withDatabase(dsn, name)
	if err != nil {
		t.Fatal(err)
	}
	pool, err := pgxpool.New(t.Context(), dbURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool, dbURL
}

// Main runs a package's tests, then the cleanups, then drops the template
// database Database copies.
func Main(m *testing.M, cleanups ...func()) {
	code := m.Run()
	for _, cleanup := range cleanups {
		cleanup()
	}
	if templateName != "" {
		if err := dropDatabase(os.Getenv("SILO_TEST_DATABASE_URL"), templateName); err != nil {
			fmt.Fprintf(os.Stderr, "backuptest: dropping the template database: %v\n", err)
		}
	}
	os.Exit(code)
}

// createTemplate creates a database and runs the repository's migrations into
// it as `silo --migrate-only` does. Under dbpins, it copies the run's already-
// migrated template database instead of re-running every migration. No
// connection stays open on it, so it can be copied.
func createTemplate(dsn string) (name string, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	if tmplURL, run := os.Getenv(dbpinsTemplateURLEnv), os.Getenv(dbpinsRunEnv); tmplURL != "" && run != "" {
		if cloned, ok, cloneErr := cloneDBPinsTemplate(ctx, dsn, tmplURL, run); ok {
			return cloned, cloneErr
		}
	}
	if name, err = uniqueName("silo_backuptest_template_"); err != nil {
		return "", err
	}
	if err := adminExec(ctx, dsn, "CREATE DATABASE "+ident(name)); err != nil {
		return "", err
	}
	defer func() {
		if err != nil {
			_ = dropDatabase(dsn, name)
		}
	}()
	dbURL, err := withDatabase(dsn, name)
	if err != nil {
		return "", err
	}
	pool, err := database.NewPool(ctx, config.DatabaseConfig{URL: dbURL, MaxConnections: 4})
	if err != nil {
		return "", err
	}
	defer database.ClosePool(pool)
	if err := database.MigrateOnly(ctx, pool, migrations.FS, "sql"); err != nil {
		return "", fmt.Errorf("migrating: %w", err)
	}
	return name, nil
}

func cloneDBPinsTemplate(ctx context.Context, dsn, tmplURL, run string) (string, bool, error) {
	maintURL, tmplDB, ok := resolveDBPinsTemplate(dsn, tmplURL)
	if !ok {
		return "", false, nil
	}
	name, err := uniqueName("dbpins_" + run + "_bt_")
	if err != nil {
		return "", true, err
	}
	if err := createDatabaseFromTemplate(ctx, maintURL, name, tmplDB); err != nil {
		return "", true, err
	}
	return name, true, nil
}

func resolveDBPinsTemplate(dsn, tmplURL string) (maintURL, tmplDB string, ok bool) {
	dsnCfg, err := pgconn.ParseConfig(dsn)
	if err != nil {
		return "", "", false
	}
	tmplCfg, err := pgconn.ParseConfig(tmplURL)
	if err != nil || tmplCfg.Database == "" || tmplCfg.Database == "postgres" {
		return "", "", false
	}
	if normalizeLoopback(dsnCfg.Host) != normalizeLoopback(tmplCfg.Host) || dsnCfg.Port != tmplCfg.Port {
		return "", "", false
	}
	maint, err := withDatabase(tmplURL, "postgres")
	if err != nil {
		return "", "", false
	}
	return maint, tmplCfg.Database, true
}

func normalizeLoopback(host string) string {
	switch host {
	case "localhost", "127.0.0.1", "::1":
		return "localhost"
	default:
		return host
	}
}

// createDatabaseFromTemplate serializes concurrent CREATE DATABASE ... TEMPLATE
// calls on the same template across processes with a session advisory lock, and
// still retries briefly on PostgreSQL SQLSTATE 55006 (object_in_use) if another
// session briefly touches the template.
func createDatabaseFromTemplate(ctx context.Context, adminDSN, name, template string) error {
	conn, err := pgx.Connect(ctx, adminDSN)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close(context.Background()) }()
	if _, err := conn.Exec(ctx, "SELECT pg_advisory_lock(hashtext($1)::bigint)", template); err != nil {
		return err
	}
	sql := "CREATE DATABASE " + ident(name) + " TEMPLATE " + ident(template)
	const maxAttempts = 40
	for attempt := range maxAttempts {
		_, err := conn.Exec(ctx, sql)
		if err == nil {
			return nil
		}
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "55006" || attempt == maxAttempts-1 {
			return err
		}
		timer := time.NewTimer(50 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
	return nil
}

// dropDatabase drops a database, terminating the connections still open on it.
func dropDatabase(dsn, name string) error {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	return adminExec(ctx, dsn, "DROP DATABASE IF EXISTS "+ident(name)+" WITH (FORCE)")
}

// adminExec runs a statement on a connection of its own to the shared
// database: CREATE and DROP DATABASE cannot run in a transaction.
func adminExec(ctx context.Context, dsn, sql string) error {
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close(context.Background()) }()
	_, err = conn.Exec(ctx, sql)
	return err
}

// withDatabase is dsn naming another database on the same server, dropping any
// dbname or database query parameter that would override the URL path.
func withDatabase(dsn, name string) (string, error) {
	if !strings.Contains(dsn, "://") {
		return dsn + " dbname=" + name, nil
	}
	u, err := url.Parse(dsn)
	if err != nil {
		return "", fmt.Errorf("parsing SILO_TEST_DATABASE_URL: %w", err)
	}
	query := pgurl.Query(u)
	query.Del("dbname")
	query.Del("database")
	u.RawQuery = pgurl.Encode(query)
	u.Path, u.RawPath = "/"+name, ""
	return u.String(), nil
}

func ident(name string) string { return pgx.Identifier{name}.Sanitize() }

func uniqueName(prefix string) (string, error) {
	b := make([]byte, 6)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return prefix + hex.EncodeToString(b), nil
}
