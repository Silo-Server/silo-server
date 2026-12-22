package apiv2

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	catalogpkg "github.com/Silo-Server/silo-server/internal/catalog"
)

// TestBoxSetReadsIgnoreLibraryWithoutTheMovieDB: a movie page's box set, and
// the synced copy of it that "Also in" leaves out, read as if no library_id
// were sent when that library does not hold the movie or the viewer cannot
// open it. The second must look the same as the first, or the answer would
// tell the viewer what a library they cannot open holds. A library that does
// hold the movie keeps deciding, so one with box sets off shows none.
func TestBoxSetReadsIgnoreLibraryWithoutTheMovieDB(t *testing.T) {
	pool := viewerAccessTestPool(t)
	stamp := time.Now().UnixNano()
	sfx := strconv.FormatInt(stamp, 10)
	franchise := stamp%1_000_000_000 + 3_000_000_000
	own := seedLibrary(t, pool, "box-own-"+sfx)
	unrelated := seedLibrary(t, pool, "box-unrelated-"+sfx)
	boxSetsOff := seedLibrary(t, pool, "box-off-"+sfx)
	private := seedLibrary(t, pool, "box-private-"+sfx)
	movie, sequel := "box-movie-"+sfx, "box-sequel-"+sfx
	collection := "box-synced-" + sfx
	t.Cleanup(func() {
		mustExec(t, pool, `DELETE FROM library_collections WHERE id = $1`, collection)
		mustExec(t, pool, `DELETE FROM media_items WHERE content_id = ANY($1)`, []string{movie, sequel})
		mustExec(t, pool, `DELETE FROM tmdb_movie_collections WHERE tmdb_collection_id = $1`, franchise)
	})
	mustExec(t, pool, `UPDATE media_folders SET box_sets_enabled = true WHERE id = ANY($1)`, []int{own, unrelated, private})
	mustExec(t, pool, `INSERT INTO tmdb_movie_collections (tmdb_collection_id, name, member_tmdb_ids) VALUES ($1, 'Harbor Collection', '{101,102}')`, franchise)
	for i, id := range []string{movie, sequel} {
		mustExec(t, pool, `INSERT INTO media_items (content_id, type, title, status, tmdb_id) VALUES ($1, 'movie', $1, 'matched', $2)`, id, strconv.Itoa(101+i))
		mustExec(t, pool, `INSERT INTO media_item_tmdb_collections (content_id, checked_tmdb_id, tmdb_collection_id) VALUES ($1, $2, $3)`, id, 101+i, franchise)
	}
	mustExec(t, pool, `INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $3), ($2, $3), ($1, $4), ($1, $5)`, movie, sequel, own, boxSetsOff, private)
	mustExec(t, pool, `INSERT INTO library_collections (id, library_id, slug, title, collection_type, visibility, source_config) VALUES ($1, $2, $1, 'Synced copy', 'manual', 'visible', jsonb_build_object('mode', 'tmdb_collection', 'collection_id', $3::bigint))`, collection, own, franchise)
	mustExec(t, pool, `INSERT INTO library_collection_libraries (collection_id, library_id) VALUES ($1, $2)`, collection, own)
	mustExec(t, pool, `INSERT INTO library_collection_items (collection_id, media_item_id, position) VALUES ($1, $2, 0), ($1, $3, 1)`, collection, movie, sequel)

	browseRepo, itemRepo := catalogpkg.NewBrowseRepository(pool), catalogpkg.NewItemRepository(pool)
	resolver := catalogpkg.NewCatalogResolver(browseRepo, itemRepo)
	page := handlers.NewCatalogHandler(resolver, handlers.NewItemsHandler(browseRepo, itemRepo, nil, nil, nil, nil, nil, nil, nil))
	page.SetBoxSetRepository(catalogpkg.NewBoxSetRepository(pool))
	library := handlers.NewLibraryCollectionHandler(catalogpkg.NewLibraryCollectionRepository(pool), nil, itemRepo, nil)
	library.FolderRepo = catalogpkg.NewFolderRepository(pool)
	library.Executor = &catalogpkg.QueryExecutor{Pool: pool}
	access := &presentingCatalogAccess{allowed: []int{own, unrelated, boxSetsOff}}
	deps, _ := catalogDeps(t)
	deps.CatalogAccess = access
	deps.BoxSets = page
	deps.ItemCollections = &handlers.ItemCollections{
		Cards: &handlers.CollectionRowCards{Library: library}, Items: itemRepo, BoxSets: resolver, Browser: page,
	}
	h := newTestHandler(t, deps)
	read := func(kind string, libraryID int, out any) int {
		t.Helper()
		path := Prefix + "/catalog/items/" + movie + "/" + kind
		if libraryID != 0 {
			path += fmt.Sprintf("?library_id=%d", libraryID)
		}
		rec := do(t, h, http.MethodGet, path, "", viewerHeaders())
		if rec.Code == http.StatusOK {
			if err := json.Unmarshal(rec.Body.Bytes(), out); err != nil {
				t.Fatal(err)
			}
		}
		return rec.Code
	}

	for _, tt := range []struct {
		name      string
		libraryID int
		shown     bool
	}{
		{"no", 0, true},
		{"its own", own, true},
		{"an unrelated", unrelated, true},
		{"a private", private, true},
		{"a box-sets-off", boxSetsOff, false},
	} {
		var boxSet CatalogItemBoxSet
		if code := read("box-set", tt.libraryID, &boxSet); code != http.StatusOK {
			t.Fatalf("box set from %s library: status %d", tt.name, code)
		}
		if shown := boxSet.BoxSet != nil; shown != tt.shown {
			t.Errorf("box set from %s library shown = %v, want %v", tt.name, shown, tt.shown)
		} else if shown && (boxSet.BoxSet.LibraryID != IDFromInt(int64(own)) || len(boxSet.BoxSet.Items) != 2) {
			t.Errorf("box set from %s library = library %s with %d movies, want library %d with 2", tt.name, boxSet.BoxSet.LibraryID, len(boxSet.BoxSet.Items), own)
		}
		var alsoIn CatalogItemCollections
		if code := read("collections", tt.libraryID, &alsoIn); code != http.StatusOK {
			t.Fatalf("collections from %s library: status %d", tt.name, code)
		}
		if leftOut := len(alsoIn.Items) == 0; leftOut != tt.shown {
			t.Errorf("synced copy from %s library left out = %v, want %v", tt.name, leftOut, tt.shown)
		}
	}

	// A viewer without a library that holds the movie finds neither read.
	access.allowed = []int{unrelated}
	for _, kind := range []string{"box-set", "collections"} {
		for _, libraryID := range []int{0, own, unrelated, private} {
			if code := read(kind, libraryID, &struct{}{}); code != http.StatusNotFound {
				t.Errorf("%s for a viewer without the movie, library %d: status %d, want 404", kind, libraryID, code)
			}
		}
	}
}
