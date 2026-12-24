package catalog

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

// Reads of libraries without books skip the joins that judge books, on the word
// of a snapshot of the library types. The snapshot must count for nothing once a
// library changed, was added since, or it is old, and a book must stay hidden
// even where it is wrong.
func TestReadsOfLibrariesWithoutBooksSkipThemDB(t *testing.T) {
	pool := collectionSortTestPool(t)
	ctx := t.Context()
	folders := NewFolderRepository(pool)
	name := fmt.Sprintf("tracked%d", time.Now().UnixNano())
	add := func(kind string) int {
		t.Helper()
		folder, err := folders.Create(ctx, CreateFolderInput{Type: kind, Name: name + kind, Paths: []string{"/" + name + kind}})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id = $1`, folder.ID) })
		return folder.ID
	}
	movies, books := add("movies"), add("books")

	judgesBooks := func(libraryIDs ...int) bool {
		var conditions []string
		var args []any
		argIdx := 1
		filter := AccessFilter{AllowedLibraryIDs: libraryIDs, DisabledLibraryIDs: []int{-1}}
		ApplyItemAccess("mi", ItemRead{Listed: true, OnePerBook: true}, filter, &conditions, &args, &argIdx)
		return strings.Contains(strings.Join(conditions, " "), "book_editions")
	}
	if !judgesBooks(movies) {
		t.Error("a process that does not track the libraries skipped books")
	}
	t.Cleanup(func() {
		booksLibraries.pool.Store(nil)
		booksLibraries.known.Store(nil)
	})
	TrackBooksLibraries(ctx, pool)
	if judgesBooks(movies) {
		t.Error("a movies library is read as if it held books")
	}
	if !judgesBooks(books) || !judgesBooks(movies, books) || !judgesBooks() {
		t.Error("a read that includes a books library skipped its books")
	}
	if !judgesBooks(movies, add("series")) {
		t.Error("a read of a library added since skipped books")
	}

	TrackBooksLibraries(ctx, pool)
	old := *booksLibraries.known.Load()
	old.loadedAt = old.loadedAt.Add(-booksLibrariesMaxAge)
	booksLibraries.loading.Store(true) // no read in the background
	booksLibraries.known.Store(&old)
	if !judgesBooks(movies) {
		t.Error("an old snapshot still decides")
	}
	booksLibraries.loading.Store(false)

	// A book the snapshot knows nothing about, with nothing but its own empty
	// rating to go by.
	TrackBooksLibraries(ctx, pool)
	if _, err := pool.Exec(ctx, `INSERT INTO media_items (content_id, type, title) VALUES ($1, 'book', '')`, name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = $1`, name) })
	if _, err := pool.Exec(ctx, `INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, name, movies); err != nil {
		t.Fatal(err)
	}
	limited := AccessFilter{AllowedLibraryIDs: []int{movies}}
	limited.MaxAdvisoryAge = 10
	if found, err := NewItemRepository(pool).GetListedByIDsWithAccess(ctx, []string{name}, limited); err != nil || slices.Contains(contentIDsFromMediaItems(found), name) {
		t.Errorf("a book in a library without books is shown: %v", err)
	}
}
