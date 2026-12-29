package scanner

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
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
			// link stands in for the matcher in folder: it finds the title and
			// writes the links and memberships the way a match does.
			link := func(folder *models.MediaFolder, path, id string) {
				t.Helper()
				if _, err := pool.Exec(ctx, `INSERT INTO media_items (content_id, type, title, status, genres) VALUES ($1, $2, $1, 'matched', '{}')`, id, tc.itemType); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = $1`, id) })
				file, err := repo.GetByPath(ctx, path)
				if err != nil {
					t.Fatal(err)
				}
				if tc.itemType == "movie" {
					if err := repo.UpdateContentID(ctx, file.ID, path, id); err != nil {
						t.Fatal(err)
					}
					if err := catalog.NewLibraryItemRepository(pool).UpsertForMovieFile(ctx, id, folder.ID, file.ID); err != nil {
						t.Fatal(err)
					}
					return
				}
				if _, err := pool.Exec(ctx, `INSERT INTO episodes (content_id, series_id, season_number, episode_number, title) VALUES ($1 || '-e1', $1, 1, 1, 'One')`, id); err != nil {
					t.Fatal(err)
				}
				if err := catalog.NewGroupClaimRepository(pool).ClaimAndRelinkFiles(ctx, folder.ID, file.GroupKeyVersion, file.ContentGroupKey, id, file); err != nil {
					t.Fatal(err)
				}
				if err := repo.UpdateEpisodeLink(ctx, file.ID, path, id+"-e1", 1, 1); err != nil {
					t.Fatal(err)
				}
			}
			// filteredInKids lists the titles a resolution filter finds in Kids.
			filteredInKids := func() []string {
				t.Helper()
				if _, err := pool.Exec(ctx, `UPDATE media_files SET resolution = '720p' WHERE file_path = ANY($1)`, []string{sharedPath, otherPath}); err != nil {
					t.Fatal(err)
				}
				items, _, err := (&catalog.QueryExecutor{Pool: pool}).Preview(ctx, catalog.QueryDefinition{
					LibraryIDs: []int{kids.ID}, Match: "all",
					Groups: []catalog.QueryGroup{{Match: "all", Rules: []catalog.QueryRule{{Field: "resolution", Op: "is", Value: "720p"}}}},
				}, catalog.AccessFilter{AllowedLibraryIDs: []int{kids.ID}}, 10)
				if err != nil {
					t.Fatal(err)
				}
				var ids []string
				for _, item := range items {
					ids = append(ids, item.ContentID)
				}
				return ids
			}
			access := catalog.AccessFilter{AllowedLibraryIDs: []int{kids.ID}}
			kidsTargets := func(id string) map[string]string {
				t.Helper()
				targets, err := catalog.NewPlayableTargetResolver(pool).Resolve(ctx, catalog.PlayableTargetQuery{
					UserID: 1, ProfileID: "overlap", Access: access,
					Items: []catalog.PlayableTargetInput{{ContentID: id, Type: tc.itemType}},
				})
				if err != nil {
					t.Fatal(err)
				}
				return targets
			}
			kidsPlays := func(path, id string) bool {
				t.Helper()
				file, err := repo.GetByPath(ctx, path)
				if err != nil {
					t.Fatal(err)
				}
				targets := kidsTargets(id)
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
			// Both libraries scan before the match runs, so the match belongs to
			// the parent alone.
			scan(kids)
			scan(parent)
			link(parent, sharedPath, shared)
			link(parent, otherPath, other)
			if !kidsPlays(sharedPath, shared) || !listedInKids(shared) {
				t.Errorf("after a match in the parent: Kids plays the shared title = %v, lists it = %v", kidsPlays(sharedPath, shared), listedInKids(shared))
			}
			if listedInKids(other) {
				t.Error("after a match in the parent: Kids lists a title outside its folder")
			}
			// Lost memberships come back in both libraries from the parent alone.
			for name, repair := range map[string]func() error{
				"scan": func() error { _, err := scanner.ScanFolder(ctx, parent); return err },
				"reconcile": func() error {
					_, err := catalog.NewEpisodeLibraryRepository(pool).ReconcileFolderMembership(ctx, parent.ID)
					return err
				},
			} {
				if name == "reconcile" && tc.itemType == "movie" {
					continue
				}
				if _, err := pool.Exec(ctx, `DELETE FROM episode_libraries WHERE episode_id = $1 || '-e1'`, shared); err != nil {
					t.Fatal(err)
				}
				if name == "scan" {
					if _, err := pool.Exec(ctx, `DELETE FROM media_item_libraries WHERE content_id = $1`, shared); err != nil {
						t.Fatal(err)
					}
				}
				if err := repair(); err != nil {
					t.Fatal(err)
				}
				if !listedInKids(shared) {
					t.Errorf("%s of the parent did not restore the shared title in Kids", name)
				}
			}
			// Kids is switched off. The parent being on must not stand in for it.
			setKids := func(enabled bool) {
				t.Helper()
				if _, err := pool.Exec(ctx, `UPDATE media_folders SET enabled = $2 WHERE id = $1`, kids.ID, enabled); err != nil {
					t.Fatal(err)
				}
			}
			setKids(false)
			if got := kidsTargets(shared); len(got) != 0 {
				t.Errorf("Kids is off, but its viewer can play %v", got)
			}
			setKids(true)
			for _, last := range []*models.MediaFolder{kids, parent, kids, parent} {
				scan(last)
				if !kidsPlays(sharedPath, shared) || !listedInKids(shared) {
					t.Errorf("after library %d scanned last: Kids plays the shared title = %v, lists it = %v",
						last.ID, kidsPlays(sharedPath, shared), listedInKids(shared))
				}
				if kidsPlays(otherPath, other) || listedInKids(other) {
					t.Errorf("after library %d scanned last: Kids reaches a title outside its folder", last.ID)
				}
				if got := filteredInKids(); !slices.Equal(got, []string{shared}) {
					t.Errorf("after library %d scanned last: resolution filter in Kids finds %v, want %v", last.ID, got, []string{shared})
				}
			}

			// The parent starts a match, and Kids takes the file and finishes its
			// scan before the match writes its links.
			latePath, late := filepath.Join(kidsRoot, strings.ReplaceAll(tc.shared, "Shared", "Late")), prefix+"-late"
			writeRelinkTestMedia(t, latePath, 4)
			scan(parent)
			scan(kids)
			if _, err := pool.Exec(ctx, `INSERT INTO media_items (content_id, type, title, status, genres) VALUES ($1, $2, $1, 'matched', '{}')`, late, tc.itemType); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = $1`, late) })
			lateFile, err := repo.GetByPath(ctx, latePath)
			if err != nil {
				t.Fatal(err)
			}
			if err := repo.UpdateContentID(ctx, lateFile.ID, latePath, late); err != nil {
				t.Fatal(err)
			}
			memberships := catalog.NewLibraryItemRepository(pool)
			if tc.itemType == "movie" {
				err = memberships.UpsertForMovieFile(ctx, late, parent.ID, lateFile.ID)
			} else {
				err = memberships.Upsert(ctx, late, parent.ID, time.Now())
			}
			if err != nil {
				t.Fatal(err)
			}
			listed, err := memberships.GetByItem(ctx, late)
			if err != nil {
				t.Fatal(err)
			}
			if len(listed) != 2 || listed[0].MediaFolderID != parent.ID || listed[1].MediaFolderID != kids.ID {
				t.Errorf("after Kids took the file during a match: listed in %+v, want libraries %d and %d", listed, parent.ID, kids.ID)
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

// The parent owns the shared files, and Kids still stops listing a title once
// its file is deleted or a new match takes the file to another title. An
// unreachable Kids folder proves nothing and keeps its titles' claims.
func TestOverlappingLibrariesDropGoneTitlesDB(t *testing.T) {
	ctx := t.Context()
	pool := newScannerTestPool(t)
	root := t.TempDir()
	kidsRoot := filepath.Join(root, "Kids")
	gonePath := filepath.Join(kidsRoot, "Gone", "Season 01", "Gone - S01E01.mkv")
	rematchedPath := filepath.Join(kidsRoot, "Rematched", "Season 01", "Rematched - S01E01.mkv")
	writeRelinkTestMedia(t, gonePath, 1)
	writeRelinkTestMedia(t, rematchedPath, 2)

	prefix := fmt.Sprintf("overlap-gone-%d", time.Now().UnixNano())
	repo := NewFileRepository(pool)
	scanner := NewScanner(repo, "", nil, 2, false, time.Hour)
	library := func(name, path string) *models.MediaFolder {
		id := seedDeadRootTestFolder(t, pool, "series", prefix+name)
		if _, err := pool.Exec(ctx, `INSERT INTO media_folder_paths (media_folder_id, path) VALUES ($1, $2)`, id, path); err != nil {
			t.Fatal(err)
		}
		return &models.MediaFolder{ID: id, Type: "series", Paths: []string{path}, Enabled: true}
	}
	parent, kids := library("-parent", root), library("-kids", kidsRoot)
	scan := func(folder *models.MediaFolder) {
		t.Helper()
		if result, err := scanner.ScanFolder(ctx, folder); err != nil || result.Errors != 0 {
			t.Fatalf("scan library %d: %v, result %+v", folder.ID, err, result)
		}
	}
	addItem := func(id string) {
		t.Helper()
		if _, err := pool.Exec(ctx, `INSERT INTO media_items (content_id, type, title, status, genres) VALUES ($1, 'series', $1, 'matched', '{}')`, id); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = $1`, id) })
	}
	match := func(path, id string) *models.MediaFile {
		t.Helper()
		addItem(id)
		file, err := repo.GetByPath(ctx, path)
		if err != nil {
			t.Fatal(err)
		}
		if err := catalog.NewGroupClaimRepository(pool).ClaimAndRelinkFiles(ctx, parent.ID, file.GroupKeyVersion, file.ContentGroupKey, id, file); err != nil {
			t.Fatal(err)
		}
		return file
	}
	memberships := catalog.NewLibraryItemRepository(pool)
	listed := func(id string) []int {
		t.Helper()
		rows, err := memberships.GetByItem(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		ids := []int{}
		for _, row := range rows {
			ids = append(ids, row.MediaFolderID)
		}
		slices.Sort(ids)
		return ids
	}
	both := []int{parent.ID, kids.ID}

	scan(kids)
	scan(parent)
	gone, first, second := prefix+"-gone", prefix+"-first", prefix+"-second"
	match(gonePath, gone)
	file := match(rematchedPath, first)
	for _, id := range []string{gone, first} {
		if got := listed(id); !slices.Equal(got, both) {
			t.Fatalf("%s is listed in %v, want %v", id, got, both)
		}
	}

	addItem(second)
	_, replaced, err := repo.UpdateContentIDByObservedRootPath(ctx, parent.ID, file.ObservedRootPath, second)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := memberships.ReconcileRelinkedItems(ctx, parent.ID, replaced); err != nil {
		t.Fatal(err)
	}
	if err := memberships.Upsert(ctx, second, parent.ID, time.Now()); err != nil {
		t.Fatal(err)
	}
	if got := listed(first); len(got) != 0 {
		t.Errorf("after its file went to another title, the old title is listed in %v", got)
	}
	if got := listed(second); !slices.Equal(got, both) {
		t.Errorf("the new title is listed in %v, want %v", got, both)
	}

	// Offline: the scan may fail or finish, but it drops nothing.
	offline := kidsRoot + "-offline"
	if err := os.Rename(kidsRoot, offline); err != nil {
		t.Fatal(err)
	}
	_, _ = scanner.ScanFolder(ctx, kids)
	if file, err := repo.GetByPath(ctx, gonePath); err != nil || !catalog.FileInLibraries(file, []int{kids.ID}) {
		t.Errorf("an offline Kids folder dropped its claim: %+v, %v", file, err)
	}
	// A dropped mount can also leave an empty folder.
	if err := os.Mkdir(kidsRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	_, _ = scanner.ScanFolder(ctx, kids)
	if file, err := repo.GetByPath(ctx, gonePath); err != nil || !catalog.FileInLibraries(file, []int{kids.ID}) {
		t.Errorf("an empty Kids folder dropped its claim: %+v, %v", file, err)
	}
	if err := os.Remove(kidsRoot); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(offline, kidsRoot); err != nil {
		t.Fatal(err)
	}

	if err := os.RemoveAll(filepath.Join(kidsRoot, "Gone")); err != nil {
		t.Fatal(err)
	}
	scan(kids)
	if got := listed(gone); slices.Contains(got, kids.ID) {
		t.Errorf("a full Kids scan after the file was deleted still lists its title in %v", got)
	}
}

// The parent owns the shared file when a new ignore rule leaves the Kids folder
// out of it. Its next scan gives the file to Kids, which plays it without a scan
// of its own. A file gone from disk is still marked missing for both.
func TestOverlappingLibraryKeepsFileItsOwnerIgnoresDB(t *testing.T) {
	for _, tc := range []struct {
		name, kind, itemType, ext string
		// emptied leaves the parent nothing else to walk, and its cleanup is
		// confirmed, which deletes unseen files at once.
		emptied bool
	}{
		{name: "movies", kind: "movies", itemType: "movie", ext: ".mkv"},
		{name: "movies, confirmed empty cleanup", kind: "movies", itemType: "movie", ext: ".mkv", emptied: true},
		{name: "series", kind: "series", itemType: "series", ext: ".mkv"},
		{name: "ebooks", kind: "ebooks", itemType: "ebook", ext: ".epub"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			pool := newScannerTestPool(t)
			root := t.TempDir()
			kidsRoot := filepath.Join(root, "Kids")
			shared, gone := filepath.Join(kidsRoot, "Shared (1995)", "Shared (1995)"+tc.ext), filepath.Join(kidsRoot, "Gone (1996)", "Gone (1996)"+tc.ext)
			if tc.itemType == "series" {
				shared = filepath.Join(kidsRoot, "Shared", "Season 01", "Shared - S01E01.mkv")
				gone = filepath.Join(kidsRoot, "Gone", "Season 01", "Gone - S01E01.mkv")
			}
			paths := []string{shared, gone}
			if !tc.emptied {
				paths = append(paths, filepath.Join(root, "Other (1990)", "Other (1990)"+tc.ext))
			}
			for i, path := range paths {
				if tc.itemType != "ebook" {
					writeRelinkTestMedia(t, path, byte(i+1))
				} else if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				} else if err := os.WriteFile(path, testEbookBytes(t, fmt.Sprintf("Book %d", i), "Hal Writer"), 0o600); err != nil {
					t.Fatal(err)
				}
			}

			prefix := fmt.Sprintf("overlap-ignore-%d", time.Now().UnixNano())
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
				scan := scanner.ScanFolder
				if tc.itemType == "ebook" {
					scan = scanner.ScanEbookFolder
				}
				if result, err := scan(ctx, folder); err != nil || result.Errors != 0 {
					t.Fatalf("scan library %d: %v, result %+v", folder.ID, err, result)
				}
			}
			scan(kids)
			scan(parent)
			for i, path := range []string{shared, gone} {
				if tc.itemType == "ebook" {
					break // the scan itself catalogs books
				}
				id := fmt.Sprintf("%s-%d", prefix, i)
				if _, err := pool.Exec(ctx, `INSERT INTO media_items (content_id, type, title, status, genres) VALUES ($1, $2, $1, 'matched', '{}')`, id, tc.itemType); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = $1`, id) })
				file, err := repo.GetByPath(ctx, path)
				if err != nil {
					t.Fatal(err)
				}
				if err := repo.UpdateContentID(ctx, file.ID, path, id); err != nil {
					t.Fatal(err)
				}
				if err := catalog.NewLibraryItemRepository(pool).Upsert(ctx, id, parent.ID, time.Now()); err != nil {
					t.Fatal(err)
				}
				if tc.itemType == "series" {
					if _, err := pool.Exec(ctx, `INSERT INTO episodes (content_id, series_id, season_number, episode_number, title) VALUES ($1 || '-e1', $1, 1, 1, 'One')`, id); err != nil {
						t.Fatal(err)
					}
					if err := repo.UpdateEpisodeLink(ctx, file.ID, path, id+"-e1", 1, 1); err != nil {
						t.Fatal(err)
					}
				}
			}
			before, err := repo.GetByPath(ctx, shared)
			if err != nil {
				t.Fatal(err)
			}
			if before.MediaFolderID != parent.ID {
				t.Fatalf("library %d owns the shared file, want the parent %d", before.MediaFolderID, parent.ID)
			}

			if err := os.WriteFile(filepath.Join(root, ".siloignore"), []byte("Kids\nKids-away\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			confirmCleanup := func() {
				t.Helper()
				if !tc.emptied {
					return
				}
				if _, err := pool.Exec(ctx, `UPDATE media_folders SET allow_empty_cleanup_once = true WHERE id = $1`, parent.ID); err != nil {
					t.Fatal(err)
				}
			}
			unchanged := func(step string) {
				t.Helper()
				file, err := repo.GetByPath(ctx, shared)
				if err != nil {
					t.Fatalf("%s: %v", step, err)
				}
				if file.ID != before.ID || file.MediaFolderID != parent.ID || file.MissingSince != nil {
					t.Fatalf("%s: library %d holds the file, missing since %v, want present in %d", step, file.MediaFolderID, file.MissingSince, parent.ID)
				}
			}

			// The row moved after a scan listed it at another path.
			if held, err := catalog.HandOffSharedFiles(ctx, pool, parent.ID, map[int]string{before.ID: gone}, nil); err != nil || len(held) != 0 {
				t.Fatalf("hand off a moved row: held %v, %v", held, err)
			}
			unchanged("moved row")

			// A folder that cannot be read, here a link to itself, proves nothing.
			if err := os.Rename(kidsRoot, kidsRoot+"-away"); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(kidsRoot, kidsRoot); err != nil {
				t.Fatal(err)
			}
			confirmCleanup()
			unreadableScan := scanner.ScanFolder
			if tc.itemType == "ebook" {
				unreadableScan = scanner.ScanEbookFolder
			}
			if _, err := unreadableScan(ctx, parent); err != nil {
				t.Fatal(err)
			}
			unchanged("unreadable folder")
			if err := os.Remove(kidsRoot); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(kidsRoot+"-away", kidsRoot); err != nil {
				t.Fatal(err)
			}

			if err := os.Remove(gone); err != nil {
				t.Fatal(err)
			}
			confirmCleanup()
			scan(parent)

			after, err := repo.GetByPath(ctx, shared)
			if err != nil {
				t.Fatal(err)
			}
			if after.ID != before.ID || after.MissingSince != nil ||
				!catalog.FileAllowedByAccess(after, catalog.AccessFilter{AllowedLibraryIDs: []int{kids.ID}}) {
				t.Errorf("Kids lost the file the parent now ignores: %+v", after)
			}
			if catalog.FileInLibraries(after, []int{parent.ID}) {
				t.Error("the parent still holds a file it ignores")
			}
			var listed []int
			if err := pool.QueryRow(ctx, `SELECT array_agg(media_folder_id) FROM media_item_libraries WHERE content_id = $1`, before.ContentID).Scan(&listed); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(listed, []int{kids.ID}) {
				t.Errorf("the title is listed in %v, want only Kids (%d)", listed, kids.ID)
			}
			if tc.itemType == "series" {
				if err := pool.QueryRow(ctx, `SELECT array_agg(media_folder_id) FROM episode_libraries WHERE episode_id = $1`, before.ContentID+"-e1").Scan(&listed); err != nil {
					t.Fatal(err)
				}
				if !slices.Equal(listed, []int{kids.ID}) {
					t.Errorf("the episode is listed in %v, want only Kids (%d)", listed, kids.ID)
				}
			}
			if file, err := repo.GetByPath(ctx, gone); err == nil && file.MissingSince == nil {
				t.Errorf("a file gone from disk is still present: %+v", file)
			}
		})
	}
}

// Clearing a shared file's links takes its episode out of every library that
// only had that file.
func TestClearedLinksLeaveSharingLibrariesDB(t *testing.T) {
	ctx := t.Context()
	pool := newScannerTestPool(t)
	series := fmt.Sprintf("overlap-clear-%d", time.Now().UnixNano())
	owner := seedDeadRootTestFolder(t, pool, "series", series+"-owner")
	sharing := seedDeadRootTestFolder(t, pool, "series", series+"-sharing")
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = $1`, series)
	})
	for _, step := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO media_items (content_id, type, title, status, genres) VALUES ($1, 'series', $1, 'matched', '{}')`, []any{series}},
		{`INSERT INTO episodes (content_id, series_id, season_number, episode_number, title) VALUES ($1 || '-e1', $1, 1, 1, 'One')`, []any{series}},
		{`INSERT INTO media_files (media_folder_id, content_id, episode_id, season_number, episode_number, file_path, shared_library_ids)
			VALUES ($2, $1, $1 || '-e1', 1, 1, '/' || $1 || '/e1.mkv', ARRAY[$3::int])`, []any{series, owner, sharing}},
		{`INSERT INTO episode_libraries (episode_id, media_folder_id) VALUES ($1 || '-e1', $2), ($1 || '-e1', $3)`, []any{series, owner, sharing}},
	} {
		if _, err := pool.Exec(ctx, step.sql, step.args...); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := NewFileRepository(pool).ClearContentLinksByPathPrefix(ctx, owner, "/"+series); err != nil {
		t.Fatal(err)
	}
	var listed []int
	if err := pool.QueryRow(ctx, `SELECT COALESCE(array_agg(media_folder_id), '{}') FROM episode_libraries WHERE episode_id = $1`, series+"-e1").Scan(&listed); err != nil {
		t.Fatal(err)
	}
	if len(listed) != 0 {
		t.Errorf("the unlinked episode is still listed in %v", listed)
	}
}
