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
	together, err := repo.GetMediaDurations(ctx, ids, nil)
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if got := together[movies[name]]; got != tc.want {
				t.Errorf("duration among others = %v, want %v", got, tc.want)
			}
			if got, err := repo.GetMediaDuration(ctx, movies[name], nil); err != nil || got != tc.want {
				t.Errorf("duration = %v, %v, want %v", got, err, tc.want)
			}
		})
	}
}

// An episode's file stores its series in content_id and the episode in
// episode_id. Its resume points and plays need the file's duration (#6538).
func TestGetMediaDurationReadsMovieAndEpisodeFilesDB(t *testing.T) {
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
	suffix := uuid.NewString()
	movie, series, episode := "duration-movie-"+suffix, "duration-series-"+suffix, "duration-episode-"+suffix
	split, first, second, gap := "duration-split-"+suffix, "duration-first-"+suffix, "duration-second-"+suffix, "duration-gap-"+suffix
	var folderID int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('series', $1, true) RETURNING id`, "duration-"+suffix).Scan(&folderID); err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = pool.Exec(ctx, `DELETE FROM media_folders WHERE id = $1`, folderID) }()
	if _, err := pool.Exec(ctx, `INSERT INTO media_items (content_id,type,title,year,genres) VALUES ($1,'movie','Heat',1995,'{}'),($2,'series','Fargo',2014,'{}')`, movie, series); err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = pool.Exec(ctx, `DELETE FROM media_items WHERE content_id IN ($1,$2)`, movie, series) }()
	if _, err := pool.Exec(ctx, `INSERT INTO episodes (content_id,series_id,season_number,episode_number,title) VALUES ($1,$2,3,6,'Aporia'),($3,$2,3,7,'Split'),($4,$2,3,8,'First'),($5,$2,3,9,'Second'),($6,$2,3,10,'Gap')`, episode, series, split, first, second, gap); err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = pool.Exec(ctx, `DELETE FROM episodes WHERE series_id = $1`, series) }()
	if _, err := pool.Exec(ctx, `
		INSERT INTO media_files (media_folder_id, file_path, content_id, episode_id, duration)
		VALUES ($1, $2, $3, NULL, 6000), ($1, $4, $5, $6, 2498)`,
		folderID, "/media/"+suffix+"/heat.mkv", movie, "/media/"+suffix+"/fargo.s03e06.mkv", series, episode,
	); err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = pool.Exec(ctx, `DELETE FROM media_files WHERE media_folder_id = $1`, folderID) }()
	// An episode split into parts is as long as all of them.
	if _, err := pool.Exec(ctx, `
		INSERT INTO media_files (media_folder_id, file_path, content_id, episode_id, duration, presentation_kind, presentation_group_key, presentation_part_index, presentation_part_total)
		VALUES ($1, $2, $3, $4, 1500, 'split_episode', 'split', 1, 2), ($1, $5, $3, $4, 1400, 'split_episode', 'split', 2, 2)`,
		folderID, "/media/"+suffix+"/fargo.s03e07.pt1.mkv", series, split, "/media/"+suffix+"/fargo.s03e07.pt2.mkv",
	); err != nil {
		t.Fatal(err)
	}
	// Its middle part is missing, so its length is unknown.
	if _, err := pool.Exec(ctx, `
		INSERT INTO media_files (media_folder_id, file_path, content_id, episode_id, duration, presentation_kind, presentation_group_key, presentation_part_index, presentation_part_total)
		VALUES ($1, $2, $3, $4, 1500, 'split_episode', 'gap', 1, 3), ($1, $5, $3, $4, 1400, 'split_episode', 'gap', 3, 3)`,
		folderID, "/media/"+suffix+"/fargo.s03e10.pt1.mkv", series, gap, "/media/"+suffix+"/fargo.s03e10.pt3.mkv",
	); err != nil {
		t.Fatal(err)
	}
	// A longer copy in a library the lookup leaves out.
	var otherFolderID int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('series', $1, true) RETURNING id`, "duration-other-"+suffix).Scan(&otherFolderID); err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = pool.Exec(ctx, `DELETE FROM media_folders WHERE id = $1`, otherFolderID) }()
	if _, err := pool.Exec(ctx, `INSERT INTO media_files (media_folder_id, file_path, content_id, episode_id, duration) VALUES ($1, $2, $3, $4, 4000)`,
		otherFolderID, "/media/"+suffix+"/other/fargo.s03e06.mkv", series, episode); err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = pool.Exec(ctx, `DELETE FROM media_files WHERE media_folder_id = $1`, otherFolderID) }()
	// One file with two episodes has no length for either.
	if _, err := pool.Exec(ctx, `
		INSERT INTO media_files (media_folder_id, file_path, content_id, episode_id, duration, multi_episode_start, multi_episode_end)
		VALUES ($1, $2, $3, $4, 5000, 8, 9)`,
		folderID, "/media/"+suffix+"/fargo.s03e08-e09.mkv", series, first,
	); err != nil {
		t.Fatal(err)
	}

	repo := NewPostgresRepository(pool, nil)
	for id, want := range map[string]float64{movie: 6000, episode: 2498, split: 2900, first: 0, second: 0, gap: 0, series: 0, "duration-missing-" + suffix: 0} {
		got, err := repo.GetMediaDuration(ctx, id, []int{folderID})
		if err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Errorf("GetMediaDuration(%s) = %v, want %v", id, got, want)
		}
	}
}
