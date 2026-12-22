package webhooksync

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/database/pglock"
)

const (
	// itemLockWait bounds how long a delivery waits for its item's lock,
	// queueing for a slot behind other deliveries included. Applying a
	// delivery takes milliseconds.
	itemLockWait = 30 * time.Second
	// itemLockPoll and itemLockSessionPoll are the pauses between tries. A
	// try in a small pool opens a database session, so it is made less often.
	itemLockPoll        = 10 * time.Millisecond
	itemLockSessionPoll = 100 * time.Millisecond
	// itemLockSmallPool is the pool size below which a lock takes a session
	// of its own. Other long-held locks also pin pooled connections: a library
	// refresh can hold three. In a small pool a pinned item lock could then
	// leave the guarded work, and everything else, none.
	itemLockSmallPool = 8
)

var errItemLockBusy = errors.New("timed out waiting for other webhook deliveries to be applied")

// itemLocks serializes watch-state deliveries for one connection, external user and item
// across API nodes with PostgreSQL session advisory locks. The guarded work
// spans the item state in PostgreSQL and a user store that may be SQLite, so
// one transaction cannot cover it.
type itemLocks struct {
	pool *pgxpool.Pool
	// slots bounds the locks this node holds at once. Each pins a pooled
	// connection while its delivery's reads and writes need others.
	slots chan struct{}
	// ownSession gives each lock a session outside the pool instead.
	ownSession bool
	poll       time.Duration
	// limit bounds one wait for a lock, by itemLockWait outside tests.
	limit func(context.Context) (context.Context, context.CancelFunc)
}

func newItemLocks(pool *pgxpool.Pool) *itemLocks {
	l := &itemLocks{pool: pool, poll: itemLockPoll, limit: func(ctx context.Context) (context.Context, context.CancelFunc) {
		return context.WithTimeout(ctx, itemLockWait)
	}}
	slots := 1
	if pool != nil {
		maxConns := int(pool.Config().MaxConns)
		slots = min(4, max(1, maxConns/4))
		if maxConns < itemLockSmallPool {
			l.ownSession, l.poll = true, itemLockSessionPoll
		}
	}
	l.slots = make(chan struct{}, slots)
	return l
}

// lock waits for the item's lock and returns its release. A waiter holds no
// slot and no connection between tries, so deliveries for one busy item do not
// hold up others. PostgreSQL drops the lock of a node that died with its
// session.
func (l *itemLocks) lock(ctx context.Context, connectionID, externalUserID, externalItemID string) (func(), error) {
	key := itemLockKey(connectionID, externalUserID, externalItemID)
	waitCtx, cancel := l.limit(ctx)
	defer cancel()
	for {
		unlock, err := l.try(waitCtx, key)
		if unlock != nil {
			return unlock, nil
		}
		if err == nil {
			select {
			case <-time.After(l.poll):
				continue
			case <-waitCtx.Done():
				err = waitCtx.Err()
			}
		}
		if waitCtx.Err() != nil && ctx.Err() == nil {
			return nil, errItemLockBusy
		}
		return nil, fmt.Errorf("locking webhook item: %w", err)
	}
}

// try takes the lock without waiting for another holder. It returns a nil
// release when the lock is held elsewhere.
func (l *itemLocks) try(ctx context.Context, key int64) (func(), error) {
	select {
	case l.slots <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	freeSlot := func() { <-l.slots }

	var held interface{ Release(context.Context) error }
	var acquired bool
	var err error
	if l.ownSession {
		held, acquired, err = pglock.TryAcquireSession(ctx, l.pool, key)
	} else {
		held, acquired, err = pglock.TryAcquire(ctx, l.pool, key)
	}
	if err != nil || !acquired {
		freeSlot()
		return nil, err
	}
	return func() {
		defer freeSlot()
		if err := held.Release(ctx); err != nil {
			slog.WarnContext(ctx, "webhook sync: failed to release item lock", "component", "webhooksync", "error", err)
		}
	}, nil
}

// itemLockKey hashes the IDs, which hold no NUL byte (storableIDs), so two
// items cannot be spelled the same.
func itemLockKey(connectionID, externalUserID, externalItemID string) int64 {
	sum := sha256.Sum256([]byte("webhook_sync_item\x00" + connectionID + "\x00" + externalUserID + "\x00" + externalItemID))
	return int64(binary.BigEndian.Uint64(sum[:8])) //nolint:gosec // a hash; wrapping into the sign bit is fine for a lock key
}
