package userdb

import (
	"fmt"
	"path/filepath"
	"sync"
	"testing"

	"github.com/Silo-Server/silo-server/internal/userstore"
	"github.com/Silo-Server/silo-server/internal/userstore/storetest"
)

func TestSQLiteCollectionAppend(t *testing.T) {
	storetest.RunCollectionAppend(t, newConformanceStore(t))
}

func TestSQLiteCollectionSortPreferenceList(t *testing.T) {
	storetest.RunCollectionSortPreferenceList(t, newConformanceStore(t))
}

// Appends to one collection from several connections at once all land: each
// reads the collection's last position before it writes, so each must hold
// the writer from its start rather than fail with "database is locked".
func TestSQLiteConcurrentCollectionAppends(t *testing.T) {
	db, err := NewUserDB(filepath.Join(t.TempDir(), "user.db"), 1)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	store := NewSQLiteUserStore(db.DB)
	c, err := store.CreateCollection(t.Context(), userstore.CreateCollectionInput{CreatorProfileID: "owner", Name: "Concurrent", CollectionType: userstore.CollectionTypeManual})
	if err != nil {
		t.Fatal(err)
	}
	const writers, each = 4, 25
	var wg sync.WaitGroup
	errs := make(chan error, writers*each)
	for w := range writers {
		wg.Go(func() {
			for i := range each {
				if _, err := store.AppendCollectionItems(t.Context(), c.ID, []string{fmt.Sprintf("w%d-%d", w, i)}); err != nil {
					errs <- err
				}
			}
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent append: %v", err)
	}
	items, err := store.ListCollectionItems(t.Context(), c.ID)
	if err != nil || len(items) != writers*each {
		t.Fatalf("collection holds %d items (%v), want %d", len(items), err, writers*each)
	}
}
