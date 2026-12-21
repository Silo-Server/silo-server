package pgstore

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/Silo-Server/silo-server/internal/userstore"
)

func TestPostgresCollectionPatchDB(t *testing.T) {
	pool := testPool(t)
	userID := seedTestUser(t, pool, "collection-patch")
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM user_collection_revisions WHERE user_id = $1`, userID)
	})
	store := newStore(pool, userID)
	ctx := context.Background()

	col, err := store.CreateCollection(ctx, userstore.CreateCollectionInput{
		CreatorProfileID: "patch-owner",
		Name:             "Manual",
		CollectionType:   userstore.CollectionTypeManual,
	})
	if err != nil {
		t.Fatalf("create collection: %v", err)
	}

	added, removed, err := store.PatchCollectionItems(ctx, col.ID, []string{"m1", "m2", "m3"}, nil)
	if err != nil || added != 3 || removed != 0 {
		t.Fatalf("initial patch added=%d removed=%d err=%v", added, removed, err)
	}

	// Idempotent add of existing m2, append m4, remove m1 and absent m99.
	added, removed, err = store.PatchCollectionItems(ctx, col.ID, []string{"m2", "m4"}, []string{"m1", "m99"})
	if err != nil || added != 1 || removed != 1 {
		t.Fatalf("second patch added=%d removed=%d err=%v", added, removed, err)
	}

	items, err := store.ListCollectionItems(ctx, col.ID)
	if err != nil {
		t.Fatalf("list items: %v", err)
	}
	got := make([]string, len(items))
	for i, it := range items {
		got[i] = it.MediaItemID
	}
	if !slices.Equal(got, []string{"m2", "m3", "m4"}) {
		t.Fatalf("items = %v, want [m2 m3 m4]", got)
	}

	if _, _, err := store.PatchCollectionItems(ctx, "missing-col", []string{"m1"}, nil); !errors.Is(err, userstore.ErrCollectionNotFound) {
		t.Fatalf("missing col err = %v, want ErrCollectionNotFound", err)
	}
}
