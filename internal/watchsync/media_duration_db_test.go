package watchsync

import (
	"os"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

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
	var folderID int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('series', $1, true) RETURNING id`, "duration-"+suffix).Scan(&folderID); err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = pool.Exec(ctx, `DELETE FROM media_folders WHERE id = $1`, folderID) }()
	if _, err := pool.Exec(ctx, `INSERT INTO media_items (content_id,type,title,year,genres) VALUES ($1,'movie','Heat',1995,'{}'),($2,'series','Fargo',2014,'{}')`, movie, series); err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = pool.Exec(ctx, `DELETE FROM media_items WHERE content_id IN ($1,$2)`, movie, series) }()
	if _, err := pool.Exec(ctx, `INSERT INTO episodes (content_id,series_id,season_number,episode_number,title) VALUES ($1,$2,3,6,'Aporia')`, episode, series); err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = pool.Exec(ctx, `DELETE FROM episodes WHERE content_id=$1`, episode) }()
	if _, err := pool.Exec(ctx, `
		INSERT INTO media_files (media_folder_id, file_path, content_id, episode_id, duration)
		VALUES ($1, $2, $3, NULL, 6000), ($1, $4, $5, $6, 2498)`,
		folderID, "/media/"+suffix+"/heat.mkv", movie, "/media/"+suffix+"/fargo.s03e06.mkv", series, episode,
	); err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = pool.Exec(ctx, `DELETE FROM media_files WHERE media_folder_id = $1`, folderID) }()

	repo := NewPostgresRepository(pool, nil)
	for id, want := range map[string]float64{movie: 6000, episode: 2498, "duration-missing-" + suffix: 0} {
		got, err := repo.GetMediaDuration(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Errorf("GetMediaDuration(%s) = %v, want %v", id, got, want)
		}
	}
}
