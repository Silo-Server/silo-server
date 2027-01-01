package apiv2

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/Silo-Server/silo-server/internal/artworkurl"
	"github.com/Silo-Server/silo-server/internal/blobstore"
	"github.com/Silo-Server/silo-server/internal/blobstore/blobstoretest"
)

// Embedding the store keeps the fake focused on the read boundary exercised here.
type artworkReadFailure struct {
	blobstore.Store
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

// failingArtworkStore cannot open an object, or with a body fails after it.
type failingArtworkStore struct {
	blobstore.Store
	body string
}

func (s failingArtworkStore) Get(context.Context, string) (io.ReadCloser, blobstore.ObjectInfo, error) {
	failed := errors.New("read failed")
	if s.body == "" {
		return nil, blobstore.ObjectInfo{}, failed
	}
	body := io.MultiReader(strings.NewReader(s.body), iotest.ErrReader(failed))
	return io.NopCloser(body), blobstore.ObjectInfo{Size: int64(2 * len(s.body))}, nil
}

// A screen asks for dozens of posters at a time, so the access line of a
// served one is at debug level, below what the server stores by default. One
// the server failed to deliver keeps its line at info level: nothing else
// records it.
func TestServedArtworkIsQuietInTheLog(t *testing.T) {
	const key = "tmdb/movies/123/poster/w500.rev.webp"
	store := blobstoretest.New()
	if err := store.Put(t.Context(), key, []byte("RIFF")); err != nil {
		t.Fatal(err)
	}
	signer := artworkurl.NewSigner("test-secret", time.Hour)
	served, _ := signer.Sign(key, time.Now())
	missing, _ := signer.Sign("tmdb/movies/124/poster/w500.rev.webp", time.Now())
	for _, tc := range []struct {
		name   string
		store  blobstore.Store
		url    string
		status int
		left   bool
		level  string
	}{
		{name: "served", store: store, url: served, status: http.StatusOK, level: "DEBUG"},
		{name: "missing", store: store, url: missing, status: http.StatusNotFound, level: "INFO"},
		{name: "bad signature", store: store, url: served + "tampered", status: http.StatusNotFound, level: "INFO"},
		{name: "storage down", store: failingArtworkStore{}, url: served, status: http.StatusServiceUnavailable, level: "INFO"},
		{name: "read fails midway", store: failingArtworkStore{body: "RIFF"}, url: served, status: http.StatusOK, level: "INFO"},
		{name: "client left midway", store: failingArtworkStore{body: "RIFF"}, url: served, status: http.StatusOK, left: true, level: "DEBUG"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			prev := slog.Default()
			slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
			t.Cleanup(func() { slog.SetDefault(prev) })
			ctx, leave := context.WithCancel(t.Context())
			defer leave()
			if tc.left {
				leave()
			}
			rec := httptest.NewRecorder()
			NewHandler(Dependencies{ArtworkStore: tc.store, ArtworkSigner: signer}).ServeHTTP(rec, httptest.NewRequestWithContext(ctx, http.MethodGet, tc.url, nil))
			if rec.Code != tc.status {
				t.Fatalf("status %d, want %d: %s", rec.Code, tc.status, rec.Body.String())
			}
			var levels []string
			for line := range strings.Lines(buf.String()) {
				var entry struct{ Level, Msg string }
				if err := json.Unmarshal([]byte(line), &entry); err != nil {
					t.Fatal(err)
				}
				if entry.Msg == "apiv2 request" {
					levels = append(levels, entry.Level)
				}
			}
			if !slices.Equal(levels, []string{tc.level}) {
				t.Errorf("access lines at %v, want one at %s", levels, tc.level)
			}
		})
	}
}
