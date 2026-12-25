package handlers

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/Silo-Server/silo-server/internal/blobstore"
	"github.com/Silo-Server/silo-server/internal/blobstore/blobstoretest"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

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
// gets a 500 that repeats none of the store's own words, or a 403 when the
// store says the profile is not the creator.
func TestUploadPersonalCollectionPoster_FailedUpdateKeepsStoredPoster(t *testing.T) {
	const storeWords = "bucket silo-private refused the write"
	for _, tc := range []struct {
		name      string
		updateErr error
		want      int
	}{
		{"store failure", errors.New(storeWords), http.StatusInternalServerError},
		{"not the creator", userstore.ErrCollectionNotCreator, http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			artwork, err := blobstore.NewFilesystem(t.TempDir())
			if err != nil {
				t.Fatalf("NewFilesystem: %v", err)
			}
			oldPath := seedPersonalPoster(t, artwork)
			store := &posterUpdateStore{posterURL: oldPath, updateErr: tc.updateErr}
			h := NewCollectionHandler(testUserStoreProvider{store: store})
			h.ArtworkStore = artwork
			h.ArtworkReservations = &fakeCollectionReserver{}

			_, err = h.UploadPersonalCollectionPoster(t.Context(), 1, "p1", "c1", testCollectionSolidJPEG(t))
			if apiErr, ok := errors.AsType[*APIError](err); !ok || apiErr.Status != tc.want || strings.Contains(apiErr.Message, storeWords) {
				t.Fatalf("err = %v, want a %d without the store's error text", err, tc.want)
			}
			for _, key := range []string{oldPath, cardThumbnailPath(oldPath)} {
				if _, err := artwork.Stat(t.Context(), key); err != nil {
					t.Fatalf("stored poster %q is gone after a failed update: %v", key, err)
				}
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
