package apiv2

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/artworkurl"
	"github.com/Silo-Server/silo-server/internal/blobstore"
	"github.com/Silo-Server/silo-server/internal/blobstore/blobstoretest"
)

// Embedding the store keeps the fake focused on the read boundary exercised here.
type artworkReadFailure struct {
	blobstore.Store
	calls int
}

func (s *artworkReadFailure) Get(context.Context, string) (io.ReadCloser, blobstore.ObjectInfo, error) {
	panic("unused")
}

func TestArtworkRejectsInvalidSignaturesBeforeStorage(t *testing.T) {
	signer := artworkurl.NewSigner("test-secret", time.Hour)
	store := &artworkReadFailure{}
	h := NewHandler(Dependencies{ArtworkStore: store, ArtworkSigner: signer})
	valid, _ := signer.Sign("nested/original.rev.webp", time.Now())
	// A revisioned URL holds for its 72-hour window plus the TTL.
	expired, _ := signer.Sign("nested/original.rev.webp", time.Now().Add(-74*time.Hour))
	traversal, _ := signer.Sign("nested/../original.rev.webp", time.Now())
	for name, u := range map[string]string{
		"missing query":     Prefix + "/artwork/nested/original.rev.webp",
		"missing signature": strings.Split(valid, "&sig=")[0],
		"invalid signature": valid + "tampered",
		"expired":           expired,
		"signed traversal":  traversal,
	} {
		t.Run(name, func(t *testing.T) {
			got := do(t, h, http.MethodGet, u, "", nil)
			if got.Code != http.StatusNotFound {
				t.Fatalf("status = %d, body = %s", got.Code, got.Body.String())
			}
		})
	}
	if store.calls != 0 {
		t.Fatalf("unauthorized storage reads = %d", store.calls)
	}
}
func TestArtworkRangesOnForwardOnlyStreams(t *testing.T) {
	// S3 bodies are not seekable. Ranges, HEAD, and full reads must still work
	// without buffering the object.
	store := blobstoretest.New()
	key := "tmdb/movies/123/poster/w500.rev.webp"
	if err := store.Put(t.Context(), key, []byte("0123456789")); err != nil {
		t.Fatal(err)
	}
	signer := artworkurl.NewSigner("test-secret", time.Hour)
	h := NewHandler(Dependencies{ArtworkStore: store, ArtworkSigner: signer})
	u, _ := signer.Sign(key, time.Now())
	if got := do(t, h, http.MethodGet, u, "", nil); got.Code != 200 || got.Body.String() != "0123456789" || got.Header().Get("Content-Length") != "10" {
		t.Fatalf("GET: %d %q %v", got.Code, got.Body.String(), got.Header())
	}
	if head := do(t, h, http.MethodHead, u, "", nil); head.Code != 200 || head.Body.Len() != 0 || head.Header().Get("Content-Length") != "10" {
		t.Fatalf("HEAD: %d %v", head.Code, head.Header())
	}
	partial := do(t, h, http.MethodGet, u, "", map[string]string{"Range": "bytes=3-5"})
	if partial.Code != 206 || partial.Body.String() != "345" || partial.Header().Get("Content-Range") != "bytes 3-5/10" {
		t.Fatalf("range: %d %q %v", partial.Code, partial.Body.String(), partial.Header())
	}
	if tail := do(t, h, http.MethodGet, u, "", map[string]string{"Range": "bytes=-2"}); tail.Code != 206 || tail.Body.String() != "89" {
		t.Fatalf("suffix range: %d %q", tail.Code, tail.Body.String())
	}
	if multi := do(t, h, http.MethodGet, u, "", map[string]string{"Range": "bytes=0-1,5-6"}); multi.Code != 200 || multi.Body.String() != "0123456789" {
		t.Fatalf("multi-range: %d %q", multi.Code, multi.Body.String())
	}
	if bad := do(t, h, http.MethodGet, u, "", map[string]string{"Range": "bytes=20-30"}); bad.Code != http.StatusRequestedRangeNotSatisfiable {
		t.Fatalf("unsatisfiable range: %d", bad.Code)
	}
}
