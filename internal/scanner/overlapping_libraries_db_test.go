package scanner

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
)

// A Kids library inside a Movies or TV library shares its files. Whichever of
// the two scanned last, someone who can only open Kids plays its titles and
// nothing else, until the file leaves the Kids folder or Kids leaves the file's.
func TestOverlappingLibrariesKeepSharedFilesPlayableDB(t *testing.T) {
	for _, tc := range []struct{ kind, itemType, shared, other string }{
		{"movies", "movie", "Shared (1995)/Shared (1995).mkv", "Private (1990)/Private (1990).mkv"},
		{"series", "series", "Shared/Season 01/Shared - S01E01.mkv", "Private/Season 01/Private - S01E01.mkv"},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			ctx := t.Context()
			pool := newScannerTestPool(t)
			root := t.TempDir()
			kidsRoot := filepath.Join(root, "Kids")
			sharedPath, otherPath := filepath.Join(kidsRoot, tc.shared), filepath.Join(root, tc.other)
			writeRelinkTestMedia(t, sharedPath, 1)
			writeRelinkTestMedia(t, otherPath, 2)

			prefix := fmt.Sprintf("overlap-%s-%d", tc.kind, time.Now().UnixNano())
			repo := NewFileRepository(pool)
			scanner := NewScanner(repo, "", nil, 2, false, time.Hour)
			library := func(name, path string) *models.MediaFolder {
				id := seedDeadRootTestFolder(t, pool, tc.kind, prefix+name)
				if _, err := pool.Exec(ctx, `INSERT INTO media_folder_paths (media_folder_id, path) VALUES ($1, $2)`, id, path); err != nil {
					t.Fatal(err)
				}
				return &models.MediaFolder{ID: id, Type: tc.kind, Paths: []string{path}, Enabled: true}
			}
			parent, kids := library("-parent", root), library("-kids", kidsRoot)
			scan := func(folder *models.MediaFolder) {
				t.Helper()
				result, err := scanner.ScanFolder(ctx, folder)
				if err != nil || result.Errors != 0 {
					t.Fatalf("scan library %d: %v, result %+v", folder.ID, err, result)
				}
			}
			// link stands in for the matcher.
			link := func(path, id string) {
				t.Helper()
				if _, err := pool.Exec(ctx, `INSERT INTO media_items (content_id, type, title, status, genres) VALUES ($1, $2, $1, 'matched', '{}')`, id, tc.itemType); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = $1`, id) })
				if tc.itemType == "series" {
					if _, err := pool.Exec(ctx, `INSERT INTO episodes (content_id, series_id, season_number, episode_number, title) VALUES ($1 || '-e1', $1, 1, 1, 'One')`, id); err != nil {
						t.Fatal(err)
					}
				}
				if _, err := pool.Exec(ctx, `UPDATE media_files SET content_id = $2, episode_id = (SELECT content_id FROM episodes WHERE series_id = $2) WHERE file_path = $1`, path, id); err != nil {
					t.Fatal(err)
				}
			}
			kidsPlays := func(path, id string) bool {
				t.Helper()
				access := catalog.AccessFilter{AllowedLibraryIDs: []int{kids.ID}}
				file, err := repo.GetByPath(ctx, path)
				if err != nil {
					t.Fatal(err)
				}
				targets, err := catalog.NewPlayableTargetResolver(pool).Resolve(ctx, catalog.PlayableTargetQuery{
					UserID: 1, ProfileID: "overlap", Access: access,
					Items: []catalog.PlayableTargetInput{{ContentID: id, Type: tc.itemType}},
				})
				if err != nil {
					t.Fatal(err)
				}
				allowed := catalog.FileAllowedByAccess(file, access)
				if allowed != (len(targets) == 1) {
					t.Fatalf("file allowed = %v, but playable targets = %v", allowed, targets)
				}
				return allowed
			}
			listedInKids := func(id string) bool {
				t.Helper()
				var item, episode bool
				if err := pool.QueryRow(ctx, `SELECT
					EXISTS (SELECT 1 FROM media_item_libraries WHERE content_id = $1 AND media_folder_id = $2),
					EXISTS (SELECT 1 FROM episode_libraries WHERE episode_id = $1 || '-e1' AND media_folder_id = $2)`,
					id, kids.ID).Scan(&item, &episode); err != nil {
					t.Fatal(err)
				}
				if tc.itemType == "series" && item != episode {
					t.Fatalf("series listed = %v, episode listed = %v", item, episode)
				}
				return item
			}

			shared, other := prefix+"-shared", prefix+"-other"
			scan(parent)
			link(sharedPath, shared)
			link(otherPath, other)
			for _, last := range []*models.MediaFolder{kids, parent, kids, parent} {
				scan(last)
				if !kidsPlays(sharedPath, shared) || !listedInKids(shared) {
					t.Errorf("after library %d scanned last: Kids plays the shared title = %v, lists it = %v",
						last.ID, kidsPlays(sharedPath, shared), listedInKids(shared))
				}
				if kidsPlays(otherPath, other) || listedInKids(other) {
					t.Errorf("after library %d scanned last: Kids reaches a title outside its folder", last.ID)
				}
			}

			// The parent sees the file move out of the Kids folder.
			moved := filepath.Join(root, tc.shared)
			if err := os.MkdirAll(filepath.Dir(moved), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(sharedPath, moved); err != nil {
				t.Fatal(err)
			}
			scan(parent)
			if file, err := repo.GetByPath(ctx, moved); err != nil {
				t.Fatal(err)
			} else if catalog.FileAllowedByAccess(file, catalog.AccessFilter{AllowedLibraryIDs: []int{kids.ID}}) {
				t.Error("Kids still plays a file that left its folder")
			}

			// Kids is pointed at another folder.
			if err := os.Rename(moved, sharedPath); err != nil {
				t.Fatal(err)
			}
			scan(parent)
			scan(kids)
			scan(parent)
			elsewhere := t.TempDir()
			writeRelinkTestMedia(t, filepath.Join(elsewhere, tc.other), 3)
			if _, err := pool.Exec(ctx, `UPDATE media_folder_paths SET path = $2 WHERE media_folder_id = $1`, kids.ID, elsewhere); err != nil {
				t.Fatal(err)
			}
			kids.Paths = []string{elsewhere}
			scan(kids)
			file, err := repo.GetByPath(ctx, sharedPath)
			if err != nil {
				t.Fatal(err)
			}
			if catalog.FileAllowedByAccess(file, catalog.AccessFilter{AllowedLibraryIDs: []int{kids.ID}}) || listedInKids(file.ContentID) {
				t.Error("Kids still reaches a file after its folder changed")
			}
			if file.MediaFolderID != parent.ID || file.MissingSince != nil {
				t.Errorf("file belongs to library %d, missing since %v, want present in %d", file.MediaFolderID, file.MissingSince, parent.ID)
			}
		})
	}
}
