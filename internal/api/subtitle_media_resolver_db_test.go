package api

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
)

// A movie file has no episode and no multi-episode range; subtitle search
// must still resolve it (issue #5636).
func TestSubtitleMediaResolverMovieAndEpisodeDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("connect test database: %v", err)
	}
	t.Cleanup(pool.Close)

	p := fmt.Sprintf("subres%d", time.Now().UnixNano())
	movie, series, episode := p+"-movie", p+"-series", p+"-s1e2"
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("seed (%s): %v", sql, err)
		}
	}
	var folder int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type,name,enabled) VALUES ('movies',$1,true) RETURNING id`, p).Scan(&folder); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx := context.Background()
		_, _ = pool.Exec(ctx, `DELETE FROM media_files WHERE media_folder_id = $1`, folder)
		_, _ = pool.Exec(ctx, `DELETE FROM media_items WHERE content_id LIKE $1`, p+"-%")
		_, _ = pool.Exec(ctx, `DELETE FROM media_folders WHERE id = $1`, folder)
	})
	exec(`INSERT INTO media_items (content_id,type,title,year,status,imdb_id) VALUES
		($1,'movie','Resolver Movie',2020,'matched','tt0000001'), ($2,'series','Resolver Show',2010,'matched','tt0000002')`, movie, series)
	exec(`INSERT INTO episodes (content_id,series_id,season_number,episode_number,title) VALUES ($1,$2,1,2,'Second')`, episode, series)
	fileID := func(contentID string, episodeID any, path string) int {
		t.Helper()
		var id int
		if err := pool.QueryRow(ctx, `INSERT INTO media_files (content_id,episode_id,media_folder_id,file_path) VALUES ($1,$2,$3,$4) RETURNING id`,
			contentID, episodeID, folder, "/"+p+"/"+path).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	movieFile := fileID(movie, nil, "movie.mkv")
	episodeFile := fileID(series, episode, "show-s01e02.mkv")

	resolver := &pgSubtitleMediaResolver{pool: pool}
	for _, tc := range []struct {
		name string
		file int
		want handlers.MediaFileMetadata
	}{
		{"movie", movieFile, handlers.MediaFileMetadata{Title: "Resolver Movie", Year: 2020, IMDbID: "tt0000001"}},
		{"episode", episodeFile, handlers.MediaFileMetadata{Title: "Resolver Show", Year: 2010, IMDbID: "tt0000002", Season: 1, Episode: 2}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := resolver.GetMediaFileWithMetadata(ctx, tc.file)
			if err != nil {
				t.Fatalf("GetMediaFileWithMetadata: %v", err)
			}
			if got == nil {
				t.Fatal("GetMediaFileWithMetadata returned no file")
			}
			if got.Title != tc.want.Title || got.Year != tc.want.Year || got.IMDbID != tc.want.IMDbID ||
				got.Season != tc.want.Season || got.Episode != tc.want.Episode || got.EpisodeEnd != tc.want.EpisodeEnd {
				t.Fatalf("metadata = %+v, want title/year/imdb/season/episode/end of %+v", *got, tc.want)
			}
		})
	}
}
