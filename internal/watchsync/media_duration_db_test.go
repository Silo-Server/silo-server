package watchsync

import (
	"os"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// A provider reports how much of a title was watched. For a movie split into
// parts that is a share of all of them, not of the longest file.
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
	var folder int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name) VALUES ('movies', $1) RETURNING id`, "duration-"+uuid.NewString()).Scan(&folder); err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = pool.Exec(ctx, `DELETE FROM media_folders WHERE id = $1`, folder) }()
	defer func() { _, _ = pool.Exec(ctx, `DELETE FROM media_files WHERE media_folder_id = $1`, folder) }()
	type file struct{ part, total, duration int }
	cases := map[string]struct {
		files []file
		want  float64
	}{
		"one file":                  {[]file{{0, 0, 7200}}, 7200},
		"two versions":              {[]file{{0, 0, 7200}, {0, 0, 7260}}, 7260},
		"two parts":                 {[]file{{1, 2, 3600}, {2, 2, 3000}}, 6600},
		"a part with two copies":    {[]file{{1, 2, 3600}, {1, 2, 3500}, {2, 2, 3000}}, 6600},
		"parts and the whole film":  {[]file{{1, 2, 3600}, {2, 2, 3000}, {0, 0, 6500}}, 6600},
		"a whole film named Part 2": {[]file{{2, 0, 7200}}, 7200},
		"nothing":                   {nil, 0},
	}
	movies := map[string]string{}
	var ids []string
	defer func() { _, _ = pool.Exec(ctx, `DELETE FROM media_items WHERE content_id = ANY($1)`, ids) }()
	for name, tc := range cases {
		movie := "duration-" + uuid.NewString()
		movies[name], ids = movie, append(ids, movie)
		if _, err := pool.Exec(ctx, `INSERT INTO media_items (content_id,type,title,year,genres) VALUES ($1,'movie','Split',2020,'{}')`, movie); err != nil {
			t.Fatal(err)
		}
		for _, file := range tc.files {
			kind := ""
			if file.part > 0 {
				kind = "multipart_movie"
			}
			if _, err := pool.Exec(ctx, `INSERT INTO media_files (content_id, media_folder_id, file_path, duration, presentation_kind, presentation_group_key, presentation_part_index, presentation_part_total)
				VALUES ($1, $2, $3, $4, $5, 'split', NULLIF($6::int, 0), NULLIF($7::int, 0))`, movie, folder, "/"+uuid.NewString()+".mkv", file.duration, kind, file.part, file.total); err != nil {
				t.Fatal(err)
			}
		}
	}
	// A history import reads every item's duration together, a resume import one.
	repo := NewPostgresRepository(pool, nil)
	together, err := repo.GetMediaDurations(ctx, ids)
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if got := together[movies[name]]; got != tc.want {
				t.Errorf("duration among others = %v, want %v", got, tc.want)
			}
			if got, err := repo.GetMediaDuration(ctx, movies[name]); err != nil || got != tc.want {
				t.Errorf("duration = %v, %v, want %v", got, err, tc.want)
			}
		})
	}
}
