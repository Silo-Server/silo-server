package chapterthumbs

import (
	"os"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

func chapterReplicaTestPool(t *testing.T, maxConns int32) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	// Both one- and two-connection pools admit one chapter session. Keep the
	// test independent of the CPU-derived pgxpool default used on CI runners.
	cfg.MaxConns = maxConns
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}
