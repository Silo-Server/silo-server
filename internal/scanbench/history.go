package scanbench

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// seedUsers gives the server accounts, profiles and a watch history of titles
// that aren't in the generated libraries. Matching a title moves its history
// to a new ID, so the size of these tables is part of its cost.
func seedUsers(ctx context.Context, conn *pgx.Conn, profiles, plays int) error {
	if profiles <= 0 {
		return nil
	}
	return execAll(ctx, conn, []seedStatement{
		{`INSERT INTO users (username, role) SELECT 'bench' || n, 'user' FROM generate_series(1, ($1::int + 2) / 3) n`, []any{profiles}},
		{`INSERT INTO user_profiles (id, user_id, name, is_primary)
			SELECT 'bench-profile-' || n, (n + 2) / 3, 'Profile ' || n, n % 3 = 1 FROM generate_series(1, $1::int) n`, []any{profiles}},
		{`INSERT INTO user_watch_history (id, user_id, profile_id, media_item_id, watched_at, duration_seconds, completed)
			SELECT 'bench-old-' || n, (n % $1 + 3) / 3, 'bench-profile-' || n % $1 + 1, 'movie-tmdb-' || 9000000 + n % ($2::int / 3 + 1),
				timestamptz '2025-01-01' + n * interval '1 minute', 5400, n % 4 <> 0
			FROM generate_series(1, $2::int) n`, []any{profiles, plays}},
		{`INSERT INTO user_watch_progress (user_id, profile_id, media_item_id, position_seconds, duration_seconds, completed, updated_at)
			SELECT user_id, profile_id, media_item_id, 0, 5400, bool_or(completed), max(watched_at) FROM user_watch_history GROUP BY 1, 2, 3`, nil},
		{`INSERT INTO admin_playback_history (session_id, user_id, profile_id, media_item_id, media_file_id, play_method, started_at, ended_at, watched_seconds, duration_seconds, completed)
			SELECT id, user_id, profile_id, media_item_id, 0, 'direct_play', watched_at - interval '90 minutes', watched_at, 5400, 5400, completed
			FROM user_watch_history`, nil},
	})
}

// seedLibraryHistory makes the profiles watch about every watchedth and favorite
// about every favoriteth of the titles the first scans cataloged. Who watched
// what, and when, follows from the title's ID alone. Picked by position, one
// title more or less would give all others another history, and history decides
// which of them outlive their library.
func seedLibraryHistory(ctx context.Context, conn *pgx.Conn, profiles, watched, favorite int) error {
	if profiles <= 0 {
		return nil
	}
	// Generated IDs are new in every run. Those made from a provider's ID stay.
	const (
		playable = `SELECT content_id AS id FROM media_items WHERE type = 'movie' AND content_id LIKE 'movie-%'
			UNION ALL SELECT content_id FROM episodes WHERE content_id LIKE 'episode-%'`
		listed = `SELECT content_id AS id FROM media_items WHERE content_id ~ '^(movie|series)-'`
	)
	// picked keeps one in $2 of the titles and numbers them by their hash.
	picked := func(titles string) string {
		return `(SELECT id, hash / $2 AS n
			FROM (SELECT id, ('x' || left(md5(id), 7))::bit(28)::int AS hash FROM (` + titles + `) t) hashed
			WHERE hash % $2 = 0) picked`
	}
	return execAll(ctx, conn, []seedStatement{
		{`INSERT INTO user_watch_history (id, user_id, profile_id, media_item_id, watched_at, duration_seconds, completed)
			SELECT 'bench-new-' || id, (n % $1 + 3) / 3, 'bench-profile-' || n % $1 + 1, id, timestamptz '2026-01-01' + n % 1000000 * interval '1 second', 2700, true
			FROM ` + picked(playable), []any{profiles, watched}},
		{`INSERT INTO user_watch_progress (user_id, profile_id, media_item_id, position_seconds, duration_seconds, completed, updated_at)
			SELECT user_id, profile_id, media_item_id, 0, 2700, true, watched_at FROM user_watch_history WHERE id LIKE 'bench-new-%'`, nil},
		{`INSERT INTO user_favorites (user_id, profile_id, media_item_id)
			SELECT (n % $1 + 3) / 3, 'bench-profile-' || n % $1 + 1, id FROM ` + picked(listed), []any{profiles, favorite}},
	})
}

type seedStatement struct {
	sql  string
	args []any
}

func execAll(ctx context.Context, conn *pgx.Conn, statements []seedStatement) error {
	for _, s := range statements {
		if _, err := conn.Exec(ctx, s.sql, s.args...); err != nil {
			return fmt.Errorf("seed users: %w", err)
		}
	}
	// A server that has been running has current statistics for these tables.
	_, err := conn.Exec(ctx, `ANALYZE users, user_profiles, user_watch_history, user_watch_progress, admin_playback_history, user_favorites`)
	return err
}
