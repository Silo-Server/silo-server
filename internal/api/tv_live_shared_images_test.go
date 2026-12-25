package api

import (
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/artworkurl"
	"github.com/Silo-Server/silo-server/internal/blobstore"
	"github.com/Silo-Server/silo-server/internal/blobstore/blobstoretest"
)

// TV images use the shared store only when artwork is in object storage:
// a local artwork root is one host's, which another server cannot read.
func TestTVImagesAreSharedOnlyWithObjectStorage(t *testing.T) {
	store := blobstoretest.New()
	resolver := artworkurl.NewServerResolver(artworkurl.NewSigner("secret", 0))
	deps := func(backend string) Dependencies {
		return Dependencies{DB: &pgxpool.Pool{}, Blobs: blobstore.Stores{Assets: store}, ArtworkResolver: resolver, ArtworkBackend: backend}
	}
	if liveTVSharedImages(deps(blobstore.BackendLocal)) != nil {
		t.Error("shared with a local artwork store")
	}
	if shared := liveTVSharedImages(deps(blobstore.BackendS3)); shared == nil || shared.Store != store {
		t.Errorf("with S3 artwork: %+v", shared)
	}
	if liveTVFormerImages(deps(blobstore.BackendS3)) != nil || liveTVFormerImages(deps(blobstore.BackendLocal)) == nil {
		t.Error("a former store is let go only where the store is not shared")
	}
}
