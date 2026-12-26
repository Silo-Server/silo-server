package worker

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// newUndialedPool returns a pool whose connection attempts run onConnect, if
// set, and then fail before dialing.
func newUndialedPool(t *testing.T, onConnect func()) *pgxpool.Pool {
	t.Helper()
	config, err := pgxpool.ParseConfig("postgres://test@localhost/test")
	if err != nil {
		t.Fatal(err)
	}
	config.BeforeConnect = func(context.Context, *pgx.ConnConfig) error {
		if onConnect != nil {
			onConnect()
		}
		return errors.New("test pool never dials")
	}
	pool, err := pgxpool.NewWithConfig(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// Stop returns only once the beat in flight is over, so shutdown cannot remove
// this node's row and then have that beat write it back (#5861).
func TestHeartbeatStopDrainsBeatInFlight(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started, release := make(chan struct{}), make(chan struct{})
		pool := newUndialedPool(t, func() {
			close(started)
			<-release
		})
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
			t.Error("Stop returned before the heartbeat in flight finished")
		default:
		}
		close(release)
		<-stopped
	})
}
