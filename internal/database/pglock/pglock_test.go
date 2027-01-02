package pglock

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// pglockTestKey is outside the ranges any product code uses, so these tests
// cannot collide with a real lock in a shared test database.
const pglockTestKey int64 = 0x70676C6F636B01

func testPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	pool, err := pgxpool.New(context.Background(), dsn)
	if err != nil {
		t.Fatalf("connect test database: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func lockHeld(t *testing.T, pool *pgxpool.Pool, key int64) bool {
	t.Helper()
	var held bool
	err := pool.QueryRow(context.Background(), `
		SELECT EXISTS (
			SELECT 1 FROM pg_locks
			WHERE locktype = 'advisory'
				AND granted
				AND ((classid::bigint << 32) | objid::bigint) = $1
		)`, key).Scan(&held)
	if err != nil {
		t.Fatalf("inspect pg_locks: %v", err)
	}
	return held
}

// Shared session holders coexist and keep an exclusive try lock out. A
// holder whose session dies reports Held false, and releasing every holder
// frees the key.
func TestSharedSessionsExcludeOnlyExclusiveHolders(t *testing.T) {
	pool := testPool(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	first, err := AcquireSharedSession(ctx, pool, pglockTestKey)
	if err != nil {
		t.Fatalf("first AcquireSharedSession: %v", err)
	}
	defer func() { _ = first.Release(ctx) }()
	second, err := AcquireSharedSession(ctx, pool, pglockTestKey)
	if err != nil {
		t.Fatalf("second AcquireSharedSession: %v", err)
	}
	defer func() { _ = second.Release(ctx) }()
	if !first.Held(ctx) || !second.Held(ctx) {
		t.Fatal("Held = false for a fresh shared lock")
	}
	if exclusive, acquired, err := TryAcquireSession(ctx, pool, pglockTestKey); err != nil || acquired {
		_ = exclusive.Release(ctx)
		t.Fatalf("TryAcquireSession = (%v, %v) while shared holders remain, want not acquired", acquired, err)
	}

	var pid int
	if err := second.conn.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	// Without a timeout, pg_terminate_backend only signals the backend, so
	// pg_locks can still list its lock. With one it waits for the backend to
	// exit (PostgreSQL 14 and later) and reports whether it did.
	var ended bool
	if err := pool.QueryRow(ctx, `SELECT pg_terminate_backend($1, 10000)`, pid).Scan(&ended); err != nil {
		t.Fatal(err)
	}
	if !ended {
		t.Fatal("the second holder's backend did not exit within 10 s")
	}
	if second.Held(ctx) {
		t.Fatal("Held = true after the session died")
	}
	if !first.Held(ctx) {
		t.Fatal("the surviving holder lost its lock")
	}
	if err := first.Release(ctx); err != nil {
		t.Fatalf("Release: %v", err)
	}
	if lockHeld(t, pool, pglockTestKey) {
		t.Fatal("the key is still held after every holder released or died")
	}
}

func TestAdmissionConnConfigMinimal(t *testing.T) {
	poolCfg, err := pgxpool.ParseConfig("postgres://silo:secret@127.0.0.1:5432/silo")
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	poolCfg.ConnConfig.StatementCacheCapacity = 64
	poolCfg.ConnConfig.DescriptionCacheCapacity = 64
	poolCfg.ConnConfig.DefaultQueryExecMode = pgx.QueryExecModeCacheStatement
	afterConnectCalled := false
	poolCfg.AfterConnect = func(context.Context, *pgx.Conn) error {
		afterConnectCalled = true
		return nil
	}
	pool, err := pgxpool.NewWithConfig(t.Context(), poolCfg)
	if err != nil {
		t.Fatalf("NewWithConfig: %v", err)
	}
	t.Cleanup(pool.Close)

	got := admissionConnConfig(pool)
	if got.DefaultQueryExecMode != pgx.QueryExecModeSimpleProtocol {
		t.Errorf("DefaultQueryExecMode = %v, want QueryExecModeSimpleProtocol", got.DefaultQueryExecMode)
	}
	if got.StatementCacheCapacity != 0 {
		t.Errorf("StatementCacheCapacity = %d, want 0", got.StatementCacheCapacity)
	}
	if got.DescriptionCacheCapacity != 0 {
		t.Errorf("DescriptionCacheCapacity = %d, want 0", got.DescriptionCacheCapacity)
	}
	if pool.Config().ConnConfig.StatementCacheCapacity != 64 {
		t.Errorf("pool StatementCacheCapacity mutated to %d, want 64", pool.Config().ConnConfig.StatementCacheCapacity)
	}
	if pool.Config().ConnConfig.DescriptionCacheCapacity != 64 {
		t.Errorf("pool DescriptionCacheCapacity mutated to %d, want 64", pool.Config().ConnConfig.DescriptionCacheCapacity)
	}
	if pool.Config().ConnConfig.DefaultQueryExecMode != pgx.QueryExecModeCacheStatement {
		t.Errorf("pool DefaultQueryExecMode mutated to %v", pool.Config().ConnConfig.DefaultQueryExecMode)
	}
	if afterConnectCalled {
		t.Error("AfterConnect was unexpectedly called")
	}
}
