package metadata

import (
	"os"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

// State on the wrong episode is worse than state left behind, so a Complete
// Refresh moves it only on evidence that two rows are the same episode.
func TestCompleteRefreshStateNeedsEvidenceDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	pool, err := pgxpool.New(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	// Every episode airs on one day. Each old episode has a profile's progress,
	// which names the file in played; each new one has the file of its ID. The
	// file "loose" has no episode.
	type episode struct{ id, title, tvdb, tmdb, played, downloaded string }
	for _, tc := range []struct {
		name     string
		old, new []episode
		want     string // the episode every old one's state is on afterwards, empty for its own
	}{
		{
			name: "one provider lists two uploads with one title",
			old:  []episode{{id: "old", title: "Livestream", tvdb: "1"}},
			new:  []episode{{id: "new", title: "Livestream", tvdb: "2"}},
		},
		{
			name: "two uploads were one episode, one of them played",
			old:  []episode{{id: "old", title: "Arrival", tvdb: "1", played: "part1"}},
			new:  []episode{{id: "part1", title: "Arrival part 1"}, {id: "part2", title: "Arrival part 2"}},
		},
		{
			name: "the file played is on another episode than the title",
			old:  []episode{{id: "old", title: "Arrival", tvdb: "1", played: "extra"}},
			new:  []episode{{id: "new", title: "Arrival"}, {id: "extra", title: "Behind the scenes"}},
		},
		{
			name: "the file downloaded is on another episode than the title",
			old:  []episode{{id: "old", title: "Arrival", tvdb: "1", downloaded: "extra"}},
			new:  []episode{{id: "new", title: "Arrival"}, {id: "extra", title: "Behind the scenes"}},
		},
		{
			name: "the file played has no episode now",
			old:  []episode{{id: "old", title: "Livestream", tvdb: "1", played: "loose"}},
			new:  []episode{{id: "new", title: "Livestream"}},
		},
		{
			// A renumbered upload's new row took the old row's ID.
			name: "one provider gave the title to another upload",
			old:  []episode{{id: "old", title: "Livestream"}},
			new:  []episode{{id: "new", title: "Livestream", tvdb: "2"}},
		},
		{
			// It kept the ID of the provider that did not renumber it.
			name: "TVDB gave the title to another upload and TMDB did not",
			old:  []episode{{id: "old", title: "Livestream", tmdb: "1"}},
			new:  []episode{{id: "new", title: "Livestream", tvdb: "2"}, {id: "renumbered", title: "Livestream, full", tvdb: "1"}},
		},
		{
			name: "an upload that could be either new one rules out the other",
			old:  []episode{{id: "old1", title: "Livestream", tvdb: "1"}, {id: "old2", title: "Livestream", tvdb: "2", tmdb: "2"}},
			new:  []episode{{id: "new", title: "Livestream"}, {id: "other", title: "Livestream", tmdb: "1"}},
		},
		{
			name: "TVDB and TMDB each had the upload",
			old:  []episode{{id: "old1", title: "Arrival", tvdb: "1"}, {id: "old2", title: "Arrival", tmdb: "1"}},
			new:  []episode{{id: "new", title: "Arrival"}},
			want: "new",
		},
		{
			name: "the providers name the upload differently",
			old:  []episode{{id: "old", title: "Arrival", tvdb: "1", played: "new"}},
			new:  []episode{{id: "new", title: "The arrival, in full"}},
			want: "new",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			tx, err := pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(ctx) }()
			exec := func(sql string, args ...any) {
				t.Helper()
				if _, err := tx.Exec(ctx, sql, args...); err != nil {
					t.Fatal(err)
				}
			}
			const series = "evidence-series"
			exec(`INSERT INTO media_items (content_id, type, title, sort_title) VALUES ($1, 'series', 'Evidence', 'evidence')`, series)
			exec(`INSERT INTO seasons (content_id, series_id, season_number, title) VALUES ('evidence-season', $1, 1, 'Season 1')`, series)
			var folder, user int
			if err := tx.QueryRow(ctx, `INSERT INTO media_folders (name, type) VALUES ('Evidence', 'series') RETURNING id`).Scan(&folder); err != nil {
				t.Fatal(err)
			}
			if err := tx.QueryRow(ctx, `INSERT INTO users (username, role) VALUES ('evidence', 'user') RETURNING id`).Scan(&user); err != nil {
				t.Fatal(err)
			}
			add := func(number int, e episode, unlisted bool) {
				exec(`INSERT INTO episodes (content_id, series_id, season_id, season_number, episode_number, title, air_date, tvdb_id, tmdb_id, unlisted)
					VALUES ($1, $2, 'evidence-season', 1, $3, $4, '2020-01-02', $5, $6, $7)`, e.id, series, number, e.title, e.tvdb, e.tmdb, unlisted)
			}
			for i, e := range tc.new {
				add(i+1, e, false)
				exec(`INSERT INTO media_files (media_folder_id, file_path, file_size, content_id, episode_id) VALUES ($1, '/evidence/' || $2, 1, $3, $2)`, folder, e.id, series)
				exec(`INSERT INTO episode_libraries (episode_id, media_folder_id) VALUES ($1, $2)`, e.id, folder)
			}
			exec(`INSERT INTO media_files (media_folder_id, file_path, file_size, content_id) VALUES ($1, '/evidence/loose', 1, $2)`, folder, series)
			for i, e := range tc.old {
				add(i+11, e, true)
				if e.downloaded != "" {
					exec(`INSERT INTO downloads (id, user_id, media_file_id, content_id, episode_id, kind, status)
						SELECT 'evidence', $1, id, $2, $3, 'direct', 'completed' FROM media_files WHERE file_path = '/evidence/' || $4`, user, series, e.id, e.downloaded)
				}
				exec(`INSERT INTO user_watch_progress (user_id, profile_id, media_item_id, last_file_id)
					VALUES ($1, $2, $2, (SELECT id FROM media_files WHERE file_path = '/evidence/' || $3))`, user, e.id, e.played)
			}
			if _, err := (&completeRefreshMoves{}).moveState(ctx, tx, series, nil); err != nil {
				t.Fatal(err)
			}
			for _, e := range tc.old {
				want := tc.want
				if want == "" {
					want = e.id
				}
				var got string
				if err := tx.QueryRow(ctx, `SELECT media_item_id FROM user_watch_progress WHERE user_id = $1 AND profile_id = $2`, user, e.id).Scan(&got); err != nil {
					t.Fatal(err)
				}
				if got != want {
					t.Errorf("state of %s is on %s, want %s", e.id, got, want)
				}
			}
		})
	}
}
