package session

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/serversettings"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// TestCurrentInsideATransactionReturnsAtOnceDB: the lineup asks whether live
// channels are offered inside a transaction it holds open. On a pool of one
// connection, a Current that read the table would wait for a connection
// that transaction holds; it answers from memory at once instead.
func TestCurrentInsideATransactionReturnsAtOnceDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	config, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	config.MaxConns = 1
	pool, err := pgxpool.NewWithConfig(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	settings := NewSettings(tv.NewSettingsReader(serversettings.NewServerSettingsRepo(pool)).Settings, time.Millisecond)
	if _, err := settings.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	time.Sleep(5 * time.Millisecond) //nolint:forbidigo // lets the kept value pass its age
	tx, err := pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	start := time.Now()
	settings.LiveEnabled(t.Context())
	if took := time.Since(start); took > 100*time.Millisecond {
		t.Errorf("Current inside an open transaction on a one-connection pool took %v", took)
	}
}
