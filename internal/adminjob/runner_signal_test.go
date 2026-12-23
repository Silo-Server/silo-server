package adminjob

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/database/workpoll"
)

// unreachablePool fails every connection and counts the attempts.
func unreachablePool(t *testing.T, attempts *atomic.Int32) *pgxpool.Pool {
	t.Helper()
	config, err := pgxpool.ParseConfig("postgres://unused@127.0.0.1/unused")
	if err != nil {
		t.Fatal(err)
	}
	config.BeforeConnect = func(context.Context, *pgx.ConnConfig) error {
		attempts.Add(1)
		return errors.New("the test has no database")
	}
	pool, err := pgxpool.NewWithConfig(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	return pool
}

// The runner looks for a job whenever its queue signals one. A poller that
// cannot reach the database signals every queue at its own pace.
func TestRunnerLooksForJobsOnItsSignal(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var polls, looks atomic.Int32
		pollerPool, jobsPool := unreachablePool(t, &polls), unreachablePool(t, &looks)
		defer pollerPool.Close()
		defer jobsPool.Close()
		ctx, stop := context.WithCancel(t.Context())
		defer stop()
		runner := NewRunner(NewRepository(jobsPool), nil, nil, nil, nil, nil, nil, nil, nil)
		runner.Start(workpoll.Start(ctx, pollerPool))
		defer runner.Stop()
		time.Sleep(time.Minute) //nolint:forbidigo // synctest's fake clock passes the start.
		synctest.Wait()
		looks.Store(0)
		time.Sleep(4 * time.Minute) //nolint:forbidigo // synctest's fake clock; shorter than the fallback.
		synctest.Wait()
		if looks.Load() == 0 {
			t.Fatal("the runner ignored its signal")
		}
	})
}
