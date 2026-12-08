package apiv2

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/artworkurl"
	"github.com/Silo-Server/silo-server/internal/blobstore"
	"github.com/Silo-Server/silo-server/internal/blobstore/blobstoretest"
)

func TestArtworkNestedKeyBytesAndRanges(t *testing.T) {
	store, err := blobstore.NewFilesystem(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	key := "tmdb/movies/123/poster/w500.rev.webp"
	if err := store.Put(t.Context(), key, []byte("0123456789")); err != nil {
		t.Fatal(err)
	}
	signer := artworkurl.NewSigner("test-secret", time.Hour)
	h := NewHandler(Dependencies{ArtworkStore: store, ArtworkSigner: signer})
	u, expires := signer.Sign(key, time.Now())
	got := do(t, h, http.MethodGet, u, "", nil)
	if got.Code != 200 || got.Body.String() != "0123456789" {
		t.Fatalf("GET: %d %s", got.Code, got.Body.String())
	}
	var maxAge int64
	cache := got.Header().Get("Cache-Control")
	if _, err := fmt.Sscanf(cache, "private, max-age=%d, immutable", &maxAge); err != nil {
		t.Fatalf("cache = %q", cache)
	}
	// Allow a few seconds around the UTC issuance-window boundary.
	if remaining := int64(time.Until(expires).Seconds()); maxAge < 3600-5 || maxAge > remaining+1 {
		t.Fatalf("max-age = %d, URL remaining lifetime = %ds", maxAge, remaining)
	}
	head := do(t, h, http.MethodHead, u, "", nil)
	if head.Code != 200 || head.Body.Len() != 0 || head.Header().Get("Content-Length") != "10" {
		t.Fatalf("HEAD: %d %v", head.Code, head.Header())
	}
	partial := do(t, h, http.MethodGet, u, "", map[string]string{"Range": "bytes=0-2"})
	if partial.Code != 206 || partial.Body.String() != "012" {
		t.Fatalf("range: %d %s", partial.Code, partial.Body.String())
	}
	cached := do(t, h, http.MethodGet, u, "", map[string]string{"If-None-Match": got.Header().Get("ETag")})
	if cached.Code != 304 {
		t.Fatalf("conditional: %d", cached.Code)
	}
}

// Embedding the store keeps the fake focused on the read boundary exercised here.
type artworkReadFailure struct {
	blobstore.Store
	calls int
}

func (s *artworkReadFailure) Get(context.Context, string) (io.ReadCloser, blobstore.ObjectInfo, error) {
	s.calls++
	return nil, blobstore.ObjectInfo{}, errors.New("storage offline")
}

type artworkRepairRecorder struct {
	paths  []string
	limits []int
}

func (s *artworkRepairRecorder) EnqueueArtworkRepair(_ context.Context, paths []string, limit int) (int, error) {
	s.paths = append(s.paths, paths...)
	s.limits = append(s.limits, limit)
	return len(paths), nil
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
func TestArtworkMissingRevisionEnqueuesOriginalRepair(t *testing.T) {
	store, err := blobstore.NewFilesystem(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	signer := artworkurl.NewSigner("test-secret", time.Hour)
	repair := &artworkRepairRecorder{}
	h := NewHandler(Dependencies{ArtworkStore: store, ArtworkSigner: signer, ArtworkRepair: repair})
	u, _ := signer.Sign("tmdb/movies/123/poster/w500.rev.webp", time.Now())
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		got := do(t, h, method, u, "", nil)
		if got.Code != http.StatusNotFound {
			t.Fatalf("%s status = %d", method, got.Code)
		}
	}
	if len(repair.paths) != 2 {
		t.Fatalf("repair paths = %v", repair.paths)
	}
	for i, p := range repair.paths {
		if p != "tmdb/movies/123/poster/original.rev.webp" || repair.limits[i] != 1 {
			t.Fatalf("repair = %v, limits = %v", repair.paths, repair.limits)
		}
	}
	legacy, _ := signer.Sign("tmdb/movies/123/poster/original.webp", time.Now())
	if got := do(t, h, http.MethodGet, legacy, "", nil); got.Code != http.StatusNotFound {
		t.Fatalf("legacy status = %d", got.Code)
	}
	if len(repair.paths) != 2 {
		t.Fatalf("legacy miss queued repair: %v", repair.paths)
	}
}
func TestArtworkMutableCachePolicy(t *testing.T) {
	store, err := blobstore.NewFilesystem(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	key := "nested/original.webp"
	if err := store.Put(t.Context(), key, []byte("image")); err != nil {
		t.Fatal(err)
	}
	signer := artworkurl.NewSigner("test-secret", time.Hour)
	h := NewHandler(Dependencies{ArtworkStore: store, ArtworkSigner: signer})
	u, _ := signer.Sign(key, time.Now())
	got := do(t, h, http.MethodGet, u, "", nil)
	cache := got.Header().Get("Cache-Control")
	if got.Code != http.StatusOK || cache != "private, no-cache" {
		t.Fatalf("status = %d, cache = %q", got.Code, cache)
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

// The local route sends the class header for a classified key and keeps its own
// header for the rest, on 200 and on 304.
func TestServeArtworkCacheControlByClass(t *testing.T) {
	const hex64 = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	store, err := blobstore.NewFilesystem(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	signer := artworkurl.NewSigner("test-secret", time.Hour)
	h := NewHandler(Dependencies{ArtworkStore: store, ArtworkSigner: signer})
	month := "tmdb/movies/550/poster/w500." + hex64 + ".webp"
	for name, tc := range map[string]struct {
		key  string
		want string // "" means the remaining-lifetime form
	}{
		"Month":          {month, "public, max-age=2592000, immutable"},
		"Month chapter":  {"chapter-images/7/3-" + hex64 + "/w320.webp", "public, max-age=2592000, immutable"},
		"Week":           {"user-collection-images/c1/poster/original." + hex64 + ".webp", "private, max-age=604800, immutable"},
		"collage":        {"collection-images/c1/collage/original.0123456789abcdef.webp", ""},
		"legacy avatar":  {"profile-avatars/1/p/w256.webp", "private, no-cache"},
		"library poster": {"library-posters/3.webp", "private, no-cache"},
		// A versioned library poster is content-addressed: any cache may keep it.
		"versioned library poster": {"library-posters/3/poster/original." + hex64 + ".webp", "public, max-age=2592000, immutable"},
	} {
		t.Run(name, func(t *testing.T) {
			if err := store.Put(t.Context(), tc.key, []byte("image")); err != nil {
				t.Fatal(err)
			}
			u, expires := signer.Sign(tc.key, time.Now())
			got := do(t, h, http.MethodGet, u, "", nil)
			cache := got.Header().Get("Cache-Control")
			if got.Code != http.StatusOK {
				t.Fatalf("status = %d", got.Code)
			}
			if tc.want != "" {
				if cache != tc.want {
					t.Fatalf("Cache-Control = %q, want %q", cache, tc.want)
				}
				return
			}
			var maxAge int64
			if _, err := fmt.Sscanf(cache, "private, max-age=%d, immutable", &maxAge); err != nil {
				t.Fatalf("Cache-Control = %q, want the remaining-lifetime form", cache)
			}
			if remaining := int64(time.Until(expires).Seconds()); maxAge <= 0 || maxAge > remaining+1 {
				t.Fatalf("max-age = %d, URL remaining lifetime = %ds", maxAge, remaining)
			}
		})
	}

	t.Run("304 carries the header", func(t *testing.T) {
		if err := store.Put(t.Context(), month, []byte("image")); err != nil {
			t.Fatal(err)
		}
		u, _ := signer.Sign(month, time.Now())
		first := do(t, h, http.MethodGet, u, "", nil)
		cached := do(t, h, http.MethodGet, u, "", map[string]string{"If-None-Match": first.Header().Get("ETag")})
		if cached.Code != http.StatusNotModified || cached.Header().Get("Cache-Control") != "public, max-age=2592000, immutable" {
			t.Fatalf("conditional: %d %q", cached.Code, cached.Header().Get("Cache-Control"))
		}
	})
}

// In local mode a library poster is replaced in place at one key, so a client
// revalidating with the old ETag gets the new bytes.
func TestServeArtworkReplacedLibraryPosterRevalidates(t *testing.T) {
	const key = "library-posters/3.webp"
	store, err := blobstore.NewFilesystem(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	signer := artworkurl.NewSigner("test-secret", time.Hour)
	h := NewHandler(Dependencies{ArtworkStore: store, ArtworkSigner: signer})
	if err := store.Put(t.Context(), key, []byte("first poster")); err != nil {
		t.Fatal(err)
	}
	u, _ := signer.Sign(key, time.Now())
	first := do(t, h, http.MethodGet, u, "", nil)
	oldTag := first.Header().Get("ETag")
	if first.Code != http.StatusOK || oldTag == "" {
		t.Fatalf("first read: %d, ETag %q", first.Code, oldTag)
	}
	if again := do(t, h, http.MethodGet, u, "", map[string]string{"If-None-Match": oldTag}); again.Code != http.StatusNotModified {
		t.Fatalf("unchanged poster: %d, want 304", again.Code)
	}
	if err := store.Put(t.Context(), key, []byte("a different, longer poster")); err != nil {
		t.Fatal(err)
	}
	replaced := do(t, h, http.MethodGet, u, "", map[string]string{"If-None-Match": oldTag})
	if replaced.Code != http.StatusOK || replaced.Header().Get("ETag") == oldTag || replaced.Body.String() != "a different, longer poster" {
		t.Fatalf("replaced poster: %d, ETag %q (old %q), body %q", replaced.Code, replaced.Header().Get("ETag"), oldTag, replaced.Body.String())
	}
}
