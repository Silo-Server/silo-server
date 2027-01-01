package metadata

import (
	"fmt"
	"testing"
	"time"
)

// A movie root in a shared folder is the file's path without its extension, so
// its files are not beneath it. Its neighbors must not count towards it.
func TestSkippedRootCountsFilesInSharedFolderDB(t *testing.T) {
	ctx := t.Context()
	pool := chainBuiltinTestPool(t)
	folderID := insertTestFolder(t, pool, "movies")
	dir := fmt.Sprintf("/skipped-count-%d", time.Now().UnixNano())
	root := dir + "/Twin Film (2001)"
	for path, canonical := range map[string]string{
		root + ".mkv":                 root,
		root + ".mp4":                 root,
		dir + "/Lone Film (2002).mkv": dir + "/Lone Film (2002)",
	} {
		if _, err := pool.Exec(ctx, `
			INSERT INTO media_files (media_folder_id, file_path, observed_root_path, canonical_root_path, file_size)
			VALUES ($1, $2, $3, $4, 1)`, folderID, path, dir, canonical); err != nil {
			t.Fatal(err)
		}
	}
	repo := NewSkippedRootRepository(pool)
	if err := repo.UpsertObservedFile(ctx, folderID, root, skippedReasonMissingFolderIDs, root+".mkv"); err != nil {
		t.Fatal(err)
	}
	roots, err := repo.ListByFolder(ctx, folderID)
	if err != nil {
		t.Fatal(err)
	}
	if len(roots) != 1 {
		t.Fatalf("listed %d roots, want 1", len(roots))
	}
	if roots[0].FileCount != 2 {
		t.Fatalf("file count = %d, want 2", roots[0].FileCount)
	}
}
