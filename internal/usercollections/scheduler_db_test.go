package usercollections

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/userstore"
)

// countingStores counts the syncs that open a user's store, and fails them.
type countingStores struct {
	userstore.UserStoreProvider
	calls int
}

func (s *countingStores) ForUser(context.Context, int) (userstore.UserStore, error) {
	s.calls++
	return nil, errors.New("store unavailable")
}

func TestSchedulerPausesScheduleThatNeverRunsDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	id := uuid.NewString()
	var userID int
	if err := pool.QueryRow(ctx, `INSERT INTO users (username, password_hash, role) VALUES ($1, '', 'user') RETURNING id`, id).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM user_personal_collections WHERE id = $1`, id)
		_, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, userID)
	})
	const never = "0 0 31 2 *"
	if _, err := pool.Exec(ctx, `
		INSERT INTO user_personal_collections (id, user_id, profile_id, name, sync_schedule, next_sync_at)
		VALUES ($1, $2, $1, $1, $3, '0001-01-01 00:05:00+00')`, id, userID, never); err != nil {
		t.Fatal(err)
	}
	stored := func() (schedule string, next *time.Time) {
		t.Helper()
		if err := pool.QueryRow(ctx, `SELECT sync_schedule, next_sync_at FROM user_personal_collections WHERE id = $1`, id).Scan(&schedule, &next); err != nil {
			t.Fatal(err)
		}
		return schedule, next
	}
	stores := &countingStores{}
	logger := slog.New(slog.DiscardHandler)
	scheduler := NewScheduler(pool, NewService(stores, nil, nil, nil, nil, logger), logger)

	if _, err := scheduler.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if schedule, next := stored(); stores.calls != 0 || schedule != never || next != nil {
		t.Fatalf("after a poll: %d syncs, schedule %q, next sync %v; want none, the same schedule and no next sync", stores.calls, schedule, next)
	}

	// A pause decided before the owner picked another schedule changes nothing.
	if _, err := pool.Exec(ctx, `UPDATE user_personal_collections SET sync_schedule = '30 4 * * *', next_sync_at = NOW() - interval '1 minute' WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
	if paused, err := scheduler.pause(ctx, dueCollection{UserID: userID, CollectionID: id, Schedule: never}); err != nil || paused {
		t.Fatalf("pause after a repair = %v, %v; want false", paused, err)
	}
	if _, err := scheduler.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if _, next := stored(); stores.calls != 1 || next == nil {
		t.Fatalf("after the repair: %d syncs, next sync %v; want one sync and a next run", stores.calls, next)
	}
}
