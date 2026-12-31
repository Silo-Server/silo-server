package metadata

import (
	"context"
	"fmt"
	"path"
	"slices"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/models"
)

// TestSkippedRootsLeaveOutMatchedDB keeps folders without provider IDs off the
// troubleshooting list once their titles matched, and keeps every root that
// still needs a look on it.
func TestSkippedRootsLeaveOutMatchedDB(t *testing.T) {
	ctx := t.Context()
	pool := chainBuiltinTestPool(t)
	folderID := insertTestFolder(t, pool, "movies")
	prefix := fmt.Sprintf("/skipped-list-%d", time.Now().UnixNano())
	items := map[string]string{"matched": prefix + "-a", "unmatched": prefix + "-b"}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_files WHERE media_folder_id = $1`, folderID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id LIKE $1`, prefix+"%")
	})
	for status, id := range items {
		if _, err := pool.Exec(ctx, `INSERT INTO media_items (content_id, type, title, status) VALUES ($1, 'movie', $1, $2)`, id, status); err != nil {
			t.Fatal(err)
		}
	}
	repo := NewSkippedRootRepository(pool)
	// The matcher records the folder of a movie that has none of its own.
	loose := path.Join(prefix, "loose")
	if _, err := pool.Exec(ctx, `
		INSERT INTO media_files (content_id, media_folder_id, file_path, observed_root_path, canonical_root_path, file_size)
		VALUES ($1, $2, $3 || '/Air (2023).mkv', $3, $3 || '/Air (2023)', 1)`, items["matched"], folderID, loose); err != nil {
		t.Fatal(err)
	}
	if err := repo.Upsert(ctx, models.SkippedMediaRoot{MediaFolderID: folderID, RootPath: loose, Reason: skippedReasonMissingFolderIDs, FileCount: 1}); err != nil {
		t.Fatal(err)
	}
	for _, root := range []struct {
		name, reason string
		files        []string // each file's item status; "gone" is a missing file of the unmatched item
	}{
		{name: "matched", reason: skippedReasonMissingFolderIDs, files: []string{"matched", "gone"}},
		{name: "partly-matched", reason: skippedReasonMissingFolderIDs, files: []string{"matched", "unmatched"}},
		{name: "no-files", reason: skippedReasonMissingFolderIDs},
		{name: "wrong-library", reason: skippedReasonSeriesInMovieLibrary, files: []string{"matched"}},
	} {
		rootPath := path.Join(prefix, root.name)
		if err := repo.Upsert(ctx, models.SkippedMediaRoot{MediaFolderID: folderID, RootPath: rootPath, Reason: root.reason, FileCount: 1}); err != nil {
			t.Fatal(err)
		}
		for i, status := range root.files {
			contentID, gone := items[status], status == "gone"
			if gone {
				contentID = items["unmatched"]
			}
			if _, err := pool.Exec(ctx, `
				INSERT INTO media_files (content_id, media_folder_id, file_path, observed_root_path, canonical_root_path, file_size, missing_since)
				VALUES ($1, $2, $3, $4, $4, 1, CASE WHEN $5 THEN NOW() END)`,
				contentID, folderID, fmt.Sprintf("%s/%d.mkv", rootPath, i), rootPath, gone); err != nil {
				t.Fatal(err)
			}
		}
	}

	roots, err := repo.ListPage(ctx, prefix, 10, 0)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, root := range roots {
		got = append(got, path.Base(root.RootPath))
	}
	slices.Sort(got)
	if want := []string{"no-files", "partly-matched", "wrong-library"}; !slices.Equal(got, want) {
		t.Errorf("listed %v, want %v", got, want)
	}
	if total, err := repo.Count(ctx, prefix); err != nil || total != len(roots) {
		t.Errorf("total = %d, %v; want %d, the rows listed", total, err, len(roots))
	}
}
