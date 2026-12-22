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
	// Not poolConfig's own values, which the test database's URL may set.
	poolConfig.MaxConnIdleTime = defaultPoolMaxConnIdleTime / 30
	poolConfig.HealthCheckPeriod = defaultPoolHealthCheckPeriod / 30
	poolConfig.MaxConnLifetime = time.Hour
	poolConfig.MinConns, poolConfig.MinIdleConns = 0, 0
	pool, err := pgxpool.NewWithConfig(t.Context(), poolConfig)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	use := func(n int) {
		t.Helper()
		var held []*pgxpool.Conn
		defer func() {
			for _, conn := range held {
				conn.Release()
			}
		}()
		for range n {
			conn, err := pool.Acquire(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			held = append(held, conn)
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
