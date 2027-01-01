package pgstore

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/userstore"
)

// A profile delete and a playback stop of that profile never deadlock while
// the profile's history lock is held, whichever arrives first: each locks the
// profile row before it waits for that lock, so the second one waits for the
// first one's row.
func TestPostgresDeleteProfileDuringPlaybackStopDB(t *testing.T) {
	pool := testPool(t)
	for _, tc := range []struct {
		name      string
		stopFirst bool
	}{
		{name: "delete arrives first"},
		{name: "stop arrives first", stopFirst: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			userID := seedTestUser(t, pool, "conf-deletestop")
			for _, id := range []string{"main", "viewer"} {
				if err := newStore(pool, userID).CreateProfile(ctx, userstore.Profile{ID: id, Name: id}); err != nil {
					t.Fatalf("CreateProfile %s: %v", id, err)
				}
			}
			holding, err := pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = holding.Rollback(context.Background()) }()
			if err := userstore.LockImportedHistory(ctx, holding, userID, "viewer"); err != nil {
				t.Fatal(err)
			}
			var holder int32
			if err := holding.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&holder); err != nil {
				t.Fatal(err)
			}

			deleter, deleterBackend := storeOnOwnBackend(t, pool, userID)
			stopper, stopperBackend := storeOnOwnBackend(t, pool, userID)
			deletion := &blockedCall{name: "delete", backend: deleterBackend, done: make(chan error, 1), call: func() error {
				_, err := deleter.DeleteProfile(ctx, "viewer")
				return err
			}}
			stop := &blockedCall{name: "stop", backend: stopperBackend, done: make(chan error, 1), call: func() error {
				_, _, err := stopper.CommitPlaybackStop(ctx, userstore.PlaybackStopWrite{
					Entry: userstore.WatchHistoryEntry{
						ID: uuid.NewString(), ProfileID: "viewer", MediaItemID: "movie",
						DurationSeconds: 6000, Completed: true, Source: userstore.WatchHistorySourcePlayback,
					},
					ReplayUntil: time.Now().Add(time.Hour), PositionSeconds: 5900,
				})
				return err
			}}
			first, second := deletion, stop
			if tc.stopFirst {
				first, second = stop, deletion
			}

			go func() { first.done <- first.call() }()
			if event := awaitLockWait(t, ctx, pool, first, holder); event != "" && event != "advisory" {
				t.Errorf("%s waits for a %s lock, not for the history lock", first.name, event)
			}
			go func() { second.done <- second.call() }()
			if event := awaitLockWait(t, ctx, pool, second, first.backend); event == "advisory" {
				t.Errorf("%s waits for the history lock, not for the profile row %s holds", second.name, first.name)
			}
			if err := holding.Rollback(ctx); err != nil {
				t.Fatal(err)
			}
			deleteErr, stopErr := <-deletion.done, <-stop.done

			if deleteErr != nil {
				t.Errorf("delete: %v", deleteErr)
			}
			if tc.stopFirst {
				if stopErr != nil {
					t.Errorf("stop: %v", stopErr)
				}
				return
			}
			// The delete committed first, so the stop's profile is gone.
			var pgErr *pgconn.PgError
			if !errors.As(stopErr, &pgErr) || pgErr.Code != "23503" {
				t.Errorf("stop = %v, want a foreign key violation", stopErr)
			}
		})
	}
}

// blockedCall is a store call expected to wait for a lock on backend.
type blockedCall struct {
	name    string
	backend int32
	call    func() error
	done    chan error
}

// storeOnOwnBackend is a store on a connection of its own, and that
// connection's backend.
func storeOnOwnBackend(t *testing.T, pool *pgxpool.Pool, userID int) (*PostgresUserStore, int32) {
	t.Helper()
	config := pool.Config()
	config.MaxConns = 1
	own, err := pgxpool.NewWithConfig(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(own.Close)
	var backend int32
	if err := own.QueryRow(t.Context(), `SELECT pg_backend_pid()`).Scan(&backend); err != nil {
		t.Fatal(err)
	}
	return newStore(own, userID), backend
}

// awaitLockWait waits until call waits on a lock that blocker holds or is
// queued for ahead of it, and returns the kind of lock. It fails the test and
// returns "" if the call returns instead.
func awaitLockWait(t *testing.T, ctx context.Context, pool *pgxpool.Pool, call *blockedCall, blocker int32) string {
	t.Helper()
	for {
		select {
		case err := <-call.done:
			call.done <- err
			t.Errorf("%s returned without waiting, err %v", call.name, err)
			return ""
		default:
		}
		var event string
		err := pool.QueryRow(ctx, `SELECT wait_event FROM pg_stat_activity
			WHERE pid = $1 AND wait_event_type = 'Lock' AND $2::integer = ANY(pg_blocking_pids(pid))`,
			call.backend, blocker).Scan(&event)
		if err == nil {
			return event
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			t.Errorf("read what blocks %s: %v", call.name, err)
			return ""
		}
	}
}
