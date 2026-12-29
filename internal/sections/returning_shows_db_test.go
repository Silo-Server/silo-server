package sections

import (
	"context"
	"fmt"
	"os"
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/contentid"
)

// Returning Shows goes by when a season's first file arrived. The provider can
// list a season long before that, and adds entries to a season that has been
// here for months.
func TestReturningShowsGoesBySeasonArrivalPostgres(t *testing.T) {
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
	prefix := "returning-" + uuid.NewString()[:8] + "-"
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	var library, hiddenLibrary, userID int
	for _, id := range []*int{&library, &hiddenLibrary} {
		if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('series', $1, true) RETURNING id`, prefix).Scan(id); err != nil {
			t.Fatal(err)
		}
	}
	if err := pool.QueryRow(ctx, `INSERT INTO users (username, role) VALUES ($1, 'user') RETURNING id`, prefix).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	newest := fmt.Sprintf("series-tvdb-%d", 1000000000+userID)
	t.Cleanup(func() {
		bg := context.Background()
		_, _ = pool.Exec(bg, `DELETE FROM episode_availability WHERE series_id LIKE $1 OR series_id = $2`, prefix+"%", newest)
		_, _ = pool.Exec(bg, `DELETE FROM users WHERE id = $1`, userID)
		_, _ = pool.Exec(bg, `DELETE FROM media_items WHERE content_id LIKE $1 OR content_id = $2`, prefix+"%", newest)
		_, _ = pool.Exec(bg, `DELETE FROM media_folders WHERE name = $1`, prefix)
	})
	profile := uuid.NewString()
	exec(`INSERT INTO user_profiles (id, user_id, name) VALUES ($1, $2, 'Viewer')`, profile, userID)

	// Each series has season 1 watched and these season 2 episodes. Days are
	// how long ago Silo created the entry and first had the file.
	type episode struct {
		createdDays, arrivedDays int
		firstScan                bool
	}
	for series, season2 := range map[string][]episode{
		prefix + "listed-early":  {{createdDays: 47, arrivedDays: 2}},
		newest:                   {{createdDays: 47, arrivedDays: 1}},
		prefix + "later-episode": {{createdDays: 60, arrivedDays: 40}, {createdDays: 1, arrivedDays: 1}},
		prefix + "first-scan":    {{createdDays: 3, arrivedDays: 3, firstScan: true}, {createdDays: 1, arrivedDays: 1}},
	} {
		exec(`INSERT INTO media_items (content_id, type, title, status) VALUES ($1, 'series', $1, 'matched')`, series)
		exec(`INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, series, library)
		add := func(season, number int, ep episode) string {
			t.Helper()
			id, ok := contentid.ForEpisode(series, season, number)
			if !ok {
				id = fmt.Sprintf("%s-s%de%d", series, season, number)
			}
			exec(`INSERT INTO episodes (content_id, series_id, season_number, episode_number, title, created_at)
				VALUES ($1, $2, $3, $4, 'Episode', NOW() - make_interval(days => $5))`, id, series, season, number, ep.createdDays)
			exec(`INSERT INTO media_files (media_folder_id, file_path, episode_id) VALUES ($1, '/' || $2::text, $2)`, library, id)
			exec(`INSERT INTO episode_availability (library_id, episode_id, series_id, season_number, episode_number, episode_key, available_at, released_at)
				SELECT $1, $2, $3, $4::int, $5::int, $4::int * 1000000 + $5::int, at, CASE WHEN NOT $7::boolean THEN at END
				FROM (SELECT NOW() - make_interval(days => $6) AS at) arrival`, library, id, series, season, number, ep.arrivedDays, ep.firstScan)
			return id
		}
		watched := add(1, 1, episode{createdDays: 90, arrivedDays: 90, firstScan: true})
		exec(`INSERT INTO user_watch_history (id, user_id, profile_id, media_item_id, completed) VALUES ($1, $2, $3, $1, true)`, watched, userID, profile)
		for i, ep := range season2 {
			add(2, i+1, ep)
		}
	}

	// Neither an older copy in a library the viewer can't open nor a row left by
	// an episode that is gone makes a season old.
	addOldRow := func(library int, series string, number int) {
		t.Helper()
		exec(`INSERT INTO episode_availability (library_id, episode_id, series_id, season_number, episode_number, episode_key, available_at, released_at)
			SELECT $1, $2::text || '-old', $2, 2, $3::int, 2 * 1000000 + $3::int, at, at FROM (SELECT NOW() - INTERVAL '40 days' AS at) arrival`, library, series, number)
	}
	addOldRow(hiddenLibrary, newest, 1)
	addOldRow(library, prefix+"listed-early", 99)

	check := func(profile string, want ...string) {
		t.Helper()
		row, err := NewFetcher(pool).FetchOne(ctx, ResolvedSection{SectionType: SectionReturningShows, ItemLimit: 20}, nil, nil, userID, profile, catalog.AccessFilter{AllowedLibraryIDs: []int{library}})
		if err != nil {
			t.Fatal(err)
		}
		if got := contentIDs(row.Items); !slices.Equal(got, want) {
			t.Errorf("Returning Shows = %v, want %v", got, want)
		}
	}
	check(profile, newest, prefix+"listed-early")

	// Fill the history probe with unrelated IDs that sort before the play
	// of season one. The release path still has to find the earlier play.
	other := uuid.NewString()
	exec(`INSERT INTO user_profiles (id, user_id, name) VALUES ($1, $2, 'Other')`, other, userID)
	exec(`INSERT INTO user_watch_history (id, user_id, profile_id, media_item_id, completed)
		SELECT '0-play-' || n, $1, $2, '0-play-' || n, true FROM generate_series(1, $3::int) n`, userID, other, returningShowsHistoryProbe)
	// Season two's play was hidden. A corrected match moved the season
	// three episode to another show but kept its original ID.
	moved, _ := contentid.ForEpisode(newest, 3, 1)
	exec(`INSERT INTO episodes (content_id, series_id, season_number, episode_number) VALUES ($1, $2, 3, 1)`, moved, prefix+"first-scan")
	exec(`INSERT INTO user_watch_history (id, user_id, profile_id, media_item_id, watched_at, completed)
		SELECT 'other-' || content_id, $1, $2, content_id, NOW() - INTERVAL '1 day', true
		FROM episodes WHERE series_id = $3 OR content_id = $4`, userID, other, newest, moved)
	hidden, _ := contentid.ForEpisode(newest, 2, 1)
	exec(`INSERT INTO user_history_hidden_items (user_id, profile_id, media_item_id, hidden_before)
		SELECT user_id, profile_id, media_item_id, watched_at FROM user_watch_history
		WHERE user_id = $1 AND profile_id = $2 AND media_item_id = $3`, userID, other, hidden)
	check(other, newest)
}
