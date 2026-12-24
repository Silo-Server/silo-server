package watchsync

import (
	"os"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// A provider reports how much of a title was watched. For a movie or episode
// split into parts that is a share of all of them, not of the longest file. An
// episode's file stores its series in content_id and the episode in episode_id.
func TestGetMediaDurationCountsEveryPartDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	// The lookup may read the first library and not the second.
	var folders [2]int
	for i := range folders {
		if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name) VALUES ('mixed', $1) RETURNING id`, "duration-"+uuid.NewString()).Scan(&folders[i]); err != nil {
			t.Fatal(err)
		}
	}
	defer func() { _, _ = pool.Exec(ctx, `DELETE FROM media_folders WHERE id = ANY($1)`, folders[:]) }()
	defer func() { _, _ = pool.Exec(ctx, `DELETE FROM media_files WHERE media_folder_id = ANY($1)`, folders[:]) }()
	series := "duration-" + uuid.NewString()
	ids := []string{series}
	defer func() { _, _ = pool.Exec(ctx, `DELETE FROM media_items WHERE content_id = ANY($1)`, ids) }()
	exec(`INSERT INTO media_items (content_id,type,title,year,genres) VALUES ($1,'series','Split',2020,'{}')`, series)

	type file struct{ part, total, duration, folder, lastEpisode int }
	cases := []struct {
		name  string
		files []file
		want  float64
	}{
		{"one file", []file{{duration: 7200}}, 7200},
		{"two versions", []file{{duration: 7200}, {duration: 7260}}, 7260},
		{"two parts", []file{{part: 1, total: 2, duration: 3600}, {part: 2, total: 2, duration: 3000}}, 6600},
		{"a part with two copies", []file{{part: 1, total: 2, duration: 3600}, {part: 1, total: 2, duration: 3500}, {part: 2, total: 2, duration: 3000}}, 6600},
		{"parts and a whole file", []file{{part: 1, total: 2, duration: 3600}, {part: 2, total: 2, duration: 3000}, {duration: 6500}}, 6600},
		{"a whole file named Part 2", []file{{part: 2, duration: 7200}}, 7200},
		{"a missing part", []file{{part: 1, total: 3, duration: 3600}, {part: 3, total: 3, duration: 3000}}, 0},
		{"a part of unknown length", []file{{part: 1, total: 2, duration: 3600}, {part: 2, total: 2}}, 0},
		{"a longer copy in another library", []file{{duration: 7200}, {duration: 9000, folder: 1}}, 7200},
		{"a file with two episodes", []file{{duration: 5000, lastEpisode: 100}}, 0},
		{"nothing", nil, 0},
	}
	titles := map[string]string{}
	for i, tc := range cases {
		for _, kind := range []string{"movie", "episode"} {
			if kind == "movie" && len(tc.files) > 0 && tc.files[0].lastEpisode > 0 {
				continue
			}
			id := "duration-" + uuid.NewString()
			titles[kind+"/"+tc.name], ids = id, append(ids, id)
			contentID, splitKind := id, "multipart_movie"
			var episodeID *string
			if kind == "movie" {
				exec(`INSERT INTO media_items (content_id,type,title,year,genres) VALUES ($1,'movie','Split',2020,'{}')`, id)
			} else {
				exec(`INSERT INTO episodes (content_id,series_id,season_number,episode_number,title) VALUES ($1,$2,1,$3,'Split')`, id, series, i+1)
				contentID, episodeID, splitKind = series, &id, "split_episode"
			}
			for _, file := range tc.files {
				partKind := ""
				if file.part > 0 {
					partKind = splitKind
				}
				exec(`INSERT INTO media_files (content_id, episode_id, media_folder_id, file_path, duration, presentation_kind, presentation_group_key,
						presentation_part_index, presentation_part_total, multi_episode_start, multi_episode_end)
					VALUES ($1, $2, $3, $4, $5, $6, $7, NULLIF($8::int, 0), NULLIF($9::int, 0), $10, NULLIF($11::int, 0))`,
					contentID, episodeID, folders[file.folder], "/"+uuid.NewString()+".mkv", file.duration, partKind, id, file.part, file.total, i+1, file.lastEpisode)
			}
		}
	}
	durations, err := NewPostgresRepository(pool, nil).GetMediaDurations(ctx, ids, folders[:1])
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range cases {
		for _, kind := range []string{"movie", "episode"} {
			if got := durations[titles[kind+"/"+tc.name]]; got != tc.want {
				t.Errorf("%s with %s lasts %v, want %v", kind, tc.name, got, tc.want)
			}
		}
	}
}
