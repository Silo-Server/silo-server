package recommendations

import (
	"context"
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Reading only the latest completions finds the titles a read of all of them
// does: a title behind more episodes of one series than one read covers, a
// dead or hidden stretch as long, and titles completed at the same moment.
func TestRecentCompletedItemIDsReadPastLongRunsPostgres(t *testing.T) {
	pool := newEngineTestPool(t)
	ctx := t.Context()
	prefix := "recent-runs-" + uuid.NewString()[:8] + "-"
	userID, profile := seedCompletionsProfile(t, pool, prefix)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	// Newest first: a run of one series' episodes, two movies and another
	// series completed together, a run of titles no longer in the catalog, a
	// hidden movie, and an older movie. The first read for two titles ends
	// among the three completed together, and holds the one that comes last.
	const binge, gone = 2*recentCompletionsPerTitle - 1, 6 * recentCompletionsPerTitle
	for id, mediaType := range map[string]string{"binge": "series", "tie-series": "series", "tie-a": "movie", "tie-b": "movie", "hidden": "movie", "old": "movie"} {
		seedRecoMediaItem(t, pool, prefix+id, mediaType, "matched")
	}
	exec(`INSERT INTO episodes (content_id, series_id, season_number, episode_number, title)
		SELECT $1 || 'binge-' || n, $1 || 'binge', 1, n, 'Episode' FROM generate_series(1, $2::int) n`, prefix, binge)
	exec(`INSERT INTO episodes (content_id, series_id, season_number, episode_number, title) VALUES ($1 || 'tie-series-1', $1 || 'tie-series', 1, 1, 'Episode')`, prefix)
	exec(`INSERT INTO user_watch_progress (user_id, profile_id, media_item_id, completed, updated_at)
		SELECT $1, $2, $3 || played.id, true, TIMESTAMPTZ '2026-08-10 12:00:00Z' - played.age * INTERVAL '1 minute'
		FROM (
			SELECT 'binge-' || n AS id, n AS age FROM generate_series(1, $4::int) n
			UNION ALL SELECT id, $4 + 1 FROM unnest(ARRAY['tie-a', 'tie-b', 'tie-series-1']) id
			UNION ALL SELECT 'gone-' || n, $4 + 1 + n FROM generate_series(1, $5::int) n
			UNION ALL SELECT 'hidden', $4 + $5 + 2
			UNION ALL SELECT 'old', $4 + $5 + 3
		) played`, userID, profile, prefix, binge, gone)
	exec(`INSERT INTO user_history_hidden_items (user_id, profile_id, media_item_id, hidden_before) VALUES ($1, $2, $3, NOW())`, userID, profile, prefix+"hidden")

	want := []string{prefix + "binge", prefix + "tie-a", prefix + "tie-b", prefix + "tie-series", prefix + "old"}
	repo := NewRepo(pool)
	for limit := range len(want) + 3 {
		got, err := repo.GetRecentCompletedItemIDs(ctx, userID, profile, limit)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(got, want[:min(limit, len(want))]) {
			t.Errorf("latest %d completed = %v, want %v", limit, got, want[:min(limit, len(want))])
		}
	}
	// One title is found without reading the rest.
	if _, settled, err := repo.recentCompletedItemIDs(ctx, userID, profile, 1, new(recentCompletionsPerTitle)); err != nil || !settled {
		t.Errorf("the latest title needs a read of every completion (%v)", err)
	}
}

// seedCompletionsProfile adds an account with one profile, removed with the
// catalog rows prefix names when the test ends.
func seedCompletionsProfile(t *testing.T, pool *pgxpool.Pool, prefix string) (int, string) {
	t.Helper()
	var userID int
	if err := pool.QueryRow(t.Context(), `INSERT INTO users (username, role) VALUES ($1, 'user') RETURNING id`, prefix).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, userID) })
	cleanupRecoMediaItems(t, pool, prefix)
	profile := uuid.NewString()
	if _, err := pool.Exec(t.Context(), `INSERT INTO user_profiles (id, user_id, name) VALUES ($1, $2, 'Viewer')`, profile, userID); err != nil {
		t.Fatal(err)
	}
	return userID, profile
}
