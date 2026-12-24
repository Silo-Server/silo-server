package audiobooks

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Silo-Server/silo-server/internal/audiobooks/abs"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

// Audiobookshelf clients know recordings, not books. Two recordings of one book
// are two members of their collections and playlists, before and after Silo
// links them, while a Silo collection holds the book.
func TestABSCollectionsKeepRecordingsDB(t *testing.T) {
	f := newProgressFixture(t)
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	first, second, work := f.unique+"-1", f.unique+"-2", f.unique+"-book"
	for id, kind := range map[string]string{first: "audiobook", second: "audiobook", work: "book"} {
		_, err := f.pool.Exec(ctx, `INSERT INTO media_items (content_id, type, title) VALUES ($1, $2, 'The Long Road')`, id, kind)
		must(err)
		if id != work {
			defer func() {
				_, _ = f.pool.Exec(context.Background(), `DELETE FROM book_editions WHERE edition_content_id = $1`, id)
			}()
		}
	}
	for _, id := range []string{first, second} {
		_, err := f.pool.Exec(ctx, `INSERT INTO book_editions (edition_content_id, work_content_id, link_source) VALUES ($1, $2, 'manual')`, id, work)
		must(err)
	}

	collections := &ABSCollectionStore{Pool: f.pool}
	collection := abs.Collection{ID: uuid.NewString(), UserID: f.uid, ProfileID: f.profile, Name: "Shelf", IsPublic: true, CreatedAt: time.Now(), UpdatedAt: time.Now()}
	must(collections.CreateCollection(ctx, collection))
	members := func() []string {
		t.Helper()
		items, err := collections.ListCollectionItems(ctx, collection.ID)
		must(err)
		var ids []string
		for _, item := range items {
			ids = append(ids, item.LibraryItemID)
		}
		return ids
	}
	must(collections.AddCollectionItems(ctx, collection.ID, []string{first, second}))
	if got := members(); !slices.Equal(got, []string{first, second}) {
		t.Fatalf("collection = %q, want both recordings", got)
	}
	if changed, err := collections.ReorderCollectionItems(ctx, collection.ID, []string{second, first}); err != nil || !changed {
		t.Fatalf("reorder = %v, %v", changed, err)
	}
	must(collections.RemoveCollectionItems(ctx, collection.ID, []string{first}))
	if got := members(); !slices.Equal(got, []string{second}) {
		t.Fatalf("collection = %q, want the recording that was left", got)
	}

	// The user store shares the table and must leave these rows alone.
	store, err := pgstore.NewPostgresProvider(f.pool).ForUser(ctx, f.account)
	must(err)
	must(store.AddCollectionItem(ctx, collection.ID, first, 5))
	must(store.RemoveCollectionItem(ctx, collection.ID, first))
	if got := members(); !slices.Equal(got, []string{second}) {
		t.Fatalf("collection = %q after a write through the user store", got)
	}

	playlists := &ABSPlaylistStore{Pool: f.pool}
	playlist := abs.Playlist{ID: uuid.NewString(), UserID: f.uid, ProfileID: f.profile, Name: "Queue", CreatedAt: time.Now(), UpdatedAt: time.Now(),
		Items: []abs.PlaylistEntry{{LibraryItemID: first}, {LibraryItemID: second}}}
	must(playlists.CreatePlaylist(ctx, playlist))
	items, err := playlists.ListPlaylistItems(ctx, playlist.ID)
	if err != nil || len(items) != 2 || items[0].LibraryItemID != first || items[1].LibraryItemID != second {
		t.Fatalf("playlist = %+v, %v; want both recordings", items, err)
	}
}
