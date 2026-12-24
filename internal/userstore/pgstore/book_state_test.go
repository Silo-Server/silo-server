package pgstore

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/collectionutil"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// The store cannot import the catalog's expressions, and must not drift from them.
func TestStateOfSQLIsTheCatalogs(t *testing.T) {
	if got, want := stateOfSQL("$3"), catalog.BookIDSQL("$3::text"); got != want {
		t.Fatalf("stateOfSQL = %s, want catalog.BookIDSQL's %s", got, want)
	}
	if got, want := booksOfSQL("$3"), catalog.BooksOfEditionsSQL("$3::text[]"); got != want {
		t.Fatalf("booksOfSQL = %s, want catalog.BooksOfEditionsSQL's %s", got, want)
	}
}

// Every list operation that names an edition acts on its book and answers with
// the ID it was given. Skips unless SILO_TEST_DATABASE_URL is set.
func TestListsKeepBooksDB(t *testing.T) {
	pool := testPool(t)
	ctx := t.Context()
	userID := seedTestUser(t, pool, "lists-keep-books")
	store := newStore(pool, userID)
	const profile = "p1"
	prefix := fmt.Sprintf("lists-keep-books-%d", userID)
	book, audiobook, ebook, movie := prefix+"-book", prefix+"-audio", prefix+"-ebook", prefix+"-movie"
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id LIKE $1`, prefix+"%")
	})
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	for id, kind := range map[string]string{book: "book", audiobook: "audiobook", ebook: "ebook", movie: "movie"} {
		_, err := pool.Exec(ctx, `INSERT INTO media_items (content_id, type, title) VALUES ($1, $2, 'The Long Road')`, id, kind)
		must(err)
	}
	for _, id := range []string{audiobook, ebook} {
		_, err := pool.Exec(ctx, `INSERT INTO book_editions (edition_content_id, work_content_id, link_source) VALUES ($1, $2, 'manual')`, id, book)
		must(err)
	}

	all := []string{audiobook, ebook, book, movie}
	for name, list := range map[string]struct {
		update func(ctx context.Context, profileID string, add, remove []string, at time.Time) ([]string, []string, error)
		read   func(ctx context.Context, profileID string, ids []string) (map[string]bool, error)
	}{
		"favorites":      {store.UpdateFavoritesBatch, store.ListFavoritesByMediaItems},
		"watchlist":      {store.UpdateWatchlistBatch, store.ListWatchlistByMediaItems},
		"not interested": {store.UpdateNotInterestedBatch, store.ListNotInterestedByMediaItems},
	} {
		sorted := func(ids ...string) []string { slices.Sort(ids); return ids }
		added, _, err := list.update(ctx, profile, []string{audiobook, ebook, movie}, nil, time.Now())
		must(err)
		if got := sorted(added...); !slices.Equal(got, sorted(audiobook, ebook, movie)) {
			t.Fatalf("%s: added %q, want the IDs of the request", name, got)
		}
		listed, err := list.read(ctx, profile, all)
		must(err)
		if len(listed) != 4 {
			t.Fatalf("%s lists %v, want the movie and the book by each of its IDs", name, listed)
		}
		if again, _, err := list.update(ctx, profile, []string{ebook}, nil, time.Now()); err != nil || len(again) > 0 {
			t.Fatalf("%s: added %q again, %v", name, again, err)
		}
		_, removed, err := list.update(ctx, profile, nil, []string{ebook}, time.Now())
		must(err)
		if !slices.Equal(removed, []string{ebook}) {
			t.Fatalf("%s: removed %q, want %q", name, removed, ebook)
		}
		if listed, err = list.read(ctx, profile, all); err != nil || len(listed) != 1 || !listed[movie] {
			t.Fatalf("%s lists %v, %v after the removal, want the movie", name, listed, err)
		}
	}

	if _, err := store.AddFavorite(ctx, profile, audiobook); err != nil {
		t.Fatal(err)
	}
	if _, err := store.AddToWatchlist(ctx, profile, ebook); err != nil {
		t.Fatal(err)
	}
	must(store.SetProgressAt(ctx, profile, audiobook, 0, 100, true, time.Now()))
	flags, _, err := store.ItemUserFlags(ctx, profile, all, all, []string{audiobook, ebook})
	must(err)
	on := userstore.ItemUserFlags{Favorite: true, InWatchlist: true}
	finished := on
	finished.Played = true
	if flags[audiobook] != finished || flags[ebook] != on || flags[book] != on {
		t.Fatalf("flags = %+v, want the book's lists on each edition and its own played state", flags)
	}
	if entry, err := store.GetFavorite(ctx, profile, ebook); err != nil || entry == nil || entry.MediaItemID != ebook {
		t.Fatalf("favorite by the ebook = %+v, %v", entry, err)
	}
	if progress, err := store.ListProgressFiltered(ctx, profile, "completed", []string{"book"}, nil, 10, 0); err != nil || len(progress) != 1 || progress[0].MediaItemID != audiobook {
		t.Fatalf("progress on books = %+v, %v; want the audiobook", progress, err)
	}

	shelf, err := store.CreateCollection(ctx, userstore.CreateCollectionInput{CreatorProfileID: profile, Name: "Shelf"})
	must(err)
	members := func() []string {
		t.Helper()
		items, err := store.ListCollectionItems(ctx, shelf.ID)
		must(err)
		var ids []string
		for _, item := range items {
			ids = append(ids, item.MediaItemID)
		}
		return ids
	}
	if added, err := store.AppendCollectionItems(ctx, shelf.ID, []string{movie, ebook, audiobook}); err != nil || !slices.Equal(added, []string{movie, ebook, audiobook}) {
		t.Fatalf("appended %q, %v", added, err)
	}
	must(store.AddCollectionItem(ctx, shelf.ID, audiobook, 9))
	must(store.ReorderCollectionItems(ctx, shelf.ID, []string{ebook, movie}))
	if got := members(); !slices.Equal(got, []string{book, movie}) {
		t.Fatalf("members = %q, want the book once, then the movie", got)
	}
	if err := store.ReorderCollectionItems(ctx, shelf.ID, []string{ebook}); !errors.Is(err, collectionutil.ErrOrderedIDsMismatch) {
		t.Fatalf("an incomplete order = %v, want it refused", err)
	}
	if holding, err := store.ManualCollectionsHolding(ctx, profile, audiobook); err != nil || !slices.Equal(holding, []string{shelf.ID}) {
		t.Fatalf("collections holding the audiobook = %q, %v", holding, err)
	}
	must(store.RemoveCollectionItem(ctx, shelf.ID, audiobook))
	if got := members(); !slices.Equal(got, []string{movie}) {
		t.Fatalf("members after a removal = %q", got)
	}
	must(store.ReplaceCollectionItems(ctx, shelf.ID, []userstore.CollectionItemReplacement{{MediaItemID: audiobook}, {MediaItemID: ebook, Position: 1}}))
	if got := members(); !slices.Equal(got, []string{book}) {
		t.Fatalf("members after a replacement = %q", got)
	}
	if added, removed, err := store.PatchCollectionItems(ctx, shelf.ID, []string{movie}, []string{ebook}); err != nil || added != 1 || removed != 1 {
		t.Fatalf("patch added %d and removed %d, %v", added, removed, err)
	}
}
