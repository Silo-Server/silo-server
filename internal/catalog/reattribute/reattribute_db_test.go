package reattribute

import (
	"context"
	"fmt"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type testEnv struct {
	pool      *pgxpool.Pool
	userID    int
	profileID string
	suffix    int64
}

func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("connect test database: %v", err)
	}
	t.Cleanup(pool.Close)

	suffix := time.Now().UnixNano()
	var userID int
	if err := pool.QueryRow(ctx,
		`INSERT INTO users (username, role) VALUES ($1, 'user') RETURNING id`,
		fmt.Sprintf("reattr-user-%d", suffix),
	).Scan(&userID); err != nil {
		t.Fatalf("seed user: %v", err)
	}
	env := &testEnv{
		pool:      pool,
		userID:    userID,
		profileID: fmt.Sprintf("00000000-0000-4000-8000-%012d", suffix%1_000_000_000_000),
		suffix:    suffix,
	}
	t.Cleanup(func() {
		for _, table := range []string{
			"admin_playback_history", "user_downloads", "downloads", "user_watch_history",
			"user_watch_progress", "user_favorites", "user_watchlist", "user_ratings",
			"user_audio_preferences", "user_subtitle_preferences", "user_series_playback_preferences",
			"user_home_item_dismissals",
		} {
			_, _ = pool.Exec(ctx, `DELETE FROM `+table+` WHERE user_id = $1`, userID)
		}
		_, _ = pool.Exec(ctx, `DELETE FROM users WHERE id = $1`, userID)
	})
	return env
}

// A split moves only refused starts for the selected file. A later merge
// must also move the remaining refusals, even without playback history.
func TestMoveStartRefusalsDB(t *testing.T) {
	env := newTestEnv(t)
	ctx := t.Context()
	tx, err := env.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	from, to := fmt.Sprintf("refusal-%d", env.suffix), fmt.Sprintf("moved-%d", env.suffix)
	if _, err := tx.Exec(ctx, `
		INSERT INTO playback_start_refusals (user_id, profile_id, media_item_id, media_file_id, reason)
		VALUES ($1, $2, $3, 1, 'source_unreadable'), ($1, $2, $3, 2, 'source_unreadable')`,
		env.userID, env.profileID, from); err != nil {
		t.Fatal(err)
	}
	for _, whole := range []bool{false, true} {
		if _, err := Run(ctx, tx, Options{
			FromContentID: from, ToContentID: to, MovedFileIDs: []int{1}, WholeItem: whole, Mode: HistoryModeEvidence,
		}); err != nil {
			t.Fatal(err)
		}
		var titles []string
		if err := tx.QueryRow(ctx, `
			SELECT array_agg(media_item_id ORDER BY media_file_id)
			FROM playback_start_refusals WHERE user_id = $1`, env.userID).Scan(&titles); err != nil {
			t.Fatal(err)
		}
		want := []string{to, from}
		if whole {
			want[1] = to
		}
		if !slices.Equal(titles, want) {
			t.Errorf("whole=%v: refusal item IDs %v, want %v", whole, titles, want)
		}
	}
}

// A player can save a newer resume point on the destination while a move is
// between reading it and replacing it. The save must survive the move.
// A save on an episode the profile has nothing to move to is not held up.
func TestMoveKeepsProgressSavedDuringItDB(t *testing.T) {
	for _, tc := range []struct {
		name string
		move func(ctx context.Context, tx pgx.Tx, from, to string) error
	}{
		{"merge", func(ctx context.Context, tx pgx.Tx, from, to string) error {
			_, err := MovePairs(ctx, tx, []IDPair{{From: from, To: to}, {From: "none-" + from, To: "other-" + to}})
			return err
		}},
		{"split", func(ctx context.Context, tx pgx.Tx, from, to string) error {
			_, err := Run(ctx, tx, Options{FromContentID: from, ToContentID: to, MovedFileIDs: []int{1}, Mode: HistoryModeEvidence})
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) { testMoveKeepsProgressSavedDuringIt(t, tc.move) })
	}
}

func testMoveKeepsProgressSavedDuringIt(t *testing.T, moveState func(ctx context.Context, tx pgx.Tx, from, to string) error) {
	t.Helper()
	env := newTestEnv(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	from, to := fmt.Sprintf("ep-from-%d", env.suffix), fmt.Sprintf("ep-to-%d", env.suffix)
	if _, err := env.pool.Exec(ctx, `
		INSERT INTO user_watch_progress (user_id, profile_id, media_item_id, position_seconds, duration_seconds, updated_at, last_file_id)
		VALUES ($1, $2, $3, 300, 1440, now() - interval '1 hour', 1), ($1, $2, $4, 50, 1440, now() - interval '1 day', 2),
		       ($1, $2, 'other-' || $4, 10, 1440, now(), 2)`,
		env.userID, env.profileID, from, to); err != nil {
		t.Fatal(err)
	}
	save, err := env.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = save.Rollback(context.Background()) }()
	if _, err := save.Exec(ctx, `UPDATE user_watch_progress SET position_seconds = 700, updated_at = now()
		WHERE user_id = $1 AND profile_id = $2 AND media_item_id = $3`, env.userID, env.profileID, to); err != nil {
		t.Fatal(err)
	}
	move, err := env.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = move.Rollback(context.Background()) }()
	var pid int
	if err := move.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	moved := make(chan error, 1)
	go func() {
		moved <- moveState(ctx, move, from, to)
	}()
	for waiting := false; !waiting; time.Sleep(10 * time.Millisecond) { //nolint:forbidigo // Polls PostgreSQL until the move waits on the save.
		if err := env.pool.QueryRow(ctx, `SELECT cardinality(pg_blocking_pids($1)) > 0`, pid).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
	}
	if err := save.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-moved; err != nil {
		t.Fatal(err)
	}
	if _, err := env.pool.Exec(ctx, `SELECT 1 FROM user_watch_progress WHERE user_id = $1 AND media_item_id = 'other-' || $2 FOR UPDATE NOWAIT`, env.userID, to); err != nil {
		t.Errorf("the move locked progress that it moves nothing to: %v", err)
	}
	if err := move.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	var position, rows int
	if err := env.pool.QueryRow(ctx, `SELECT max(position_seconds)::int, count(*) FROM user_watch_progress WHERE user_id = $1 AND media_item_id IN ($2, $3)`,
		env.userID, from, to).Scan(&position, &rows); err != nil || position != 700 || rows != 1 {
		t.Errorf("resume point = %d in %d rows (%v), want the 700 saved during the move in 1", position, rows, err)
	}
}
