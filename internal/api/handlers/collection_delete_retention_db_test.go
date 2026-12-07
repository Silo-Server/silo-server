package handlers

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/blobstore/blobstoretest"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/metadata"
)

// Deleting an admin collection removes its uploaded poster and backdrop at
// once, but its collages stay readable for the retention period: the collage
// rows' delete trigger queues them for the collector, which owns their
// deletion, so a link issued before the delete still works until it expires.
func TestDeleteAdminCollectionKeepsCollageForCollectorDB(t *testing.T) {
	f := newPagingIntegrationFixture(t)
	ctx := t.Context()
	repo := catalog.NewLibraryCollectionRepository(f.pool)
	h := NewLibraryCollectionHandler(repo, nil, catalog.NewItemRepository(f.pool), nil)
	store := blobstoretest.New()
	h.ArtworkStore = store
	created, err := h.CreateAdminCollection(ctx, AdminCollectionCreate{LibraryID: f.library, Title: "Retained collage", CollectionType: "manual"})
	if err != nil {
		t.Fatal(err)
	}
	id := created.ID
	t.Cleanup(func() {
		_, _ = f.pool.Exec(context.Background(), `DELETE FROM library_collections WHERE id = $1`, id)
		_, _ = f.pool.Exec(context.Background(), `DELETE FROM artwork_revision_gc_candidates WHERE original_path LIKE $1`, "collection-images/"+id+"/%")
	})

	put := func(keys ...string) {
		t.Helper()
		for _, key := range keys {
			if err := store.Put(ctx, key, []byte(key)); err != nil {
				t.Fatal(err)
			}
		}
	}
	rev := strings.Repeat("a", 64)
	posterDir := collectionImageDir(adminCollectionImagePrefix, id, collectionImagePoster)
	backdropDir := collectionImageDir(adminCollectionImagePrefix, id, adminCollectionBackdrop)
	collageDir := collectionCollageDir(adminCollectionImagePrefix, id)
	poster := fmt.Sprintf("%s/original.%s.webp", posterDir, rev)
	backdrop := fmt.Sprintf("%s/original.%s.webp", backdropDir, rev)
	const collageKey = "1111111111111111"
	collage := fmt.Sprintf("%s/original.%s.webp", collageDir, collageKey)
	collageObjects := []string{
		collage,
		fmt.Sprintf("%s/w500.%s.webp", collageDir, collageKey),
		fmt.Sprintf("%s/w300.%s.webp", collageDir, collageKey),
	}
	put(poster, fmt.Sprintf("%s/w300.%s.webp", posterDir, rev), backdrop, fmt.Sprintf("%s/w300.%s.webp", backdropDir, rev))
	put(collageObjects...)
	if err := repo.Update(ctx, catalog.UpdateLibraryCollectionInput{ID: id, PosterURL: &poster, BackdropURL: &backdrop}); err != nil {
		t.Fatal(err)
	}
	if err := repo.SaveCollectionCollage(ctx, catalog.CollectionCollage{
		CollectionCollageRef: catalog.CollectionCollageRef{CollectionID: id, Key: collageKey},
		Path:                 collage,
	}); err != nil {
		t.Fatal(err)
	}

	if err := h.deleteServerCollection(ctx, id); err != nil {
		t.Fatalf("deleteServerCollection: %v", err)
	}

	for _, dir := range []string{posterDir, backdropDir} {
		left, _, err := store.List(ctx, dir+"/", "", 10)
		if err != nil {
			t.Fatal(err)
		}
		if len(left) != 0 {
			t.Errorf("%s keeps %d objects after the delete, want none", dir, len(left))
		}
	}
	for _, key := range collageObjects {
		if _, err := store.Stat(ctx, key); err != nil {
			t.Errorf("collage object %s is gone right after the delete: %v", key, err)
		}
	}
	var onTime bool
	if err := f.pool.QueryRow(ctx, `
		SELECT not_before BETWEEN NOW() + interval '75 hours 59 minutes' AND NOW() + interval '76 hours 1 minute'
		FROM artwork_revision_gc_candidates WHERE original_path = $1`, collage).Scan(&onTime); err != nil {
		t.Fatalf("the collage is not queued for the collector: %v", err)
	}
	if !onTime {
		t.Error("the collage is queued for a deadline other than 76 hours out")
	}
	if t.Failed() {
		return
	}

	// Once the deadline passes, one collector pass deletes the collage.
	if _, err := f.pool.Exec(ctx, `
		UPDATE artwork_revision_gc_candidates
		SET not_before = NOW() - interval '1 second', next_attempt_at = NOW() - interval '1 second'
		WHERE original_path = $1`, collage); err != nil {
		t.Fatal(err)
	}
	runCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if _, err := metadata.NewArtworkRevisionGarbageCollector(f.pool, store).Run(runCtx); err != nil {
		t.Fatalf("collector pass: %v", err)
	}
	for _, key := range collageObjects {
		if _, err := store.Stat(ctx, key); err == nil {
			t.Errorf("collage object %s survives the collector pass", key)
		}
	}
}
