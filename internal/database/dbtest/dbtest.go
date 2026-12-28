// Package dbtest gives a database test a database of its own, for a test
// whose assertions read the whole database (a task over every live channel,
// a limit on all channels, server-wide settings) and so would move with
// what tests of other packages write meanwhile into a shared one.
package dbtest

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/database"
	"github.com/Silo-Server/silo-server/migrations"
)

var created atomic.Int64

// Own creates a database on the server SILO_TEST_DATABASE_URL names,
// migrated, dropped when the test ends, and returns its address. The test is
// skipped when SILO_TEST_DATABASE_URL is not set, as every database test is.
func Own(t testing.TB) string {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("connect test database: %v", err)
	}
	defer admin.Close()
	name := fmt.Sprintf("silo_own_%d_%d_%d", os.Getpid(), time.Now().UnixNano(), created.Add(1))
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+pgx.Identifier{name}.Sanitize()); err != nil {
		t.Fatalf("create database: %v", err)
	}
	t.Cleanup(func() {
		admin, err := pgxpool.New(context.Background(), dsn)
		if err != nil {
			return
		}
		defer admin.Close()
		_, _ = admin.Exec(context.Background(), "DROP DATABASE IF EXISTS "+pgx.Identifier{name}.Sanitize()+" WITH (FORCE)")
	})
	address, err := url.Parse(dsn)
	if err != nil {
		t.Fatalf("SILO_TEST_DATABASE_URL: %v", err)
	}
	address.Path = "/" + name
	pool, err := pgxpool.New(ctx, address.String())
	if err != nil {
		t.Fatalf("connect own database: %v", err)
	}
	defer pool.Close()
	if err := database.RunMigrations(ctx, pool, migrations.FS, "sql"); err != nil {
		t.Fatalf("migrate own database: %v", err)
	}
	return address.String()
}
