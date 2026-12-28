package planstore

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
)

// SessionLockCapacity reports how many AcquireSessionLock holders the
// underlying pool can sustain concurrently. Each holder pins one pooled
// connection for its advisory-lock transaction while issuing further store
// queries from the same pool, so the bound leaves at least half the pool free
// for those queries and for the rest of the application.
func (s *Postgres) SessionLockCapacity() int {
	if s == nil || s.db == nil {
		return 0
	}
	capacity := int(s.db.Config().MaxConns) / 2
	if capacity < 1 {
		capacity = 1
	}
	return capacity
}

func (s *Postgres) AcquireSessionLock(ctx context.Context, sessionID string) (func(), error) {
	release, _, err := s.sessionLock(ctx, `SELECT true FROM pg_advisory_xact_lock(hashtextextended($1, 0))`, sessionID)
	return release, err
}

// TryAcquireSessionLock is AcquireSessionLock for a caller that does not wait:
// ok is false, with nothing to release, while another holder has the lock.
func (s *Postgres) TryAcquireSessionLock(ctx context.Context, sessionID string) (release func(), ok bool, err error) {
	return s.sessionLock(ctx, `SELECT pg_try_advisory_xact_lock(hashtextextended($1, 0))`, sessionID)
}

// sessionLock takes a transaction advisory lock with query, which answers
// whether it got the lock, on a connection it pins until the release.
func (s *Postgres) sessionLock(ctx context.Context, query, sessionID string) (func(), bool, error) {
	conn, err := s.db.Acquire(ctx)
	if err != nil {
		return nil, false, err
	}
	tx, err := conn.Begin(ctx)
	if err != nil {
		conn.Release()
		return nil, false, err
	}
	release := func() {
		rollbackCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		err := tx.Rollback(rollbackCtx)
		cancel()
		if err != nil && !errors.Is(err, pgx.ErrTxClosed) {
			// Closing the physical connection is the fail-safe for an uncertain
			// rollback; PostgreSQL releases every transaction advisory lock when
			// the backend connection closes.
			closeCtx, closeCancel := context.WithTimeout(context.Background(), 2*time.Second)
			_ = conn.Conn().Close(closeCtx)
			closeCancel()
		}
		conn.Release()
	}
	var locked bool
	if err := tx.QueryRow(ctx, query, sessionID).Scan(&locked); err != nil || !locked {
		release()
		return nil, false, err
	}
	var once sync.Once
	return func() {
		once.Do(release)
	}, true, nil
}
