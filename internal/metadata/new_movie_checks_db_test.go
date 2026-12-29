package metadata

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/contentid"
	"github.com/Silo-Server/silo-server/internal/models"
	scannerrepo "github.com/Silo-Server/silo-server/internal/scanner"
)

// TestReferenceCheckCoversQueuedMoviesDB covers answers given before a movie is
// claimed. A check reads whole tables of user data, so it must serve the movies
// claimed next. An answer must not outlive a write to the file: the file may have
// had an item in between, and a favorite of it.
func TestReferenceCheckCoversQueuedMoviesDB(t *testing.T) {
	pool := chainBuiltinTestPool(t)
	ctx := t.Context()
	root := fmt.Sprintf("/test/early-check-%d", time.Now().UnixNano())
	var folderID int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('movies', $1, true) RETURNING id`, root).Scan(&folderID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id = $1`, folderID) })
	if _, err := pool.Exec(ctx, `WITH files AS (
			INSERT INTO media_files (media_folder_id, file_path, base_type, file_size) SELECT $1, $2 || '/' || n || '.mkv', 'movie', n FROM generate_series(1, 3) n
			RETURNING id, media_folder_id
		) INSERT INTO movie_match_queue (media_file_id, media_folder_id) SELECT id, media_folder_id FROM files`, folderID, root); err != nil {
		t.Fatal(err)
	}
	queue := NewMovieMatchQueueRepository(pool, scannerrepo.NewFileRepository(pool))
	var checks newMovieChecks
	claim := func(ctx context.Context) (localID string, unused []string, err error) {
		jobs, err := queue.ClaimByFolderAndPathPrefix(t.Context(), folderID, root, 1, time.Time{})
		if err != nil || len(jobs) != 1 {
			t.Fatalf("claimed %d movies: %v", len(jobs), err)
		}
		unused, err = checks.unused(ctx, pool, queue, []*models.MediaFile{jobs[0].File})
		return contentid.ForLocal(jobs[0].File.FilePath), unused, err
	}
	noQueries, cancel := context.WithCancel(ctx)
	cancel()

	if localID, unused, err := claim(ctx); err != nil || !slices.Equal(unused, []string{localID}) {
		t.Fatalf("the first movie's unused IDs are %v, %v, want %s", unused, err, localID)
	}
	if localID, unused, err := claim(noQueries); err != nil || !slices.Equal(unused, []string{localID}) {
		t.Errorf("the second movie was not covered by the first one's check: %v, %v", unused, err)
	}
	if _, err := pool.Exec(ctx, `UPDATE media_files SET updated_at = clock_timestamp() WHERE media_folder_id = $1`, folderID); err != nil {
		t.Fatal(err)
	}
	if _, unused, err := claim(noQueries); err == nil {
		t.Errorf("an answer from before the file was written to was used: %v", unused)
	}
}
