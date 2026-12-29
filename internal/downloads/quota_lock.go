package downloads

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// downloadQuotaLockClassID is the advisory-lock classid for per-user download
// quota serialization (arbitrary but stable; the second key is the user ID).
// Servers of every version must take the same key. PostgreSQL keeps two-integer
// keys apart from the bigint keys pglock takes, so pglock can't take this one.
const downloadQuotaLockClassID = 0x646c6f61 // "dloa"

// quotaLockPoll is the pause between tries of a quota lock another server
// holds. Each try opens a database session.
const quotaLockPoll = 100 * time.Millisecond

// quotaLockConnectTimeout bounds opening a quota lock's session, which holds
// one of the few places in quotaLocks.sessions meanwhile. A connect_timeout in
// DATABASE_URL replaces it.
const quotaLockConnectTimeout = 5 * time.Second

// quotaLocks admits this server's callers of WithUserQuotaLock.
type quotaLocks struct {
	// turns holds a one-element channel per user ID, so one caller per user
	// tries for the lock and that user's other starts wait in memory.
	turns sync.Map
	// sessions bounds the locks held at once, and so the database sessions
	// they add beside the pool and the pool connections their work uses.
	sessions chan struct{}
}

func newQuotaLocks(pool *pgxpool.Pool) *quotaLocks {
	limit := 1
	if pool != nil {
		limit = min(4, max(1, int(pool.Config().MaxConns)/4))
	}
	return &quotaLocks{sessions: make(chan struct{}, limit)}
}

// WithUserQuotaLock runs fn while holding a cross-node advisory lock for the
// user, serializing download quota check + row creation. Without it the
// check-then-insert pair races: concurrent creates can all observe free quota
// before any of them inserts a row. fn's own statements run through the pool
// and commit before the lock releases, so the next holder sees them.
//
// The lock takes no pool connection, since fn needs one: starts by as many
// users as the pool has connections would otherwise hold them all and wait for
// one more forever. A caller that waits holds no database connection at all.
func (r *Repository) WithUserQuotaLock(ctx context.Context, userID int, fn func(ctx context.Context) error) error {
	value, _ := r.quota.turns.LoadOrStore(userID, make(chan struct{}, 1))
	turn, ok := value.(chan struct{})
	if !ok {
		return fmt.Errorf("download quota turn has type %T", value)
	}
	select {
	case turn <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-turn }()

	for {
		ran, err := r.tryUserQuotaLock(ctx, userID, fn)
		if ran || err != nil {
			return err
		}
		select {
		case <-time.After(quotaLockPoll):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// tryUserQuotaLock is WithUserQuotaLock without the wait for another server:
// it reports false, without running fn, when one holds the lock.
func (r *Repository) tryUserQuotaLock(ctx context.Context, userID int, fn func(ctx context.Context) error) (bool, error) {
	select {
	case r.quota.sessions <- struct{}{}:
	case <-ctx.Done():
		return false, ctx.Err()
	}
	defer func() { <-r.quota.sessions }()
	config := r.pool.Config().ConnConfig
	if config.ConnectTimeout == 0 {
		config.ConnectTimeout = quotaLockConnectTimeout
	}
	return tryWithSessionLock(ctx, config, downloadQuotaLockClassID, userID, fn)
}

// tryWithSessionLock runs fn while a session of its own, opened with config,
// holds an advisory lock. fn runs its queries through the pool, which a held
// pooled connection could exhaust (database.max_connections may be 1). It
// returns false without running fn when another session holds the lock.
func tryWithSessionLock(ctx context.Context, config *pgx.ConnConfig, classID, objID int, fn func(context.Context) error) (bool, error) {
	session, err := pgx.ConnectConfig(ctx, config)
	if err != nil {
		return false, fmt.Errorf("opening advisory lock session: %w", err)
	}
	locked := false
	defer func() {
		releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		// Closing the session releases the lock, whatever state a canceled
		// caller left it in, but may return before PostgreSQL has. Unlock
		// first so that the next caller finds the lock free.
		if locked {
			if _, err := session.Exec(releaseCtx, `SELECT pg_advisory_unlock($1, $2)`, classID, objID); err != nil {
				slog.WarnContext(ctx, "releasing advisory lock failed; closing its session", "component", "downloads", "error", err)
			}
		}
		_ = session.Close(releaseCtx)
	}()
	// The session sits idle while fn runs. A server that ends idle sessions
	// would drop the lock with it.
	if err := session.QueryRow(ctx, `SELECT pg_try_advisory_lock($1, $2) FROM set_config('idle_session_timeout', '0', false)`, classID, objID).Scan(&locked); err != nil {
		return false, fmt.Errorf("taking advisory lock: %w", err)
	}
	if !locked {
		return false, nil
	}
	return true, fn(ctx)
}
