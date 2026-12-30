package database

import (
	"context"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/database/pglock"
)

// asksShare closes asked once the share looks for the mark. That is when marked
// work starts to wait for a place, if none is free.
type asksShare struct {
	context.Context //nolint:containedctx // Watches the lookups on the context it wraps.
	asked           func()
}

func (c asksShare) Value(key any) any {
	if key == (backgroundShareKey{}) {
		c.asked()
	}
	return c.Context.Value(key)
}

// A scan starts more workers than the pool has connections. They must leave
// some for requests, and every place they took must come back, also when a
// waiter gives up or a lock's session breaks: a lost place slows every later
// scan until a restart.
func TestBackgroundShareLeavesConnectionsForRequestsDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	const poolSize, share = 4, 3
	pool, err := NewPool(t.Context(), config.DatabaseConfig{URL: dsn, MaxConnections: poolSize})
	if err != nil {
		t.Fatalf("open pool: %v", err)
	}
	t.Cleanup(pool.Close)
	scan := WithBackgroundShare(t.Context())
	acquire := func(ctx context.Context, wait time.Duration) (*pgxpool.Conn, error) {
		ctx, cancel := context.WithTimeout(ctx, wait)
		defer cancel()
		conn, err := pool.Acquire(ctx)
		if err == nil {
			// Closing the pool waits for every connection, also after a failure.
			t.Cleanup(conn.Release)
		}
		return conn, err
	}

	// Each round breaks the session of a held lock, which must not cost a place.
	for round := range int64(share) {
		// Another key each time: the server can take a moment to drop the last.
		lock, locked, err := pglock.TryAcquire(scan, pool, 0x70676C6F636B0200+round)
		if err != nil || !locked {
			t.Fatalf("take lock: %t, %v", locked, err)
		}
		if err := lock.Conn().Conn().Close(t.Context()); err != nil {
			t.Fatalf("break the lock's session: %v", err)
		}
		if err := lock.Release(t.Context()); err == nil {
			t.Fatal("releasing a lock whose session broke reported no error")
		}
	}

	// Requests hold the whole pool, so the scan gets a place and no connection.
	var requests []*pgxpool.Conn
	for range poolSize {
		conn, err := acquire(t.Context(), 10*time.Second)
		if err != nil {
			t.Fatalf("requests got %d of %d connections: %v", len(requests), poolSize, err)
		}
		requests = append(requests, conn)
	}
	for range share {
		if _, err := acquire(scan, 10*time.Millisecond); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("scan on a full pool: %v, want a timeout", err)
		}
	}
	for _, conn := range requests {
		conn.Release()
	}

	for round := range 2 {
		var held []*pgxpool.Conn
		for range share {
			conn, err := acquire(scan, 10*time.Second)
			if err != nil {
				t.Fatalf("round %d: scan got %d of %d connections: %v", round, len(held), share, err)
			}
			held = append(held, conn)
		}
		if _, err := acquire(scan, 50*time.Millisecond); err == nil {
			t.Fatalf("round %d: scan took a connection beyond its share", round)
		} else if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("round %d: scan beyond its share: %v", round, err)
		}
		waiting, asked := make(chan error, 1), make(chan struct{})
		go func() {
			conn, err := acquire(asksShare{scan, sync.OnceFunc(func() { close(asked) })}, 10*time.Second)
			if err == nil {
				conn.Release()
			}
			waiting <- err
		}()
		<-asked
		request, err := acquire(t.Context(), 10*time.Second)
		if err != nil {
			t.Fatalf("round %d: request while a scan waits: %v", round, err)
		}
		request.Release()
		for _, conn := range held {
			conn.Release()
		}
		if err := <-waiting; err != nil {
			t.Fatalf("round %d: waiting scan got no returned connection: %v", round, err)
		}
	}
}
