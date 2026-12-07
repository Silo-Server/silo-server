package jellycompat

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/Silo-Server/silo-server/internal/blobstore"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
)

// fakeImageStore is an artwork store that holds every key it is asked for,
// except those in missing, and records each read. An object's bytes are its key.
type fakeImageStore struct {
	mu      sync.Mutex
	etag    string
	missing map[string]bool
	statErr error
	gets    []string
	stats   []string
}

func (s *fakeImageStore) Get(_ context.Context, key string) (io.ReadCloser, blobstore.ObjectInfo, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.gets = append(s.gets, key)
	if s.missing[key] {
		return nil, blobstore.ObjectInfo{}, blobstore.ErrNotFound
	}
	return io.NopCloser(bytes.NewReader([]byte(key))), blobstore.ObjectInfo{Key: key, Size: int64(len(key)), ETag: s.etag}, nil
}

func (s *fakeImageStore) Stat(_ context.Context, key string) (blobstore.ObjectInfo, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stats = append(s.stats, key)
	if s.statErr != nil {
		return blobstore.ObjectInfo{}, s.statErr
	}
	if s.missing[key] {
		return blobstore.ObjectInfo{}, blobstore.ErrNotFound
	}
	return blobstore.ObjectInfo{Key: key, Size: int64(len(key)), ETag: s.etag}, nil
}

// reads is the number of store reads of any kind.
func (s *fakeImageStore) reads() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.gets) + len(s.stats)
}

func (s *fakeImageStore) Put(context.Context, string, []byte) error { return errors.New("read-only") }
func (s *fakeImageStore) PutStream(context.Context, string, io.Reader, string) error {
	return errors.New("read-only")
}
func (s *fakeImageStore) Delete(context.Context, []string) (int, error)     { return 0, nil }
func (s *fakeImageStore) DeletePrefix(context.Context, string) (int, error) { return 0, nil }
func (s *fakeImageStore) Probe(context.Context) error                       { return nil }
func (s *fakeImageStore) Identity() string                                  { return "fake" }
func (s *fakeImageStore) List(context.Context, string, string, int) ([]blobstore.ObjectInfo, string, error) {
	return nil, "", nil
}

// fakeImageRepairer counts the repairs a streamed request queues.
type fakeImageRepairer struct {
	mu    sync.Mutex
	calls int
}

func (r *fakeImageRepairer) EnqueueArtworkRepair(context.Context, []string, int) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls++
	return 1, nil
}

// serveAccessRequest sends one image request through h. A non-empty ifNoneMatch
// is the validator a client revalidating a kept copy sends.
func serveAccessRequest(h *ImagesHandler, method, routeID, imageType, query string, session *Session, ifNoneMatch string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "/Items/"+routeID+"/Images/"+imageType+query, nil)
	if session != nil {
		req = req.WithContext(context.WithValue(req.Context(), compatSessionKey, session))
	}
	if ifNoneMatch != "" {
		req.Header.Set("If-None-Match", ifNoneMatch)
	}
	req = withImageRouteParams(req, routeID, imageType)
	rec := httptest.NewRecorder()
	h.HandleItemImage(rec, req)
	return rec
}

// TestImageRouteAccessBeforeValidators pins that the image route decides who
// may see an image before it answers from anything it holds: a conditional
// request, a warm answer for the same image, and a HEAD all meet the access
// rule first. Each denied row runs on a handler that has just answered a granted
// request for the same image, so an answer kept per node before the access
// check fails it.
func TestImageRouteAccessBeforeValidators(t *testing.T) {
	const storedETag = `"stored-etag"`
	signer := newImageTagSigner("access-secret")
	boxSetTag := func(routeID, key string) string {
		return signer.Tag(imageTagSeed(routeID, "Primary", compatCardImageSize, key, "", time.Time{}))
	}
	boxSetHandler := func(store *fakeImageStore, collection *models.LibraryCollection, fsys fstest.MapFS) *ImagesHandler {
		return &ImagesHandler{
			codec:          NewResourceIDCodec(),
			imageTags:      signer,
			libraryArtwork: fakeLibraryArtwork{url: "https://s3.example/box.webp"},
			collections:    &fakeCollectionSource{collections: []*models.LibraryCollection{collection}},
			frontendFS:     fsys,
			artworkStore:   store,
		}
	}

	t.Run("a person without a session or tag", func(t *testing.T) {
		const photo = "tmdb/person/42/profile/original.r1.webp"
		store := &fakeImageStore{etag: storedETag}
		detailSvc := &catalog.DetailService{}
		detailSvc.SetImageResolver(&countingImageResolver{})
		h := &ImagesHandler{
			codec:        NewResourceIDCodec(),
			imageTags:    signer,
			detailSvc:    detailSvc,
			personRepo:   fakeImagePersonRepo{person: &models.Person{ID: 42, PhotoPath: photo, PhotoThumbhash: "th"}},
			artworkStore: store,
		}
		routeID := h.codec.EncodeIntID(EncodedIDPerson, 42)
		tag := personPrimaryImageTag(signer, routeID, photo, "th")

		if rec := serveAccessRequest(h, http.MethodGet, routeID, "Primary", "?tag="+tag, nil, ""); rec.Code != http.StatusFound {
			t.Fatalf("granted request: status = %d, want 302", rec.Code)
		}
		for _, method := range []string{http.MethodGet, http.MethodHead} {
			rec := serveAccessRequest(h, method, routeID, "Primary", "", nil, storedETag)
			if rec.Code != http.StatusNotFound {
				t.Errorf("%s with a validator, no session, no tag: status = %d, want 404", method, rec.Code)
			}
		}
		if n := store.reads(); n != 0 {
			t.Errorf("store reads = %d, want 0 for a request the access rule refuses", n)
		}
	})

	t.Run("a BoxSet that is hidden after a granted request", func(t *testing.T) {
		const key = "collection-images/box-1/poster/original." +
			"0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef.webp"
		store := &fakeImageStore{etag: storedETag}
		collection := &models.LibraryCollection{ID: "box-1", LibraryID: 1, Title: "Box", Visibility: "visible", PosterURL: key}
		h := boxSetHandler(store, collection, nil)
		routeID := h.codec.EncodeStringID(EncodedIDCollection, "box-1")
		query := "?tag=" + boxSetTag(routeID, key)

		if rec := serveAccessRequest(h, http.MethodGet, routeID, "Primary", query, nil, ""); rec.Code != http.StatusFound {
			t.Fatalf("granted request: status = %d, want 302", rec.Code)
		}
		collection.Visibility = "hidden"
		for _, method := range []string{http.MethodGet, http.MethodHead} {
			rec := serveAccessRequest(h, method, routeID, "Primary", query, nil, storedETag)
			if rec.Code != http.StatusNotFound {
				t.Errorf("%s of a hidden BoxSet with its signed tag: status = %d, want 404", method, rec.Code)
			}
		}
		if n := store.reads(); n != 0 {
			t.Errorf("store reads = %d, want 0", n)
		}
	})

	t.Run("HEAD of a bundled asset that is gone", func(t *testing.T) {
		const asset = "/images/collection-templates/a.jpg"
		fsys := fstest.MapFS{"images/collection-templates/a.jpg": {Data: []byte("bytes")}}
		collection := &models.LibraryCollection{ID: "box-2", LibraryID: 1, Title: "Box", Visibility: "visible", PosterURL: asset}
		h := boxSetHandler(&fakeImageStore{}, collection, fsys)
		routeID := h.codec.EncodeStringID(EncodedIDCollection, "box-2")
		query := "?tag=" + boxSetTag(routeID, asset)

		if rec := serveAccessRequest(h, http.MethodGet, routeID, "Primary", query, nil, ""); rec.Code != http.StatusOK {
			t.Fatalf("granted request: status = %d, want 200", rec.Code)
		}
		delete(fsys, "images/collection-templates/a.jpg")
		if rec := serveAccessRequest(h, http.MethodHead, routeID, "Primary", query, nil, ""); rec.Code != http.StatusNotFound {
			t.Errorf("HEAD of a missing bundled asset: status = %d, want 404", rec.Code)
		}
	})

	t.Run("HEAD of a provider URL that cannot be fetched", func(t *testing.T) {
		const invalid = "http://"
		collection := &models.LibraryCollection{ID: "box-3", LibraryID: 1, Title: "Box", Visibility: "visible", PosterURL: invalid}
		h := boxSetHandler(&fakeImageStore{}, collection, nil)
		routeID := h.codec.EncodeStringID(EncodedIDCollection, "box-3")
		query := "?tag=" + boxSetTag(routeID, invalid)

		if rec := serveAccessRequest(h, http.MethodHead, routeID, "Primary", query, nil, ""); rec.Code != http.StatusBadGateway {
			t.Errorf("HEAD of an invalid provider URL: status = %d, want 502", rec.Code)
		}
	})
}
