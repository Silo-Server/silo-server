package reattribute

import (
	"context"
	"fmt"
	"os"
	"slices"
	"testing"
	"time"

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
