package database

import (
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/config"
)

// The spare connections of a burst close even while requests keep coming. The
// pool hands out the newest idle connection first, but each health check puts
// them back in reverse, so a spare one is used next. It stays open for good
// unless it reached the idle limit by the next check. The pool runs at a
// thirtieth of the default times: much less, and the half second pgxpool waits
// after closing connections would hide a check that comes too often.
func TestPoolClosesSpareConnectionsUnderASteadyLoadDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	poolConfig, err := parsePoolConfig(config.DatabaseConfig{URL: dsn, MaxConnections: 10})
	if err != nil {
		t.Fatal(err)
	}
	poolConfig.MaxConnIdleTime /= 30
	poolConfig.HealthCheckPeriod /= 30
	pool, err := pgxpool.NewWithConfig(t.Context(), poolConfig)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	use := func(n int) {
		t.Helper()
		held := make([]*pgxpool.Conn, n)
		for i := range held {
			if held[i], err = pool.Acquire(t.Context()); err != nil {
				t.Fatal(err)
			}
		}
		for _, conn := range held {
			conn.Release()
		}
	}

	const burst, steady = 10, 3
	use(burst)
	requests := time.NewTicker(5 * time.Millisecond)
	defer requests.Stop()
	deadline := time.After(15 * time.Second)
	for pool.Stat().TotalConns() > steady {
		select {
		case <-requests.C:
			use(steady)
		case <-deadline:
			t.Fatalf("%d connections still open under a load that uses %d", pool.Stat().TotalConns(), steady)
		}
	}
}
