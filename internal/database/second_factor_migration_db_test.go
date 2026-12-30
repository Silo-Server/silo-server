package database

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/migrations"
)

// Rolling two-step sign-in back would let its accounts in with a password
// alone, so the migration stays while an account uses it and goes once none
// does.
func TestSecondFactorMigrationKeepsEnrolledAccountsDB(t *testing.T) {
	const version = 20261230180138
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	name := fmt.Sprintf("silo_second_factor_migration_%d", time.Now().UnixNano())
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+pgx.Identifier{name}.Sanitize()); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if _, err := admin.Exec(context.Background(), "DROP DATABASE "+pgx.Identifier{name}.Sanitize()+" WITH (FORCE)"); err != nil {
			t.Error(err)
		}
	}()
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.Database = name
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	provider, err := newMigrationProvider(pool, migrations.FS, "sql")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = provider.Close() }()
	if _, err := provider.UpTo(ctx, version); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `WITH person AS (
			INSERT INTO users (username, email, password_hash, role, enabled) VALUES ('enrolled', 'enrolled@example.invalid', 'x', 'user', true) RETURNING id)
		INSERT INTO auth_second_factor_accounts (user_id, enrolled) SELECT id, true FROM person`); err != nil {
		t.Fatal(err)
	}
	if _, err := provider.ApplyVersion(ctx, version, false); err == nil || !strings.Contains(err.Error(), "silo auth second-factor reset") {
		t.Fatalf("rolling back with an enrolled account: %v, want a refusal that names the command", err)
	}
	var kept bool
	if err := pool.QueryRow(ctx, `SELECT enrolled FROM auth_second_factor_accounts`).Scan(&kept); err != nil || !kept {
		t.Fatalf("after the refusal: enrolled %v, %v", kept, err)
	}
	if _, err := pool.Exec(ctx, `UPDATE auth_second_factor_accounts SET enrolled = false`); err != nil {
		t.Fatal(err)
	}
	if _, err := provider.ApplyVersion(ctx, version, false); err != nil {
		t.Fatalf("rolling back with nobody enrolled: %v", err)
	}
	var left int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM pg_tables WHERE schemaname = 'public'
		AND (tablename LIKE 'auth_second_factor%' OR tablename IN ('auth_recovery_codes', 'auth_sign_in_challenges', 'auth_app_sign_ins'))`).Scan(&left); err != nil || left != 0 {
		t.Fatalf("%d tables left, %v", left, err)
	}
	if _, err := provider.ApplyVersion(ctx, version, true); err != nil {
		t.Fatalf("migrating up again: %v", err)
	}
}
