package worker

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestHeartbeatStopDrainsInitialBeat(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started := make(chan struct{})
		release := make(chan struct{})
		config, err := pgxpool.ParseConfig("postgres://test@localhost/test")
		if err != nil {
			t.Fatal(err)
		}
		config.BeforeConnect = func(context.Context, *pgx.ConnConfig) error {
			close(started)
			<-release
			return errors.New("test connection blocked before dial")
		}
		pool, err := pgxpool.NewWithConfig(t.Context(), config)
		if err != nil {
			t.Fatal(err)
		}
		defer pool.Close()
		writer := NewHeartbeatWriter(pool, "test-node", "api", "")
		writer.Start()
		<-started

		stopped := make(chan struct{})
		go func() {
			writer.Stop()
			close(stopped)
		}()
		synctest.Wait()
		select {
		case <-stopped:
			t.Error("Stop returned before the initial heartbeat finished")
		default:
		}

		close(release)
		<-stopped
	})
}
