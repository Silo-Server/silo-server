package notifications

import (
	"context"
	"fmt"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/userstore"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

// TestRecomputeSeriesNextUpCursorPostgres pins the Next Up cursor and
// next_up_candidate against the production stores: the cursor follows Home's
// anchor and walks past started episodes, completed history anchors a series
// with no completed progress, and newer partial progress suppresses Next Up.
func TestRecomputeSeriesNextUpCursorPostgres(t *testing.T) {
	watchedAt := time.Now().Add(-2 * time.Hour).UTC().Truncate(time.Second)
	at := func(minutes int) time.Time { return watchedAt.Add(time.Duration(minutes) * time.Minute) }
	for _, tc := range []struct {
		name       string
		c          recomputeCase
		wantCursor int
		wantNextUp bool
	}{
		{
			// The finale's key + 1 matches no episode; fanout lets S02E01
			// through because nothing listed lies between.
			name: "finished season",
			c: recomputeCase{
				episodes: [][2]int{{1, 1}, {1, 2}, {1, 3}},
				progress: []progressAt{{season: 1, number: 1, at: at(0)}, {season: 1, number: 2, at: at(1)}, {season: 1, number: 3, at: at(2)}},
			},
			wantCursor: EpisodeKey(1, 4), wantNextUp: true,
		},
		{
			// S01E02 is listed without a file. The walk stops on it although
			// S01E03 after it is started, so S01E02 notifies when it lands.
			name: "listed episode without a file",
			c: recomputeCase{
				episodes: [][2]int{{1, 1}, {1, 3}},
				fileless: [][2]int{{1, 2}},
				progress: []progressAt{{season: 1, number: 3, at: at(0)}, {season: 1, number: 1, at: at(1)}},
			},
			wantCursor: EpisodeKey(1, 2), wantNextUp: true,
		},
		{
			// The walk stops at the first listed episode not started.
			name: "rewatch with an unwatched episode",
			c: recomputeCase{
				episodes: [][2]int{{1, 1}, {1, 2}, {1, 3}, {1, 4}},
				progress: []progressAt{{season: 1, number: 2, at: at(1)}, {season: 1, number: 4, at: at(2)}, {season: 1, number: 1, at: at(10)}},
			},
			wantCursor: EpisodeKey(1, 3), wantNextUp: true,
		},
		{
			name: "history only",
			c: recomputeCase{
				episodes: [][2]int{{1, 1}, {1, 2}, {1, 3}},
				history:  [][2]int{{1, 1}, {1, 2}},
			},
			wantCursor: EpisodeKey(1, 3), wantNextUp: true,
		},
		{
			name: "partly watched after the last finish",
			c: recomputeCase{
				episodes: [][2]int{{1, 1}, {1, 2}, {1, 3}},
				progress: []progressAt{{season: 1, number: 1, at: at(0)}, {season: 1, number: 2, at: at(1), position: 30}},
			},
			wantCursor: EpisodeKey(1, 3), wantNextUp: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := recomputeSeriesInterest(t, "cursor", tc.c)
			if got.nextExpected == nil || *got.nextExpected != tc.wantCursor {
				t.Errorf("next_expected_episode_key = %v, want %d", got.nextExpected, tc.wantCursor)
			}
			if got.nextUp != tc.wantNextUp {
				t.Errorf("next_up_candidate = %v, want %v", got.nextUp, tc.wantNextUp)
			}
		})
	}
}

// progressAt is a seeded progress row: completed when position is zero,
// otherwise in progress at that position.
type progressAt struct {
	season, number int
	at             time.Time
	position       float64
}

// recomputeCase is one profile's state in one series: episodes with a file,
// episodes without one, progress rows, and completed history entries.
type recomputeCase struct {
	episodes, fileless [][2]int
	progress           []progressAt
	history            [][2]int
}

// recomputeResult is the interest row RecomputeSeries wrote.
type recomputeResult struct {
	nextUp       bool
	nextExpected *int
}

// recomputeSeriesInterest seeds the series and the profile's state described
// by c, runs RecomputeSeries, and returns the interest row it wrote.
func recomputeSeriesInterest(t *testing.T, name string, c recomputeCase) recomputeResult {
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

	nonce := time.Now().UnixNano()
	prefix := fmt.Sprintf("%s-%d", name, nonce)
	libraryID := 900000 + int(nonce%90000)
	seriesID := prefix + "-series"
	profileID := "profile-" + name
	var userID int
	if err := pool.QueryRow(ctx,
		`INSERT INTO users (username, email, password_hash, role) VALUES ($1, $2, '', 'user') RETURNING id`,
		prefix, prefix+"@example.test",
	).Scan(&userID); err != nil {
		t.Fatalf("seed user: %v", err)
	}
	t.Cleanup(func() {
		cleanup := context.Background()
		_, _ = pool.Exec(cleanup, `DELETE FROM profile_series_interest WHERE series_id = $1`, seriesID)
		_, _ = pool.Exec(cleanup, `DELETE FROM media_files WHERE media_folder_id = $1`, libraryID)
		_, _ = pool.Exec(cleanup, `DELETE FROM media_items WHERE content_id = $1`, seriesID)
		_, _ = pool.Exec(cleanup, `DELETE FROM media_folders WHERE id = $1`, libraryID)
		_, _ = pool.Exec(cleanup, `DELETE FROM user_watch_history WHERE user_id = $1`, userID)
		_, _ = pool.Exec(cleanup, `DELETE FROM users WHERE id = $1`, userID)
	})
	episode := func(season, number int) string { return fmt.Sprintf("%s-s%02de%02d", prefix, season, number) }
	for _, stmt := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO media_folders (id, type, name) VALUES ($1, 'series', $2)`, []any{libraryID, prefix}},
		{`INSERT INTO media_items (content_id, type, title, genres) VALUES ($1, 'series', 'Series', '{}')`, []any{seriesID}},
		{`INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, []any{seriesID, libraryID}},
	} {
		if _, err := pool.Exec(ctx, stmt.sql, stmt.args...); err != nil {
			t.Fatalf("seed catalog: %v", err)
		}
	}
	for _, e := range slices.Concat(c.episodes, c.fileless) {
		if _, err := pool.Exec(ctx, `INSERT INTO episodes (content_id, series_id, season_number, episode_number, title) VALUES ($1, $2, $3, $4, $1)`,
			episode(e[0], e[1]), seriesID, e[0], e[1]); err != nil {
			t.Fatalf("seed episode: %v", err)
		}
	}
	for _, e := range c.episodes {
		if _, err := pool.Exec(ctx, `INSERT INTO media_files (media_folder_id, file_path, episode_id) VALUES ($1, '/' || $2::text, $2)`,
			libraryID, episode(e[0], e[1])); err != nil {
			t.Fatalf("seed file: %v", err)
		}
	}

	provider := pgstore.NewPostgresProvider(pool)
	store, err := provider.ForUser(ctx, userID)
	if err != nil {
		t.Fatalf("ForUser: %v", err)
	}
	if err := store.CreateProfile(ctx, userstore.Profile{ID: profileID, Name: "Viewer"}); err != nil {
		t.Fatalf("CreateProfile: %v", err)
	}
	for _, p := range c.progress {
		if _, err := pool.Exec(ctx, `
			INSERT INTO user_watch_progress (user_id, profile_id, media_item_id, position_seconds, duration_seconds, completed, updated_at)
			VALUES ($1, $2, $3, $4, 100, $5, $6)`, userID, profileID, episode(p.season, p.number), p.position, p.position == 0, p.at); err != nil {
			t.Fatalf("seed progress: %v", err)
		}
	}
	seedCompletedHistory(t, pool, userID, profileID, c.history, episode)

	updater := NewInterestUpdater(pool, NewInterestRepository(pool), provider, allLibrariesScope{})
	if err := updater.RecomputeSeries(ctx, userID, profileID, seriesID); err != nil {
		t.Fatalf("RecomputeSeries: %v", err)
	}
	var got recomputeResult
	if err := pool.QueryRow(ctx, `
		SELECT next_up_candidate, next_expected_episode_key FROM profile_series_interest
		WHERE profile_id = $1 AND library_id = $2 AND series_id = $3`,
		profileID, libraryID, seriesID,
	).Scan(&got.nextUp, &got.nextExpected); err != nil {
		t.Fatalf("read interest: %v", err)
	}
	return got
}

// seedCompletedHistory writes a completed watch history entry, with no
// progress row, for each episode, as a history import does.
func seedCompletedHistory(t *testing.T, pool *pgxpool.Pool, userID int, profileID string, episodes [][2]int, episode func(season, number int) string) {
	t.Helper()
	for _, e := range episodes {
		if _, err := pool.Exec(t.Context(), `
			INSERT INTO user_watch_history (id, user_id, profile_id, media_item_id, watched_at, completed)
			VALUES ($3 || '-history', $1, $2, $3, now() - interval '1 day', true)`, userID, profileID, episode(e[0], e[1])); err != nil {
			t.Fatalf("seed history: %v", err)
		}
	}
}
