package tasks

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/bookworks"
)

type upgradeFunc func(context.Context) error

func (upgradeFunc) Needed(context.Context) (bool, error) { return true, nil }

func (run upgradeFunc) Run(ctx context.Context, _ bool, _ func(int, int)) (bookworks.UpgradeResult, error) {
	return bookworks.UpgradeResult{}, run(ctx)
}

type noProgress struct{}

func (noProgress) Report(float64, string)        {}
func (noProgress) SetResultData(json.RawMessage) {}

// When PostgreSQL ends the session that holds the task's lock, another server
// can take the task over. This one must stop, not work beside it. The database
// ends the idle session after a second.
func TestLinkBookEditionsStopsWithoutItsLockDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.RuntimeParams["idle_session_timeout"] = "1s"
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	task := NewLinkBookEditionsTask(pool, upgradeFunc(func(ctx context.Context) error {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(20 * time.Second):
			return errors.New("the run went on without its lock")
		}
	}))
	if err := task.Execute(t.Context(), noProgress{}); err != nil {
		t.Fatal(err)
	}
}
