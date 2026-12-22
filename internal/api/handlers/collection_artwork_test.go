package handlers

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/fstest"

	"github.com/Silo-Server/silo-server/internal/artworkkey"
	"github.com/Silo-Server/silo-server/internal/blobstore"
	"github.com/Silo-Server/silo-server/internal/blobstore/blobstoretest"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/imageutil"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/s3client"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

type collectionArtworkS3Recorder struct {
	server *httptest.Server
	mu     sync.Mutex
	puts   []string
}

func newCollectionArtworkS3Recorder(t *testing.T) *collectionArtworkS3Recorder {
	t.Helper()

	recorder := &collectionArtworkS3Recorder{}
	recorder.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		_ = r.Body.Close()
		if r.Method == http.MethodPut {
			recorder.mu.Lock()
			recorder.puts = append(recorder.puts, r.URL.Path)
			recorder.mu.Unlock()
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(recorder.server.Close)
	return recorder
}

func (r *collectionArtworkS3Recorder) client() *s3client.Client {
	return s3client.NewClient(s3client.BucketConfig{
		Endpoint:  r.server.URL,
		Region:    "us-east-1",
		Bucket:    "public-assets",
		AccessKey: "test",
		SecretKey: "test",
		PathStyle: true,
	})
}

func (r *collectionArtworkS3Recorder) putPaths() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, len(r.puts))
	copy(out, r.puts)
	return out
}

// recordedReservation is one call to a fakeCollectionReserver.
type recordedReservation struct {
	original   string
	imageType  string
	keys       []string
	putsBefore int
}

// fakeCollectionReserver stands in for catalog.ArtworkReservations. It answers
// held or free, and records each reservation with how many objects the store
// had been given by then.
type fakeCollectionReserver struct {
	held  bool
	store *putRecordingStore
	calls []recordedReservation
}

func (r *fakeCollectionReserver) Reserve(_ context.Context, original, imageType string, keys []string) (bool, error) {
	call := recordedReservation{original: original, imageType: imageType, keys: slices.Clone(keys)}
	if r.store != nil {
		call.putsBefore = len(r.store.written())
	}
	r.calls = append(r.calls, call)
	return r.held, nil
}

// fakeCollectionRows stands in for the collection repository. Like the real
// one, it answers not found to GetByID and Update for a collection that does
// not exist; it records the ids asked and the updates made.
type fakeCollectionRows struct {
	missing bool
	asked   []string
	updates []catalog.UpdateLibraryCollectionInput
}

func (f *fakeCollectionRows) GetByID(_ context.Context, id string) (*models.LibraryCollection, error) {
	f.asked = append(f.asked, id)
	if f.missing {
		return nil, catalog.ErrLibraryCollectionNotFound
	}
	return &models.LibraryCollection{ID: id}, nil
}

func (f *fakeCollectionRows) Update(_ context.Context, input catalog.UpdateLibraryCollectionInput) error {
	if f.missing {
		return catalog.ErrLibraryCollectionNotFound
	}
	f.updates = append(f.updates, input)
	return nil
}

// putRecordingStore is a memory store that records the keys written to it.
type putRecordingStore struct {
	*blobstoretest.Memory
	mu   sync.Mutex
	puts []string
}

func newPutRecordingStore() *putRecordingStore {
	return &putRecordingStore{Memory: blobstoretest.New()}
}

func (s *putRecordingStore) Put(ctx context.Context, key string, data []byte) error {
	s.mu.Lock()
	s.puts = append(s.puts, key)
	s.mu.Unlock()
	return s.Memory.Put(ctx, key, data)
}

func (s *putRecordingStore) written() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.puts)
}

// countingPosterStore is a personal collection store that counts the updates
// it is asked to make.
type countingPosterStore struct {
	userstore.UserStore
	updates int
}

func (s *countingPosterStore) UpdateCollection(context.Context, userstore.UpdateCollectionInput) error {
	s.updates++
	return nil
}

func TestStoreBundledCollectionPosterIfS3Configured_UploadsTemplatePoster(t *testing.T) {
	recorder := newCollectionArtworkS3Recorder(t)
	frontendFS := fstest.MapFS{
		"images/collection-templates/template.jpg": {
			Data: testCollectionPosterJPEG(t),
		},
	}

	gotPath, gotThumbhash, stored, err := storeBundledCollectionPosterIfS3Configured(
		context.Background(),
		blobstore.NewS3(recorder.client()),
		&fakeCollectionReserver{},
		frontendFS,
		"collection-1",
		adminCollectionImagePrefix,
		"/images/collection-templates/template.jpg",
	)
	if err != nil {
		t.Fatalf("storeBundledCollectionPosterIfS3Configured: %v", err)
	}
	if !stored {
		t.Fatal("stored = false, want true")
	}
	// Keys carry the revision of the encoded variants (issue #1258), so the
	// stored path names the revision of the bytes that were stored.
	variants, err := imageutil.GenerateVariants(testCollectionPosterJPEG(t), collectionPosterWidths)
	if err != nil {
		t.Fatalf("GenerateVariants: %v", err)
	}
	revision := variants.Revision()
	base := "collection-images/collection-1/poster/"
	if gotPath != base+"original."+revision+".webp" {
		t.Fatalf("path = %q, want %q", gotPath, base+"original."+revision+".webp")
	}
	if gotThumbhash == "" {
		t.Fatal("thumbhash is empty")
	}

	want := map[string]bool{
		"/public-assets/" + base + "original." + revision + ".webp": true,
		"/public-assets/" + base + "w500." + revision + ".webp":     true,
		"/public-assets/" + base + "w300." + revision + ".webp":     true,
	}
	puts := recorder.putPaths()
	if len(puts) != len(want) {
		t.Fatalf("PUT paths = %#v", puts)
	}
	for _, path := range puts {
		if !want[path] {
			t.Fatalf("unexpected PUT path %q in %#v", path, puts)
		}
	}
}

// Issue #1258: replacing collection artwork left the original image displayed
// because every upload wrote the same fixed key, so the public URL never
// changed and CDN/browser caches kept serving the old bytes. Keys now carry a
// content revision: different bytes yield a different key (a fresh URL), while
// identical bytes stay stable.
func TestUploadCollectionImageVariants_ContentAddressedKeysBustCache(t *testing.T) {
	recorder := newCollectionArtworkS3Recorder(t)
	store := blobstore.NewS3(recorder.client())
	reserver := &fakeCollectionReserver{}

	first := testCollectionPosterJPEG(t)
	second := testCollectionSolidJPEG(t)

	pathA, _, err := uploadCollectionImageVariants(context.Background(), store, reserver, adminCollectionImagePrefix, "collection-1", "poster", first)
	if err != nil {
		t.Fatalf("first upload: %v", err)
	}
	pathB, _, err := uploadCollectionImageVariants(context.Background(), store, reserver, adminCollectionImagePrefix, "collection-1", "poster", second)
	if err != nil {
		t.Fatalf("second upload: %v", err)
	}
	pathARepeat, _, err := uploadCollectionImageVariants(context.Background(), store, reserver, adminCollectionImagePrefix, "collection-1", "poster", first)
	if err != nil {
		t.Fatalf("repeat upload: %v", err)
	}

	if pathA == pathB {
		t.Fatalf("replacement reused the key %q; the URL would stay cached", pathA)
	}
	if pathA != pathARepeat {
		t.Fatalf("identical bytes produced different keys %q and %q", pathA, pathARepeat)
	}
	// The revision uses the shared artworkkey shape inside .../poster/, so
	// deleting an admin collection still clears it by prefix and the signed
	// artwork route treats the key as immutable.
	if !strings.HasPrefix(pathA, "collection-images/collection-1/poster/original.") ||
		artworkkey.Revision(pathA) == "" {
		t.Fatalf("unexpected key shape %q", pathA)
	}
	if got := cardThumbnailPath(pathA); got != artworkkey.Variant(pathA, "w300") {
		t.Fatalf("card thumbnail path = %q, want the w300 variant of %q", got, pathA)
	}
}

// The keys an upload writes name their caching class: an admin upload is
// public art, a personal upload private art, and each carries the revision of
// its encoded bytes (64 hex digits), not a short hash of the source.
func TestUploadCollectionImageVariants_KeysClassifyByNamespace(t *testing.T) {
	for _, tc := range []struct {
		name, prefix, imageType, want string
	}{
		{"admin poster", adminCollectionImagePrefix, "poster", artworkkey.CacheMonth},
		{"admin backdrop", adminCollectionImagePrefix, "backdrop", artworkkey.CacheMonth},
		{"personal poster", userCollectionImagePrefix, "poster", artworkkey.CacheWeek},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newPutRecordingStore()
			if _, _, err := uploadCollectionImageVariants(t.Context(), store, &fakeCollectionReserver{}, tc.prefix, "c1", tc.imageType, testCollectionPosterJPEG(t)); err != nil {
				t.Fatalf("upload: %v", err)
			}
			keys := store.written()
			if len(keys) == 0 {
				t.Fatal("upload wrote no objects")
			}
			for _, key := range keys {
				if got := artworkkey.CacheControl(key); got != tc.want {
					t.Errorf("CacheControl(%q) = %q, want %q", key, got, tc.want)
				}
				if rev := artworkkey.Revision(key); len(rev) != 64 {
					t.Errorf("revision of %q = %q, want 64 hex digits", key, rev)
				}
			}
		})
	}
}

// variantNames returns the variant each key names ("original", "w300", ...),
// sorted.
func variantNames(keys []string) []string {
	names := make([]string, 0, len(keys))
	for _, key := range keys {
		file := key[strings.LastIndex(key, "/")+1:]
		name, _, _ := strings.Cut(file, ".")
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

// An upload reserves the exact objects it is about to write before it writes
// the first one, so the collector cannot take them while they are written, and
// deletes them if the upload dies before the collection names them.
func TestCollectionUploadReservesBeforeWriting(t *testing.T) {
	t.Run("admin backdrop", func(t *testing.T) {
		store := newPutRecordingStore()
		reserver := &fakeCollectionReserver{store: store}
		path, _, err := uploadCollectionImageVariants(t.Context(), store, reserver, adminCollectionImagePrefix, "c1", "backdrop", testCollectionPosterJPEG(t))
		if err != nil {
			t.Fatalf("upload: %v", err)
		}
		if len(reserver.calls) != 1 {
			t.Fatalf("reservations = %d, want 1", len(reserver.calls))
		}
		call := reserver.calls[0]
		if call.putsBefore != 0 {
			t.Errorf("%d objects were written before the reservation", call.putsBefore)
		}
		if call.original != path || call.imageType != "backdrop" {
			t.Errorf("reserved %q as %q, want %q as backdrop", call.original, call.imageType, path)
		}
		if got, want := variantNames(call.keys), []string{"original", "w1280", "w300"}; !slices.Equal(got, want) {
			t.Errorf("reserved variants = %v, want %v", got, want)
		}
		if !slices.Equal(slices.Sorted(slices.Values(call.keys)), slices.Sorted(slices.Values(store.written()))) {
			t.Errorf("reserved keys %v differ from the keys written %v", call.keys, store.written())
		}
	})

	t.Run("personal poster", func(t *testing.T) {
		store := newPutRecordingStore()
		reserver := &fakeCollectionReserver{store: store}
		row := &posterUpdateStore{}
		h := &CollectionHandler{ArtworkStore: store, ArtworkReservations: reserver}
		if err := h.processCollectionPoster(t.Context(), row, "c1", "p1", testCollectionPosterJPEG(t), ""); err != nil {
			t.Fatalf("processCollectionPoster: %v", err)
		}
		if len(reserver.calls) != 1 {
			t.Fatalf("reservations = %d, want 1", len(reserver.calls))
		}
		call := reserver.calls[0]
		if call.putsBefore != 0 {
			t.Errorf("%d objects were written before the reservation", call.putsBefore)
		}
		if call.original != row.posterURL || call.imageType != "poster" {
			t.Errorf("reserved %q as %q, want the committed %q as poster", call.original, call.imageType, row.posterURL)
		}
		if !strings.HasPrefix(call.original, "user-collection-images/c1/poster/original.") {
			t.Errorf("reserved %q, want a key in the collection's own poster directory", call.original)
		}
		if got, want := variantNames(call.keys), []string{"original", "w300", "w500"}; !slices.Equal(got, want) {
			t.Errorf("reserved variants = %v, want %v", got, want)
		}
		if !slices.Equal(slices.Sorted(slices.Values(call.keys)), slices.Sorted(slices.Values(store.written()))) {
			t.Errorf("reserved keys %v differ from the keys written %v", call.keys, store.written())
		}
	})
}

// An upload to a collection id that does not exist answers not found before
// it reserves or writes anything, so no objects wait for the collector.
func TestCollectionUploadToMissingCollectionWritesNothing(t *testing.T) {
	for _, kind := range []string{"poster", "backdrop"} {
		t.Run(kind, func(t *testing.T) {
			store := newPutRecordingStore()
			reserver := &fakeCollectionReserver{store: store}
			rows := &fakeCollectionRows{missing: true}
			h := &LibraryCollectionHandler{collectionRowsOverride: rows, ArtworkStore: store, ArtworkReservations: reserver}

			err := h.UploadAdminCollectionArtwork(t.Context(), "missing", kind, testCollectionPosterJPEG(t))
			if !errors.Is(err, catalog.ErrLibraryCollectionNotFound) {
				t.Fatalf("err = %v, want catalog.ErrLibraryCollectionNotFound", err)
			}
			if !slices.Equal(rows.asked, []string{"missing"}) {
				t.Fatalf("collection lookups = %v, want one for %q", rows.asked, "missing")
			}
			if len(reserver.calls) != 0 {
				t.Fatalf("reservations = %+v, want none", reserver.calls)
			}
			if got := store.written(); len(got) != 0 {
				t.Fatalf("an upload to a missing collection wrote %v", got)
			}
		})
	}
}

// A path the collector holds may be mid-delete, so an upload that would write
// the same keys is refused: busy, retry later, with nothing written and the
// collection unchanged.
func TestCollectionUploadRefusedWhileCollectorHoldsPath(t *testing.T) {
	requireHeld := func(t *testing.T, err error) {
		t.Helper()
		apiErr, ok := errors.AsType[*APIError](err)
		if !ok || apiErr.Status != http.StatusServiceUnavailable || apiErr.Code != policyErrorUnavailable || apiErr.RetryAfter != 30 {
			t.Fatalf("err = %#v, want a 503 %s with Retry-After 30", err, policyErrorUnavailable)
		}
	}

	t.Run("admin upload", func(t *testing.T) {
		store := newPutRecordingStore()
		h := &LibraryCollectionHandler{collectionRowsOverride: &fakeCollectionRows{}, ArtworkStore: store, ArtworkReservations: &fakeCollectionReserver{held: true}}
		err := h.UploadAdminCollectionArtwork(t.Context(), "c1", "poster", testCollectionPosterJPEG(t))
		requireHeld(t, err)
		requireHeld(t, collectionArtworkError(err, "Failed to process uploaded images"))
		if got := store.written(); len(got) != 0 {
			t.Fatalf("a refused upload wrote %v", got)
		}
	})

	t.Run("personal upload", func(t *testing.T) {
		store := newPutRecordingStore()
		row := &posterUpdateStore{posterURL: "user-collection-images/c1/poster/original.kept.webp"}
		h := &CollectionHandler{ArtworkStore: store, ArtworkReservations: &fakeCollectionReserver{held: true}}
		err := h.processCollectionPoster(t.Context(), row, "c1", "p1", testCollectionPosterJPEG(t), "")
		requireHeld(t, personalCollectionPosterError(t.Context(), "c1", err))
		if got := store.written(); len(got) != 0 {
			t.Fatalf("a refused upload wrote %v", got)
		}
		if row.posterURL != "user-collection-images/c1/poster/original.kept.webp" {
			t.Fatalf("a refused upload changed the poster to %q", row.posterURL)
		}
	})
}

// A bundled template poster whose path is held takes the existing failed
// upload path: the helper stores nothing and changes nothing, and the
// collection keeps the poster it has.
func TestImportBundledPosterHeldLeavesCollectionUnchanged(t *testing.T) {
	store := newPutRecordingStore()
	row := &countingPosterStore{}
	h := &UserCollectionImportHandler{
		ArtworkStore:        store,
		ArtworkReservations: &fakeCollectionReserver{held: true},
		frontendFS: fstest.MapFS{
			"images/collection-templates/template.jpg": {Data: testCollectionPosterJPEG(t)},
		},
	}
	collection := &userstore.Collection{ID: "c1", CreatorProfileID: "p1"}

	if err := h.storeBundledTemplatePoster(t.Context(), row, collection, collectionTemplateImageDir+"template.jpg"); err != nil {
		t.Fatalf("storeBundledTemplatePoster: %v", err)
	}
	if got := store.written(); len(got) != 0 {
		t.Fatalf("a held poster wrote %v", got)
	}
	if row.updates != 0 || collection.PosterURL != "" {
		t.Fatalf("a held poster changed the collection: %d updates, poster %q", row.updates, collection.PosterURL)
	}
}

// With no reservation service wired, an upload is refused before it writes
// anything, instead of writing objects the collector does not know about.
func TestCollectionUploadRefusesWithoutReserver(t *testing.T) {
	requireInternalError := func(t *testing.T, err error) {
		t.Helper()
		if apiErr, ok := errors.AsType[*APIError](err); !ok || apiErr.Status != http.StatusInternalServerError {
			t.Fatalf("err = %#v, want a 500 APIError", err)
		}
	}

	t.Run("admin upload", func(t *testing.T) {
		store := newPutRecordingStore()
		h := &LibraryCollectionHandler{collectionRowsOverride: &fakeCollectionRows{}, ArtworkStore: store}
		err := h.UploadAdminCollectionArtwork(t.Context(), "c1", "poster", testCollectionPosterJPEG(t))
		if err == nil {
			t.Fatal("upload without a reserver succeeded")
		}
		requireInternalError(t, collectionArtworkError(err, "Failed to process uploaded images"))
		if got := store.written(); len(got) != 0 {
			t.Fatalf("an upload without a reserver wrote %v", got)
		}
	})

	t.Run("personal upload", func(t *testing.T) {
		store := newPutRecordingStore()
		row := &posterUpdateStore{}
		h := &CollectionHandler{ArtworkStore: store}
		err := h.processCollectionPoster(t.Context(), row, "c1", "p1", testCollectionPosterJPEG(t), "")
		if err == nil {
			t.Fatal("upload without a reserver succeeded")
		}
		requireInternalError(t, personalCollectionPosterError(t.Context(), "c1", err))
		if got := store.written(); len(got) != 0 || row.posterURL != "" {
			t.Fatalf("an upload without a reserver wrote %v and set the poster to %q", got, row.posterURL)
		}
	})

	t.Run("bundled template poster", func(t *testing.T) {
		store := newPutRecordingStore()
		frontendFS := fstest.MapFS{"images/collection-templates/template.jpg": {Data: testCollectionPosterJPEG(t)}}
		_, _, stored, err := storeBundledCollectionPosterIfS3Configured(t.Context(), store, nil, frontendFS, "c1", adminCollectionImagePrefix, collectionTemplateImageDir+"template.jpg")
		if err == nil || stored {
			t.Fatalf("stored = %v, err = %v, want a refusal", stored, err)
		}
		if got := store.written(); len(got) != 0 {
			t.Fatalf("an upload without a reserver wrote %v", got)
		}
	})
}

func testCollectionSolidJPEG(t *testing.T) []byte {
	t.Helper()

	img := image.NewRGBA(image.Rect(0, 0, 32, 48))
	for y := 0; y < 48; y++ {
		for x := 0; x < 32; x++ {
			img.Set(x, y, color.RGBA{R: 10, G: 200, B: 40, A: 255})
		}
	}

	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 90}); err != nil {
		t.Fatalf("encode jpeg: %v", err)
	}
	return buf.Bytes()
}

func testCollectionPosterJPEG(t *testing.T) []byte {
	t.Helper()

	img := image.NewRGBA(image.Rect(0, 0, 32, 48))
	for y := 0; y < 48; y++ {
		for x := 0; x < 32; x++ {
			img.Set(x, y, color.RGBA{R: uint8(x * 6), G: uint8(y * 4), B: 120, A: 255})
		}
	}

	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 90}); err != nil {
		t.Fatalf("encode jpeg: %v", err)
	}
	return buf.Bytes()
}

// posterUpdateStore is a personal collection store that holds one collection,
// created by profile p1, with one poster path. It counts the collections it
// creates and the updates that leave the poster alone, and can fail the
// poster update.
type posterUpdateStore struct {
	userstore.UserStore
	posterURL string
	updateErr error
	creates   int
	updates   int
}

func (s *posterUpdateStore) CreateCollection(_ context.Context, input userstore.CreateCollectionInput) (*userstore.Collection, error) {
	s.creates++
	return &userstore.Collection{ID: "c1", Name: input.Name, CreatorProfileID: input.CreatorProfileID}, nil
}

func (s *posterUpdateStore) GetCollection(_ context.Context, id string) (*userstore.Collection, error) {
	return &userstore.Collection{ID: id, CreatorProfileID: "p1", PosterURL: s.posterURL}, nil
}

func (s *posterUpdateStore) UpdateCollection(_ context.Context, input userstore.UpdateCollectionInput) error {
	if input.PosterURL == nil {
		s.updates++
		return nil
	}
	if s.updateErr != nil {
		return s.updateErr
	}
	s.posterURL = *input.PosterURL
	return nil
}

func seedPersonalPoster(t *testing.T, artwork blobstore.Store) string {
	t.Helper()
	oldPath, _, err := uploadCollectionImageVariants(t.Context(), artwork, &fakeCollectionReserver{}, userCollectionImagePrefix, "c1", collectionImagePoster, testCollectionPosterJPEG(t))
	if err != nil {
		t.Fatalf("seed poster: %v", err)
	}
	return oldPath
}

// A replacement whose upload succeeds but whose update fails must leave the
// stored poster readable: the row still points at the old key. The client
// gets a 500 that repeats none of the store's own words.
func TestUploadPersonalCollectionPoster_FailedUpdateKeepsStoredPoster(t *testing.T) {
	artwork, err := blobstore.NewFilesystem(t.TempDir())
	if err != nil {
		t.Fatalf("NewFilesystem: %v", err)
	}
	oldPath := seedPersonalPoster(t, artwork)
	const storeWords = "bucket silo-private refused the write"
	store := &posterUpdateStore{posterURL: oldPath, updateErr: errors.New(storeWords)}
	h := NewCollectionHandler(testUserStoreProvider{store: store})
	h.ArtworkStore = artwork
	h.ArtworkReservations = &fakeCollectionReserver{}

	_, err = h.UploadPersonalCollectionPoster(t.Context(), 1, "p1", "c1", testCollectionSolidJPEG(t))
	if apiErr, ok := errors.AsType[*APIError](err); !ok || apiErr.Status != http.StatusInternalServerError || strings.Contains(apiErr.Message, storeWords) {
		t.Fatalf("err = %v, want a 500 without the store's error text", err)
	}
	for _, key := range []string{oldPath, cardThumbnailPath(oldPath)} {
		if _, err := artwork.Stat(t.Context(), key); err != nil {
			t.Fatalf("stored poster %q is gone after a failed update: %v", key, err)
		}
	}
}

func TestDownloadCollectionImageURL_ClientErrorsAre400(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	t.Cleanup(server.Close)

	for name, rawURL := range map[string]string{
		"missing source": server.URL + "/poster.jpg",
		"non-http":       "ftp://example.invalid/poster.jpg",
		"no host":        "http://",
		"opaque":         "http:example.invalid/poster.jpg",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := downloadCollectionImageURL(context.Background(), server.Client(), rawURL)
			apiErr, ok := errors.AsType[*APIError](err)
			if !ok || apiErr.Status != http.StatusBadRequest {
				t.Fatalf("err = %v, want a 400 APIError", err)
			}
		})
	}
}

// captureDefaultLog sends the default logger's output to the returned buffer
// until the test ends.
func captureDefaultLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return &logs
}

func TestCollectionArtworkError_HidesServerFailures(t *testing.T) {
	logs := captureDefaultLog(t)

	cause := errors.New("uploading original: connection reset")
	for _, err := range []error{
		personalCollectionPosterError(t.Context(), "c1", cause),
		collectionArtworkError(cause, "Failed to store collection artwork"),
	} {
		apiErr, ok := errors.AsType[*APIError](err)
		if !ok || apiErr.Status != http.StatusInternalServerError || apiErr.Message != "Failed to store collection artwork" {
			t.Fatalf("err = %#v, want the 500 fallback", err)
		}
	}

	// A busy answer is the caller's to act on, so it is not hidden, on the
	// personal routes or the admin ones.
	busy := &APIError{Status: http.StatusServiceUnavailable, Code: "unavailable", Message: "busy", RetryAfter: 30}
	for _, err := range []error{
		personalCollectionPosterError(t.Context(), "c1", fmt.Errorf("poster: %w", busy)),
		collectionArtworkError(busy, "Failed to store collection artwork"),
	} {
		if apiErr, ok := errors.AsType[*APIError](err); !ok || apiErr.Status != http.StatusServiceUnavailable || apiErr.RetryAfter != 30 {
			t.Fatalf("err = %#v, want the 503 kept with its Retry-After", err)
		}
	}

	// A request the client ended is not logged as a failure.
	logs.Reset()
	_ = personalCollectionPosterError(t.Context(), "c1", fmt.Errorf("poster: uploading original: %w", context.Canceled))
	if logs.Len() != 0 {
		t.Fatalf("a canceled request was logged: %q", logs.String())
	}
}

// Linux libvips reads a truncated PNG's header and fails inside Process; other
// builds may accept the damaged data. Either way it must not become a 500.
func TestUploadCollectionImageVariants_TruncatedPNGIsNotAServerError(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 600, 900))
	for y := 0; y < 900; y++ {
		for x := 0; x < 600; x++ {
			img.Set(x, y, color.RGBA{R: uint8(x), G: uint8(y), B: 99, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	data := buf.Bytes()

	store, err := blobstore.NewFilesystem(t.TempDir())
	if err != nil {
		t.Fatalf("NewFilesystem: %v", err)
	}
	_, _, err = uploadCollectionImageVariants(t.Context(), store, &fakeCollectionReserver{}, userCollectionImagePrefix, "c1", "poster", data[:len(data)/2])
	if err == nil {
		return
	}
	if apiErr, ok := errors.AsType[*APIError](err); !ok || apiErr.Status != http.StatusBadRequest {
		t.Fatalf("err = %v, want nil or a 400 APIError", err)
	}
}

// An upload that cannot be decoded must answer 400 and leave the stored poster
// and the row untouched.
func TestProcessCollectionPoster_InvalidImageKeepsStoredPoster(t *testing.T) {
	artwork, err := blobstore.NewFilesystem(t.TempDir())
	if err != nil {
		t.Fatalf("NewFilesystem: %v", err)
	}
	oldPath := seedPersonalPoster(t, artwork)
	store := &posterUpdateStore{posterURL: oldPath}
	h := &CollectionHandler{ArtworkStore: artwork}

	err = h.processCollectionPoster(t.Context(), store, "c1", "p1", []byte("not an image"), "")
	mapped := personalCollectionPosterError(t.Context(), "c1", err)
	if apiErr, ok := errors.AsType[*APIError](mapped); !ok || apiErr.Status != http.StatusBadRequest {
		t.Fatalf("mapped err = %v, want a 400 APIError", mapped)
	}
	if store.posterURL != oldPath {
		t.Fatalf("poster path = %q, want the stored %q", store.posterURL, oldPath)
	}
	for _, key := range []string{oldPath, cardThumbnailPath(oldPath)} {
		if _, err := artwork.Stat(t.Context(), key); err != nil {
			t.Fatalf("stored poster %q is gone after an invalid upload: %v", key, err)
		}
	}
}

// posterSourceTransport answers a poster source download without dialing.
type posterSourceTransport func(*http.Request) (*http.Response, error)

func (f posterSourceTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// servePoster answers every request with body as an image.
func servePoster(body string) posterSourceTransport {
	return func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"image/jpeg"}},
			Body:       io.NopCloser(strings.NewReader(body)),
			Request:    req,
		}, nil
	}
}

// A create whose poster_source_url the server cannot use, or cannot
// download, creates nothing, so repeating the request cannot leave two
// collections. An image it cannot use is the caller's 400; a source on an
// address the server will not fetch keeps its one fixed answer; any other
// failed download is a 500 with a fixed message. The log line for a failed
// download names the source host and carries nothing else of the URL the
// request or a redirect named, wherever in it a credential sits.
func TestCreatePersonalCollection_UnusablePosterCreatesNothing(t *testing.T) {
	artwork, err := blobstore.NewFilesystem(t.TempDir())
	if err != nil {
		t.Fatalf("NewFilesystem: %v", err)
	}
	logs := captureDefaultLog(t)

	const (
		credential = "5up3r-pr1vate"
		notAllowed = "poster source: the image URL must be a public internet address"
		failed     = "Failed to store collection artwork"
	)
	connectionReset := posterSourceTransport(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("connection reset")
	})
	for _, tc := range []struct {
		name, source string
		// transport replaces the guarded client's; nil keeps it.
		transport posterSourceTransport
		status    int
		message   string
		// loggedHost is the host a failed download's log line names.
		loggedHost string
	}{
		{name: "a file that is not an image", source: "https://images.example/poster.jpg", transport: servePoster("not an image"), status: http.StatusBadRequest},
		{name: "a source on the server's own network", source: closedLoopbackURL(t), status: http.StatusInternalServerError, message: notAllowed},
		{name: "failed download, credential in the query", source: "https://images.example/poster.jpg?sig=" + credential,
			transport: connectionReset, status: http.StatusInternalServerError, message: failed, loggedHost: "images.example"},
		{name: "failed download, credential in the path", source: "https://images.example/k/" + credential + "/poster.jpg",
			transport: connectionReset, status: http.StatusInternalServerError, message: failed, loggedHost: "images.example"},
		// The client reports a Location it cannot parse by quoting it.
		{name: "redirect to an unparsable address", source: "https://images.example/poster.jpg", transport: func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusFound,
				Header:     http.Header{"Location": []string{"https://cdn.example/%zz?sig=" + credential}},
				Body:       io.NopCloser(strings.NewReader("")),
				Request:    req,
			}, nil
		}, status: http.StatusInternalServerError, message: failed, loggedHost: "images.example"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs.Reset()
			store := &posterUpdateStore{}
			h := NewCollectionHandler(testUserStoreProvider{store: store})
			h.ArtworkStore = artwork
			if tc.transport != nil {
				h.HTTPClient = &http.Client{Transport: tc.transport}
			}

			_, err := h.CreatePersonalCollection(t.Context(), PersonalCollectionCreateCommand{
				UserID: 1, ProfileID: "p1",
				Request: PersonalCollectionCreateRequest{Name: "Posters", PosterSourceURL: tc.source},
			})
			if apiErr, ok := errors.AsType[*APIError](err); !ok || apiErr.Status != tc.status || (tc.message != "" && apiErr.Message != tc.message) {
				t.Errorf("err = %v, want a %d APIError %q", err, tc.status, tc.message)
			}
			if store.creates != 0 {
				t.Errorf("created %d collections, want none", store.creates)
			}
			line := logs.String()
			if tc.loggedHost != "" && !strings.Contains(line, "host="+tc.loggedHost) {
				t.Errorf("log = %q, want a line naming the source host", line)
			}
			if strings.Contains(line, credential) {
				t.Errorf("log carries the credential: %q", line)
			}
		})
	}
}

// createCountingStore is a personal collection store that counts the
// collections it is asked to create and creates none.
type createCountingStore struct {
	userstore.UserStore
	creates int
}

func (s *createCountingStore) CreateCollection(context.Context, userstore.CreateCollectionInput) (*userstore.Collection, error) {
	s.creates++
	return nil, errors.New("no collection is created in this test")
}

// An import's poster_url is stored and later shown as the collection's
// poster, so it may only be a bundled template poster or an image URL. A bare
// storage key must be refused before anything is created.
func TestImportTMDB_RefusesStorageKeyAsPoster(t *testing.T) {
	cases := []struct {
		name, poster string
		refused      bool
	}{
		{"storage key", "library-posters/1.jpg", true},
		{"escaped path out of the template directory", collectionTemplateImageDir + "%2e%2e/%2e%2e/api/v2/artwork/library-posters/1.jpg", true},
		{"template poster", collectionTemplateImageDir + "tmdb_popular_movies.jpg", false},
		{"image URL", "https://image.example/poster.jpg", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := &createCountingStore{}
			h := NewUserCollectionImportHandler(testUserStoreProvider{store: store}, nil, nil, nil, nil, nil)

			req := UserImportTMDBRequest{Preset: "popular", MediaType: "movie"}
			req.Title = "Popular"
			req.PosterURL = tc.poster
			_, err := h.ImportTMDB(t.Context(), 1, "p1", req)

			apiErr, _ := errors.AsType[*APIError](err)
			refused := apiErr != nil && apiErr.Status == http.StatusBadRequest && apiErr.Field == "poster_url"
			if refused != tc.refused || (store.creates == 0) != tc.refused {
				t.Fatalf("err = %v with %d creates, want refused on poster_url = %v", err, store.creates, tc.refused)
			}
		})
	}
}

// recordingResolver resolves each key to itself and records the keys it was
// asked to sign.
type recordingResolver struct{ asked []string }

func (r *recordingResolver) ResolveURLs(ctx context.Context, keys []string) map[string]catalog.ResolvedImageURL {
	r.asked = append(r.asked, keys...)
	return keyEchoResolver{}.ResolveURLs(ctx, keys)
}

// A personal collection's stored poster is signed only when it is an object in
// that collection's own image directory. Any other stored key reads as no
// poster and never reaches the signer.
func TestPersonalCollectionPoster_SignsOnlyTheCollectionsOwnKeys(t *testing.T) {
	const own = "user-collection-images/c1/poster/original.0123456789abcdef.webp"
	cases := []struct {
		name, stored, want string
	}{
		{"another prefix", "library-posters/1.jpg", ""},
		{"another collection", "user-collection-images/c2/poster/original.0123456789abcdef.webp", ""},
		{"a path out of its directory", "user-collection-images/c1/../c2/poster/original.webp", ""},
		{"its own poster", own, "resolved:" + cardThumbnailPath(own)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resolver := &recordingResolver{}
			h := &UserCollectionImportHandler{ArtworkResolver: resolver}
			view := h.collectionView(t.Context(), userstore.Collection{ID: "c1", PosterURL: tc.stored})
			if view.PosterURL != tc.want {
				t.Fatalf("poster_url = %q, want %q", view.PosterURL, tc.want)
			}
			if tc.want == "" && len(resolver.asked) != 0 {
				t.Fatalf("signer was asked for %q", resolver.asked)
			}
		})
	}
}
