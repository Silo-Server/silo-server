package handlers

import (
	"os"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

// TestLogLevelCountsDB pins what the dashboard counts: errors and warnings of
// the last 24 hours, each on their own, and nothing else in the log.
func TestLogLevelCountsDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	pool, err := pgxpool.New(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	h := &AdminHandler{pool: pool}

	const component = "log-level-counts-test"
	before := h.logLevelCounts24h(t.Context())
	if _, err := pool.Exec(t.Context(), `
		INSERT INTO operational_logs ("timestamp", level, component, message)
		VALUES (now(), 'error', $1, 'm'),
		       (now(), 'error', $1, 'm'),
		       (now(), 'warn', $1, 'm'),
		       (now(), 'info', $1, 'm'),
		       (now(), 'debug', $1, 'm'),
		       (now() - interval '25 hours', 'error', $1, 'm'),
		       (now() - interval '25 hours', 'warn', $1, 'm')`, component); err != nil {
		t.Fatal(err)
	}
	after := h.logLevelCounts24h(t.Context())
	if _, err := pool.Exec(t.Context(), `DELETE FROM operational_logs WHERE component = $1`, component); err != nil {
		t.Error(err)
	}
	if errors, warnings := after[0]-before[0], after[1]-before[1]; errors != 2 || warnings != 1 {
		t.Fatalf("counted %d errors and %d warnings, want 2 and 1", errors, warnings)
	}
}
