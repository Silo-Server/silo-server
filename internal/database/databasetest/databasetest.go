// Package databasetest gives a test a migrated database of its own, for state
// that is server wide: a setting changed in the shared SILO_TEST_DATABASE_URL
// database reaches the tests other packages run at the same time.
package databasetest

import (
	"context"
	"os"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/database"
	"github.com/Silo-Server/silo-server/migrations"
)

// New creates an empty database next to SILO_TEST_DATABASE_URL, applies every
// migration and drops it when the test ends. Migrating takes a few seconds, so
// share one between subtests.
func New(t *testing.T) *pgxpool.Pool {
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
	name := "silo_test_" + uuid.NewString()
	quoted := pgx.Identifier{name}.Sanitize()
	if _, err := admin.Exec(t.Context(), "CREATE DATABASE "+quoted); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := admin.Exec(context.Background(), "DROP DATABASE "+quoted+" WITH (FORCE)"); err != nil {
			t.Error(err)
		}
	})
	config := admin.Config()
	config.ConnConfig.Database = name
	// Tests hold several connections at once for advisory locks.
	config.MaxConns = 24
	pool, err := pgxpool.NewWithConfig(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if err := database.MigrateOnly(t.Context(), pool, migrations.FS, "sql"); err != nil {
		t.Fatal(err)
	}
	return pool
}
