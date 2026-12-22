package handlers

import (
	"context"
	"errors"
	"testing"

	"github.com/Silo-Server/silo-server/internal/blobstore"
)

// The legacy poster is deleted after the row update has committed. A client
// that disconnects then must not cancel the delete, or the object stays: no
// collector row covers a legacy name and the storage sweep skips the prefix.
func TestLegacyLibraryPosterDeleteOutlivesTheRequest(t *testing.T) {
	store, err := blobstore.NewFilesystem(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const key = "library-posters/7.png"
	if err := store.Put(context.Background(), key, []byte("poster")); err != nil {
		t.Fatal(err)
	}
	h := &LibraryHandler{ArtworkStore: store}

	request, cancel := context.WithCancel(context.Background())
	cancel()
	h.deleteLegacyLibraryPoster(request, 7, key)

	if _, err := store.Stat(context.Background(), key); !errors.Is(err, blobstore.ErrNotFound) {
		t.Fatalf("legacy poster after the delete: Stat error = %v, want not found", err)
	}
}
