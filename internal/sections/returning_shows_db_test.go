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
	t.Cleanup(func() {
		bg := context.Background()
		_, _ = pool.Exec(bg, `DELETE FROM episode_availability WHERE series_id LIKE $1`, prefix+"%")
		_, _ = pool.Exec(bg, `DELETE FROM users WHERE id = $1`, userID)
		_, _ = pool.Exec(bg, `DELETE FROM media_items WHERE content_id LIKE $1`, prefix+"%")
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
	for name, season2 := range map[string][]episode{
		"listed-early":  {{createdDays: 47, arrivedDays: 2}},
		"newest":        {{createdDays: 47, arrivedDays: 1}},
		"later-episode": {{createdDays: 60, arrivedDays: 40}, {createdDays: 1, arrivedDays: 1}},
		"first-scan":    {{createdDays: 3, arrivedDays: 3, firstScan: true}, {createdDays: 1, arrivedDays: 1}},
	} {
		series := prefix + name
		exec(`INSERT INTO media_items (content_id, type, title, status) VALUES ($1, 'series', $1, 'matched')`, series)
		exec(`INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, series, library)
		add := func(id string, season, number int, ep episode) {
			t.Helper()
			exec(`INSERT INTO episodes (content_id, series_id, season_number, episode_number, title, created_at)
				VALUES ($1, $2, $3, $4, 'Episode', NOW() - make_interval(days => $5))`, id, series, season, number, ep.createdDays)
			exec(`INSERT INTO media_files (media_folder_id, file_path, episode_id) VALUES ($1, '/' || $2::text, $2)`, library, id)
			exec(`INSERT INTO episode_availability (library_id, episode_id, series_id, season_number, episode_number, episode_key, available_at, released_at)
				SELECT $1, $2, $3, $4::int, $5::int, $4::int * 1000000 + $5::int, at, CASE WHEN NOT $7::boolean THEN at END
				FROM (SELECT NOW() - make_interval(days => $6) AS at) arrival`, library, id, series, season, number, ep.arrivedDays, ep.firstScan)
		}
		watched := series + "-s1e1"
		add(watched, 1, 1, episode{createdDays: 90, arrivedDays: 90, firstScan: true})
		exec(`INSERT INTO user_watch_history (id, user_id, profile_id, media_item_id, completed) VALUES ($1, $2, $3, $1, true)`, watched, userID, profile)
		for i, ep := range season2 {
			add(fmt.Sprintf("%s-s2e%d", series, i+1), 2, i+1, ep)
		}
	}

	// Neither an older copy in a library the viewer can't open nor a row left by
	// an episode that is gone makes a season old.
	addOldRow := func(library int, series string, number int) {
		t.Helper()
		exec(`INSERT INTO episode_availability (library_id, episode_id, series_id, season_number, episode_number, episode_key, available_at, released_at)
			SELECT $1, $2::text || '-old', $2, 2, $3::int, 2 * 1000000 + $3::int, at, at FROM (SELECT NOW() - INTERVAL '40 days' AS at) arrival`, library, series, number)
	}
	addOldRow(hiddenLibrary, prefix+"newest", 1)
	addOldRow(library, prefix+"listed-early", 99)

	row, err := NewFetcher(pool).FetchOne(ctx, ResolvedSection{SectionType: SectionReturningShows, ItemLimit: 20}, nil, nil, userID, profile, catalog.AccessFilter{AllowedLibraryIDs: []int{library}})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := contentIDs(row.Items), []string{prefix + "newest", prefix + "listed-early"}; !slices.Equal(got, want) {
		t.Errorf("Returning Shows = %v, want %v", got, want)
	}
}
