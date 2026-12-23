package sections

import (
	"context"
	"os"
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
)

// TestReturningShowsPlansEachProfileDB pins that the row lists the watched
// series with a new season, and leaves no named statement on its connection. A
// named statement switches to a generic plan after five runs, which reads the
// whole catalog for a profile with a short history and probes every play of
// one with a long history.
func TestReturningShowsPlansEachProfileDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()
	config, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	config.MaxConns = 1 // the statement check below sees the row's connection
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	prefix := "returning-" + uuid.NewString()[:8] + "-"
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	var library, userID int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('series', $1, true) RETURNING id`, prefix).Scan(&library); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO users (username, role) VALUES ($1, 'user') RETURNING id`, prefix).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for _, cleanup := range []struct {
			sql string
			arg any
		}{
			{`DELETE FROM users WHERE id = $1`, userID},
			{`DELETE FROM media_items WHERE content_id LIKE $1`, prefix + "%"},
			{`DELETE FROM media_folders WHERE id = $1`, library},
		} {
			if _, err := pool.Exec(context.Background(), cleanup.sql, cleanup.arg); err != nil {
				t.Error(err)
			}
		}
	})
	profile := uuid.NewString()
	exec(`INSERT INTO user_profiles (id, user_id, name) VALUES ($1, $2, 'Viewer')`, profile, userID)
	// Both series have an old and a new season; the profile watched the old one
	// of the first and both of the second.
	for _, series := range []string{"returning", "caught-up"} {
		id := prefix + series
		exec(`INSERT INTO media_items (content_id, type, title, status) VALUES ($1, 'series', $1, 'matched')`, id)
		exec(`INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, id, library)
		exec(`INSERT INTO episodes (content_id, series_id, season_number, episode_number, title, created_at)
			SELECT $1 || '-' || n, $1, n, 1, 'Episode', NOW() - CASE n WHEN 1 THEN INTERVAL '1 year' ELSE INTERVAL '1 day' END FROM generate_series(1, 2) n`, id)
		exec(`INSERT INTO media_files (media_folder_id, file_path, episode_id) SELECT $2, '/' || content_id, content_id FROM episodes WHERE series_id = $1`, id, library)
		exec(`INSERT INTO user_watch_history (id, user_id, profile_id, media_item_id, completed)
			SELECT content_id, $2, $3, content_id, true FROM episodes WHERE series_id = $1 AND (season_number = 1 OR $1 LIKE '%caught-up')`, id, userID, profile)
	}

	row, err := NewFetcher(pool).FetchOne(ctx, ResolvedSection{SectionType: SectionReturningShows, ItemLimit: 20}, nil, []int{library}, userID, profile, catalog.AccessFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if got := contentIDs(row.Items); !slices.Equal(got, []string{prefix + "returning"}) {
		t.Errorf("Returning Shows = %v, want only the series with an unwatched new season", got)
	}
	var named int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM pg_prepared_statements
		WHERE statement LIKE '%JOIN watched w ON%' AND statement NOT LIKE '%pg_prepared_statements%'`).Scan(&named); err != nil {
		t.Fatal(err)
	}
	if named != 0 {
		t.Errorf("the row left %d named statements, which switch to a generic plan", named)
	}
}
