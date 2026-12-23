package downloads

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Silo-Server/silo-server/internal/blobstore/blobstoretest"
	"github.com/Silo-Server/silo-server/internal/netguard"
)

func TestArtworkFailureLogOmitsThePresignedURL(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		// Go's client quotes a Location it can't parse in its error.
		w.Header().Set("Location", "/poster%zz.jpg?X-Amz-Signature=redirect-secret")
		w.WriteHeader(http.StatusFound)
	}))
	defer upstream.Close()
	s := &Service{httpClient: upstream.Client()}
	err := s.streamArtwork(context.Background(), httptest.NewRecorder(), nil, upstream.URL+"/poster.jpg")
	if !errors.Is(err, ErrAssetUnavailable) {
		t.Fatalf("err = %v", err)
	}

	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	logArtworkUnavailable(context.Background(), "d1", "poster", err)
	logArtworkUnavailable(context.Background(), "d1", "poster", fmt.Errorf("%w: %w", artworkStatusError(http.StatusBadGateway), ErrAssetUnavailable))
	if out := buf.String(); strings.Contains(out, "redirect-secret") || !strings.Contains(out, `"upstream_status":502`) {
		t.Fatalf("log = %s", out)
	}
}

// Artwork that is not on the artwork store, such as a metadata provider's URL
// kept when caching it failed, may not reach the server's own network.
func TestArtworkOffTheStoreStaysOffTheLocalNetwork(t *testing.T) {
	var hits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		_, _ = w.Write([]byte("internal response"))
	}))
	defer upstream.Close()
	store := blobstoretest.NewDirect("http://storage.invalid")
	s := &Service{artworkStore: store} // the production client

	rec := httptest.NewRecorder()
	err := s.streamArtwork(context.Background(), rec, nil, upstream.URL+"/poster.jpg")
	// The refusal is permanent, so it is not reported as worth a retry.
	if !errors.Is(err, ErrAssetNotFound) || errors.Is(err, ErrAssetUnavailable) || !errors.Is(err, netguard.ErrPrivateDestination) {
		t.Fatalf("err = %v, want ErrAssetNotFound from netguard.ErrPrivateDestination", err)
	}
	if hits.Load() != 0 || rec.Body.Len() != 0 {
		t.Fatalf("upstream hits = %d, body %q; want no request", hits.Load(), rec.Body.String())
	}
}
