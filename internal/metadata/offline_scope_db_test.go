package metadata

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/pathscope"
	scannerrepo "github.com/Silo-Server/silo-server/internal/scanner"
)

// The steps after a scan of an outer library root pick titles by path and then
// read their folders. One under an unreachable root nested in it must not be
// picked: on a hung mount that read never returns.
func TestScopedMatchingLeavesOutOfflineTitlesDB(t *testing.T) {
	pool := chainBuiltinTestPool(t)
	ctx := t.Context()
	root := fmt.Sprintf("/test/offline-scope-%d", time.Now().UnixNano())
	offline := root + "/inner"
	want := []string{root + "/Online", root + "/inner2/Lookalike"}
	titles := append(slices.Clone(want), offline+"/Offline")

	folders := map[string]int{"movies": insertTestFolder(t, pool, "movies"), "series": insertTestFolder(t, pool, "series")}
	for kind, folderID := range folders {
		baseType := map[string]string{"movies": "movie", "series": "series"}[kind]
		for _, title := range titles {
			contentID := kind + title
			for _, stmt := range []struct {
				sql  string
				args []any
			}{
				{`INSERT INTO media_items (content_id, type, title, sort_title, status) VALUES ($1, $2, $1, $1, 'unmatched')`, []any{contentID, baseType}},
				{`INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, []any{contentID, folderID}},
				{`INSERT INTO media_files (media_folder_id, content_id, file_path, observed_root_path, canonical_root_path, base_type, file_size)
					VALUES ($1, $2, $3 || '/' || $4 || '.mkv', $3, $3, $4, 1)`, []any{folderID, contentID, title, baseType}},
			} {
				if _, err := pool.Exec(ctx, stmt.sql, stmt.args...); err != nil {
					t.Fatalf("seed %s: %v", title, err)
				}
			}
			t.Cleanup(func() {
				_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = $1`, contentID)
			})
		}
	}

	mixed := insertTestFolder(t, pool, "mixed")
	for _, title := range titles {
		if _, err := pool.Exec(ctx, `INSERT INTO media_files (media_folder_id, file_path, file_size) VALUES ($1, $2, 1)`, mixed, title+"/other.mkv"); err != nil {
			t.Fatal(err)
		}
	}

	files := scannerrepo.NewFileRepository(pool)
	movies := NewMovieMatchQueueRepository(pool, files)
	series := NewSeriesRootMatchQueueRepository(pool)
	for _, queue := range []struct{ sql, kind string }{
		{`INSERT INTO movie_match_queue (media_file_id, media_folder_id) SELECT id, media_folder_id FROM media_files WHERE media_folder_id = $1`, "movies"},
		{`INSERT INTO series_root_match_queue (media_folder_id, observed_root_path) SELECT media_folder_id, observed_root_path FROM media_files WHERE media_folder_id = $1`, "series"},
	} {
		if _, err := pool.Exec(ctx, queue.sql, folders[queue.kind]); err != nil {
			t.Fatalf("queue %s: %v", queue.kind, err)
		}
	}
	setStatus := func(status string) {
		t.Helper()
		if _, err := pool.Exec(ctx, `UPDATE media_items SET status = $1 WHERE content_id = ANY(SELECT content_id FROM media_files WHERE media_folder_id = $2)`, status, folders["movies"]); err != nil {
			t.Fatal(err)
		}
	}

	scanCtx := pathscope.WithOffline(ctx, []string{offline})
	check := func(step string, got []string, err error) {
		t.Helper()
		slices.Sort(got)
		if err != nil || !slices.Equal(got, want) {
			t.Errorf("%s picked %q, %v, want %q", step, got, err, want)
		}
	}

	unmatched, err := catalog.NewItemRepository(pool).ListUnmatchedByFolderAndPathPrefix(scanCtx, folders["movies"], root, 10)
	for i := range unmatched {
		unmatched[i] = unmatched[i][len("movies"):]
	}
	check("retry list", unmatched, err)

	setStatus("matched")
	contents, err := NewLocalSidecarRepository(pool).ListScopeContents(scanCtx, folders["movies"], root)
	var sidecarTitles []string
	for _, content := range contents {
		sidecarTitles = append(sidecarTitles, content.ContentID[len("movies"):])
	}
	check("sidecar check", sidecarTitles, err)
	setStatus("unmatched")

	for name, repo := range map[string]struct {
		table  string
		folder int
		queue  waitingMatchQueue
	}{
		"movie":  {"movie_match_queue", folders["movies"], movies},
		"series": {"series_root_match_queue", folders["series"], series},
	} {
		if _, err := pool.Exec(ctx, `UPDATE `+repo.table+` SET failure_detail = '{"decision": {}}', available_at = NOW() + INTERVAL '1 day' WHERE media_folder_id = $1`, repo.folder); err != nil {
			t.Fatal(err)
		}
		waiting, err := repo.queue.waitingInScope(scanCtx, repo.folder, root)
		var got []string
		for _, title := range waiting {
			for _, file := range title.files {
				got = append(got, filepath.Dir(file))
			}
		}
		check(name+" waiting titles", got, err)
		if _, err := pool.Exec(ctx, `UPDATE `+repo.table+` SET available_at = NOW() WHERE media_folder_id = $1`, repo.folder); err != nil {
			t.Fatal(err)
		}
	}

	if _, err := pool.Exec(ctx, `UPDATE media_files SET content_id = NULL WHERE media_folder_id = ANY($1)`, []int{folders["movies"], folders["series"], mixed}); err != nil {
		t.Fatal(err)
	}
	for _, claim := range []struct {
		name   string
		folder int
		files  func(context.Context, int, string, int, time.Time) ([]*models.MediaFile, error)
	}{
		{"file claim", folders["series"], files.ClaimUnmatchedByFolderAndPathPrefix},
		{"non-series file claim", folders["movies"], files.ClaimUnmatchedNonSeriesByFolderAndPathPrefix},
		{"mixed file claim", mixed, files.ClaimUnmatchedMixedByFolderAndPathPrefix},
	} {
		claimedFiles, err := claim.files(scanCtx, claim.folder, root, 10, time.Now().Add(time.Hour))
		var got []string
		for _, file := range claimedFiles {
			got = append(got, filepath.Dir(file.FilePath))
		}
		check(claim.name, got, err)
	}

	movieJobs, err := movies.ClaimByFolderAndPathPrefix(scanCtx, folders["movies"], root, 10, time.Time{})
	var claimed []string
	for _, job := range movieJobs {
		claimed = append(claimed, job.File.ObservedRootPath)
	}
	check("movie claim", claimed, err)
	seriesJobs, err := series.ClaimByFolderAndPathPrefix(scanCtx, folders["series"], root, 10, time.Time{})
	claimed = nil
	for _, job := range seriesJobs {
		claimed = append(claimed, job.ObservedRootPath)
	}
	check("series claim", claimed, err)
}
