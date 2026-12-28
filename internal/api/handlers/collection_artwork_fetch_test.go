package handlers

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/blobstore"
	"github.com/Silo-Server/silo-server/internal/s3client"
)

// Resolved links use the address clients download from, which the server may
// be unable to reach. Its own downloads must stay on the storage endpoint.
func TestCollageDownloadsFromTheStorageEndpoint(t *testing.T) {
	storage := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "poster") }))
	defer storage.Close()
	unreachable := httptest.NewServer(http.NotFoundHandler())
	unreachable.Close()
	store := blobstore.NewS3(s3client.NewClient(s3client.BucketConfig{
		Endpoint: storage.URL, SignedEndpoint: unreachable.URL,
		Bucket: "artwork", PathStyle: true, AccessKey: "k", SecretKey: "s",
	}))
	link, _, err := store.DirectURL(t.Context(), "tmdb/movie/1/poster/w500.webp", time.Hour, 0)
	if err != nil {
		t.Fatal(err)
	}
	data, err := collectionCollageComposer{store: store, httpClient: storage.Client()}.fetchImage(t.Context(), link)
	if err != nil || string(data) != "poster" {
		t.Fatalf("fetchImage = %q, %v", data, err)
	}
}
