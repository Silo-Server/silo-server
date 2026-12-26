package pglock

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// SessionLock is a session-level advisory lock held on a database session of
// its own, opened with a pool's configuration but outside the pool. Work that
// queries the pool while it holds the lock needs this: a lock pinning one of
// the pool's connections leaves a pool of database.max_connections=1 nothing
// for that work, and the work and every other query on the server wait on it
// forever. Closing the session releases the lock, whatever state a canceled
// caller left it in.
type SessionLock struct {
	conn   *pgx.Conn
	key    int64
	shared bool
	// pool and pid let Held ask the server about the session's backend, so
	// a client socket a network device dropped on its own does not count
	// as a lost lock while that backend still holds it.
	pool *pgxpool.Pool
	pid  int32
}

// TryAcquireSession opens a session outside pool and takes advisory lock key
// on it without blocking. Like TryAcquire, it reports acquired false (with a
// nil SessionLock and no error) when another session holds the lock or pool is
// nil. Opening the session is bounded by releaseTimeout.
//
// The caller owns the returned SessionLock and must call Release.
func TryAcquireSession(ctx context.Context, pool *pgxpool.Pool, key int64) (*SessionLock, bool, error) {
	if pool == nil {
		return nil, false, nil
	}
	connectCtx, cancel := context.WithTimeout(ctx, releaseTimeout)
	conn, err := pgx.ConnectConfig(connectCtx, pool.Config().ConnConfig.Copy())
	cancel()
	if err != nil {
		return nil, false, fmt.Errorf("opening session for advisory lock %d: %w", key, err)
	}
	lock := &SessionLock{conn: conn, key: key, pool: pool}
	var locked bool
	if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock($1), pg_backend_pid()`, key).Scan(&locked, &lock.pid); err != nil {
		// PostgreSQL may have granted the lock before the error; closing the
		// session releases it either way.
		_ = lock.close(ctx)
		return nil, false, fmt.Errorf("acquiring advisory lock %d: %w", key, err)
	}
	if !locked {
		_ = lock.close(ctx)
		return nil, false, nil
	}
	return lock, true, nil
}

// AcquireSharedSession opens a session outside pool and waits for advisory
// lock key in shared mode on it. Shared holders coexist; an exclusive try
// lock fails while any of them holds the key. Unlike TryAcquireSession it
// blocks until the lock is granted or ctx ends. pool must not be nil.
//
// The caller owns the returned SessionLock and must call Release.
func AcquireSharedSession(ctx context.Context, pool *pgxpool.Pool, key int64) (*SessionLock, error) {
	connectCtx, cancel := context.WithTimeout(ctx, releaseTimeout)
	conn, err := pgx.ConnectConfig(connectCtx, pool.Config().ConnConfig.Copy())
	cancel()
	if err != nil {
		return nil, fmt.Errorf("opening session for advisory lock %d: %w", key, err)
	}
	lock := &SessionLock{conn: conn, key: key, shared: true, pool: pool}
	// The server's own pid: a pooler in front of PostgreSQL hands the client
	// a made-up one.
	if err := conn.QueryRow(ctx, `SELECT pg_backend_pid() FROM (SELECT pg_advisory_lock_shared($1)) locked`, key).Scan(&lock.pid); err != nil {
		_ = lock.close(ctx)
		return nil, fmt.Errorf("acquiring shared advisory lock %d: %w", key, err)
	}
	return lock, nil
}

// Held reports whether the session's backend still holds the lock. A backend
// that ended (a restart, an idle timeout, a terminated session) released it
// without telling the holder. The check runs through the pool, so it also
// fails when the database cannot be reached.
func (l *SessionLock) Held(ctx context.Context) bool {
	if l == nil || l.conn == nil || l.pool == nil {
		return false
	}
	mode := "ExclusiveLock"
	if l.shared {
		mode = "ShareLock"
	}
	var held bool
	err := l.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_locks
		WHERE locktype = 'advisory' AND pid = $1 AND granted AND mode = $2
			AND ((classid::bigint << 32) | objid::bigint) = $3)`, l.pid, mode, l.key).Scan(&held)
	return err == nil && held
}

// Watch returns a context that ends when ctx does or when the session does, and
// with it the lock: PostgreSQL closed it, or the server is gone. The caller must
// call stop before it uses the lock again, Release included.
func (l *SessionLock) Watch(ctx context.Context) (watched context.Context, stop func()) {
	watched, cancel := context.WithCancel(ctx)
	waiting, stopWaiting := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			// The session listens to nothing, so only its end returns here.
			if _, err := l.conn.WaitForNotification(waiting); err != nil {
				cancel()
				return
			}
		}
	}()
	return watched, func() {
		stopWaiting()
		<-done
		cancel()
	}
}

// Release unlocks the key and then closes the session. Unlocking first means
// another server trying the lock right after finds it free: closing the socket
// returns before PostgreSQL has ended the backend. A second call is a no-op.
func (l *SessionLock) Release(ctx context.Context) error {
	if l == nil || l.conn == nil {
		return nil
	}
	unlockCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), releaseTimeout)
	unlock := `SELECT pg_advisory_unlock($1)`
	if l.shared {
		unlock = `SELECT pg_advisory_unlock_shared($1)`
	}
	var unlocked bool
	unlockErr := l.conn.QueryRow(unlockCtx, unlock, l.key).Scan(&unlocked)
	cancel()
	if unlockErr == nil && !unlocked {
		unlockErr = errors.New("lock was not held")
	}
	if unlockErr != nil {
		unlockErr = fmt.Errorf("releasing advisory lock %d: %w", l.key, unlockErr)
	}
	return errors.Join(unlockErr, l.close(ctx))
}

// Check reports whether the session holding the lock is still open. A
// session that cannot answer is closed, which releases the lock, and Check
// says it is lost.
func (l *SessionLock) Check(ctx context.Context) error {
	if l == nil || l.conn == nil {
		return errors.New("checking advisory lock: no session holds a lock")
	}
	if _, err := l.conn.Exec(ctx, `SELECT 1`); err != nil {
		_ = l.close(ctx)
		return fmt.Errorf("checking advisory lock session: %w", err)
	}
	return nil
}

func (l *SessionLock) close(ctx context.Context) error {
	conn := l.conn
	l.conn = nil
	closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), releaseTimeout)
	defer cancel()
	if err := conn.Close(closeCtx); err != nil {
		return fmt.Errorf("closing session for advisory lock %d: %w", l.key, err)
	}
	return nil
}
