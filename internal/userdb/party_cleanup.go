package userdb

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// PartyCleaner keeps the PostgreSQL side of SQLite removals idempotent.
type PartyCleaner interface {
	PurgeProfile(context.Context, int, string) error
	RemoveHistoryItems(context.Context, int, string, []string, time.Time) error
}

// SQLite and PostgreSQL cannot share a commit. Save the intent in the local
// transaction, then acknowledge it only once PostgreSQL has committed. A NULL
// item list denotes profile deletion. The queue deliberately outlives profiles.
const partyCleanupSchema = `
CREATE TABLE IF NOT EXISTS watch_party_cleanup (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	profile_id TEXT NOT NULL,
	items TEXT,
	cutoff_ns INTEGER NOT NULL
);
`

type partyCleanup struct {
	sink    PartyCleaner
	wake    chan struct{}
	pending sync.Map
	cancel  context.CancelFunc
	stopped chan struct{}
}

// WithPartyCleanup starts recovery before this provider is shared with callers.
func (p *SQLiteProvider) WithPartyCleanup(ctx context.Context, sink PartyCleaner) *SQLiteProvider {
	run, cancel := context.WithCancel(ctx)
	q := &partyCleanup{sink: sink, wake: make(chan struct{}, 1), cancel: cancel, stopped: make(chan struct{})}
	p.cleanup = q
	go q.run(run, p.pool)
	return p
}

func (q *partyCleanup) schedule(user int) {
	q.pending.Store(user, true)
	select {
	case q.wake <- struct{}{}:
	default:
	}
}

// Scan the existing accounts once, without creating an account database
// for a login that has never used SQLite.
func (q *partyCleanup) discover(ctx context.Context, dir string) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		slog.WarnContext(ctx, "cannot list SQLite stores for party cleanup", "error", err)
		return false
	}
	for _, entry := range entries {
		name, ok := strings.CutSuffix(entry.Name(), ".db")
		id, err := strconv.Atoi(name)
		if ok && err == nil && id > 0 && entry.Type().IsRegular() && strconv.Itoa(id) == name {
			q.pending.Store(id, true)
		}
	}
	return true
}

func (q *partyCleanup) retry(ctx context.Context, pool *UserDBPool, id int) {
	q.pending.Delete(id)
	db, err := pool.Get(ctx, id)
	if err == nil {
		err = q.drain(ctx, id, db.DB, "")
	}
	if err != nil {
		q.pending.Store(id, true)
		if ctx.Err() == nil {
			slog.WarnContext(ctx, "watch party cleanup deferred", "user_id", id, "error", err)
		}
	}
}

// Once discovery finishes, only new work and failed deliveries enter the
// retry loop. No login or surviving profile is needed.
func (q *partyCleanup) run(ctx context.Context, pool *UserDBPool) {
	defer close(q.stopped)
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	discovered := false
	for {
		if !discovered {
			discovered = q.discover(ctx, pool.config.DataDir)
		}
		q.pending.Range(func(key, _ any) bool {
			if ctx.Err() != nil {
				return false
			}
			if id, ok := key.(int); ok {
				q.retry(ctx, pool, id)
			}
			return true
		})
		select {
		case <-ctx.Done():
			return
		case <-q.wake:
		case <-ticker.C:
		}
	}
}

// Read a single row and release SQLite before taking any PostgreSQL lock.
// A crash or a competing delivery can repeat the delete, never widen it.
func (q *partyCleanup) drain(ctx context.Context, user int, db *sql.DB, scope string) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	for {
		var id, cutoff int64
		var profile string
		var encoded *string
		err := db.QueryRowContext(ctx, `SELECT id,profile_id,items,cutoff_ns FROM watch_party_cleanup
			WHERE ?='' OR profile_id=? ORDER BY id LIMIT 1`, scope, scope).Scan(&id, &profile, &encoded, &cutoff)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if encoded == nil {
			err = q.sink.PurgeProfile(ctx, user, profile)
		} else {
			var items []string
			if err := json.Unmarshal([]byte(*encoded), &items); err != nil {
				return fmt.Errorf("read party cleanup items: %w", err)
			}
			err = q.sink.RemoveHistoryItems(ctx, user, profile, items, time.Unix(0, cutoff).UTC())
		}
		if err != nil {
			return err
		}
		if _, err = db.ExecContext(ctx, `DELETE FROM watch_party_cleanup WHERE id=?`, id); err != nil {
			return err
		}
	}
}

// FlushPartyHistory is also a read barrier for the private picker if the
// first delivery failed or the server restarted just after local commit.
func (s *SQLiteUserStore) FlushPartyHistory(ctx context.Context, profileID string) error {
	if s.cleanup == nil {
		return nil
	}
	return s.cleanup.drain(ctx, s.userID, s.db, profileID)
}

func (s *SQLiteUserStore) RemoveHistoryWithBookmarks(ctx context.Context, profileID string, mediaItemIDs, partyIDs []string, removedAt time.Time) error {
	if removedAt.IsZero() {
		removedAt = time.Now().UTC()
	}
	err := inHistoryCutoffTx(s.db, "remove history items", func(tx *sql.Tx) error {
		if err := removeHistoryItems(ctx, tx, profileID, mediaItemIDs, removedAt); err != nil {
			return err
		}
		if s.cleanup == nil || len(partyIDs) == 0 {
			return nil
		}
		items, err := json.Marshal(partyIDs)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO watch_party_cleanup(profile_id,items,cutoff_ns) VALUES(?,?,?)`, profileID, string(items), removedAt.UnixNano())
		return err
	})
	if err != nil {
		return err
	}
	if err := s.FlushPartyHistory(ctx, profileID); err != nil {
		s.cleanup.schedule(s.userID)
	}
	return nil
}
