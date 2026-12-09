package artworkserve

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Silo-Server/silo-server/internal/blobstore"
	"github.com/Silo-Server/silo-server/internal/blobstore/blobstoretest"
)

const hex64 = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// countingStore counts the reads Serve makes, so a refused key is shown to
// reach no store call at all.
type countingStore struct {
	*blobstoretest.Memory
	gets, stats int
}

func (s *countingStore) Get(ctx context.Context, key string) (io.ReadCloser, blobstore.ObjectInfo, error) {
	s.gets++
	return s.Memory.Get(ctx, key)
}

func (s *countingStore) Stat(ctx context.Context, key string) (blobstore.ObjectInfo, error) {
	s.stats++
	return s.Memory.Stat(ctx, key)
}

// repairRecorder keeps every path a repair was queued for.
type repairRecorder struct{ paths []string }

func (r *repairRecorder) EnqueueArtworkRepair(_ context.Context, paths []string, _ int) (int, error) {
	r.paths = append(r.paths, paths...)
	return len(paths), nil
}

// serveOnce serves key through Serve and reports the status each caller's own
// error renderer wrote: 404 for NotFound, 503 for Unavailable.
func serveOnce(store blobstore.Store, repair Repairer, key string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	Serve(rec, req, store, repair, key, func() string { return "private, no-cache" }, Errors{
		NotFound: func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "not found", http.StatusNotFound) },
		Unavailable: func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
		},
	})
	return rec
}

// A key the server never serves reaches no store call and no repair, whatever
// the caller signed.
func TestServeRefusesUnservedAndInvalidKeys(t *testing.T) {
	for name, key := range map[string]string{
		"backup namespace":           "backups/x/movies/1/poster/original." + hex64 + ".webp",
		"backup namespace, own case": "Backups/x/movies/1/poster/original." + hex64 + ".webp",
		"diagnostics, upper case":    "DIAGNOSTICS/x/poster/original." + hex64 + ".webp",
		"traversal":                  "../etc/passwd",
		"empty":                      "",
	} {
		t.Run(name, func(t *testing.T) {
			store := &countingStore{Memory: blobstoretest.New()}
			repair := &repairRecorder{}
			if Servable(key) {
				t.Errorf("Servable(%q) = true, want false", key)
			}
			rec := serveOnce(store, repair, key)
			if rec.Code != http.StatusNotFound {
				t.Errorf("Serve(%q) answered %d, want %d", key, rec.Code, http.StatusNotFound)
			}
			if store.gets != 0 || store.stats != 0 {
				t.Errorf("Serve(%q) made %d Get and %d Stat calls, want none", key, store.gets, store.stats)
			}
			if len(repair.paths) != 0 {
				t.Errorf("Serve(%q) queued repairs %v, want none", key, repair.paths)
			}
		})
	}
}

// Only a catalog key has a source to fetch again: a missing upload, avatar or
// library poster answers 404 and queues nothing.
func TestServeQueuesRepairOnlyForCatalogKeys(t *testing.T) {
	catalogVariant := "movies/1/poster/w500." + hex64 + ".webp"
	for name, tc := range map[string]struct {
		key  string
		want []string
	}{
		"catalog variant":            {catalogVariant, []string{"movies/1/poster/original." + hex64 + ".webp"}},
		"admin collection upload":    {"collection-images/c1/poster/original." + hex64 + ".webp", nil},
		"avatar named by a revision": {"profile-avatars/1/p/w256." + hex64 + ".webp", nil},
		"versioned library poster":   {"library-posters/5/poster/original." + hex64 + ".webp", nil},
	} {
		t.Run(name, func(t *testing.T) {
			store := &countingStore{Memory: blobstoretest.New()}
			repair := &repairRecorder{}
			rec := serveOnce(store, repair, tc.key)
			if rec.Code != http.StatusNotFound {
				t.Errorf("Serve(%q) of a missing object answered %d, want %d", tc.key, rec.Code, http.StatusNotFound)
			}
			if len(repair.paths) != len(tc.want) || (len(tc.want) == 1 && repair.paths[0] != tc.want[0]) {
				t.Errorf("Serve(%q) queued repairs %v, want %v", tc.key, repair.paths, tc.want)
			}
		})
	}
}

// A store without conditional reads leaves the range to ServeContent, which
// answers bytes=-0 with an empty 206. Silo answers 416 as it does on S3, after
// the preconditions.
func TestServeLocalUnsatisfiableRangeAfterPreconditions(t *testing.T) {
	store := blobstoretest.New()
	key := "tmdb/movies/550/poster/w500." + hex64 + ".webp"
	payload := []byte("RIFF....WEBPdata")
	if err := store.Put(t.Context(), key, payload); err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		headers      map[string]string
		status       int
		contentRange string
	}{
		"empty suffix":            {map[string]string{"Range": "bytes=-0"}, http.StatusRequestedRangeNotSatisfiable, "bytes */16"},
		"descending":              {map[string]string{"Range": "bytes=9-3"}, http.StatusRequestedRangeNotSatisfiable, "bytes */16"},
		"matching If-None-Match":  {map[string]string{"Range": "bytes=-0", "If-None-Match": `"memory"`}, http.StatusNotModified, ""},
		"If-Range of another tag": {map[string]string{"Range": "bytes=-0", "If-Range": `"other"`}, http.StatusOK, ""},
	} {
		t.Run(name, func(t *testing.T) {
			rec := serveReq(store, nil, key, http.MethodGet, tc.headers)
			if rec.Code != tc.status || rec.Header().Get("Content-Range") != tc.contentRange {
				t.Fatalf("status=%d headers=%v, want %d with Content-Range %q", rec.Code, rec.Header(), tc.status, tc.contentRange)
			}
		})
	}
}
