package handlers

import (
	"fmt"
	"slices"
	"testing"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/userstore"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

// TestCollectionPagesContinueFromShownMembersDB: a manual collection's pages
// continue from the last member the viewer was shown, never from a title
// outside its access, and a window of only such titles is skipped rather
// than answered as an empty page.
func TestCollectionPagesContinueFromShownMembersDB(t *testing.T) {
	f := newPagingIntegrationFixture(t)
	ctx := t.Context()
	// f.ids[0] is in a library the viewer can't open.
	order := []string{f.ids[1], f.ids[0], f.ids[2], f.ids[3]}
	want := []string{f.ids[1], f.ids[2], f.ids[3]}
	viewer := catalog.AccessFilter{AllowedLibraryIDs: []int{f.library}}

	type page struct {
		shown []string
		last  *userstore.CollectionItemPosition
		more  bool
	}
	walk := func(t *testing.T, limit int, read func(userstore.CollectionItemsPageOptions) (page, int64, error)) {
		t.Helper()
		var got []string
		opts := userstore.CollectionItemsPageOptions{Limit: limit}
		for range len(order) + 1 {
			p, revision, err := read(opts)
			if err != nil {
				t.Fatal(err)
			}
			got = append(got, p.shown...)
			if !p.more {
				if !slices.Equal(got, want) {
					t.Fatalf("limit %d pages show %v, want %v", limit, got, want)
				}
				return
			}
			if len(p.shown) == 0 || p.last == nil || p.last.MediaItemID != p.shown[len(p.shown)-1] {
				t.Fatalf("limit %d page %v continues from %+v, want its last shown member", limit, p.shown, p.last)
			}
			opts.After, opts.Revision = p.last, revision
		}
		t.Fatalf("limit %d pages never end", limit)
	}

	t.Run("personal", func(t *testing.T) {
		provider := pgstore.NewPostgresProvider(f.pool)
		store, err := provider.ForUser(ctx, f.account)
		if err != nil {
			t.Fatal(err)
		}
		c, err := store.CreateCollection(ctx, userstore.CreateCollectionInput{CreatorProfileID: "viewer", Name: "Mixed", CollectionType: "manual"})
		if err != nil {
			t.Fatal(err)
		}
		for position, id := range order {
			if err := store.AddCollectionItem(ctx, c.ID, id, position); err != nil {
				t.Fatal(err)
			}
		}
		h := NewCollectionHandler(provider)
		h.Executor = &catalog.QueryExecutor{Pool: f.pool}
		h.CollectionOwners = &countingCollectionOwners{}
		for _, limit := range []int{1, 2} {
			walk(t, limit, func(opts userstore.CollectionItemsPageOptions) (page, int64, error) {
				v, err := h.PersonalCollectionItemsPage(ctx, f.account, "viewer", c.ID, viewer, opts, nil)
				p := page{last: v.Last, more: v.HasMore}
				for _, i := range v.Items {
					p.shown = append(p.shown, i.MediaItemID)
				}
				return p, v.Revision, err
			})
		}
	})

	t.Run("library", func(t *testing.T) {
		repo := catalog.NewLibraryCollectionRepository(f.pool)
		c, err := repo.Create(ctx, catalog.CreateLibraryCollectionInput{LibraryID: f.library, LibraryIDs: []int{f.library, f.hidden},
			Slug: fmt.Sprintf("paging-cursor-%d", f.account), Title: "Mixed", CollectionType: "manual", Visibility: "visible"})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_, _ = f.pool.Exec(t.Context(), `DELETE FROM library_collections WHERE id = $1`, c.ID)
		})
		for position, id := range order {
			if err := repo.AddItem(ctx, c.ID, id, position); err != nil {
				t.Fatal(err)
			}
		}
		h := NewLibraryCollectionHandler(repo, nil, catalog.NewItemRepository(f.pool), nil)
		h.FolderRepo = catalog.NewFolderRepository(f.pool)
		for _, limit := range []int{1, 2} {
			walk(t, limit, func(opts userstore.CollectionItemsPageOptions) (page, int64, error) {
				v, err := h.LibraryCollectionItemsPage(ctx, f.library, c.ID, viewer, opts, nil)
				p := page{last: v.Last, more: v.HasMore}
				for _, i := range v.Items {
					p.shown = append(p.shown, i.ContentID)
				}
				return p, v.Revision, err
			})
		}
	})
}
