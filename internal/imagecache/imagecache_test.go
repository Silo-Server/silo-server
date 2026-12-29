package imagecache

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"net/http"
	"net/http/httptest"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/Silo-Server/silo-server/internal/metadata"
	"github.com/Silo-Server/silo-server/internal/netguard"
)

const (
	testTMDBProviderID    = "tmdb"
	testMoviesContentType = "movies"
)

// makeTestJPEG generates a minimal solid-color JPEG for use in tests.
func makeTestJPEG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 400, 600))
	for y := range 600 {
		for x := range 400 {
			img.SetRGBA(x, y, color.RGBA{R: 100, G: 149, B: 237, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 80}); err != nil {
		t.Fatalf("makeTestJPEG: encode: %v", err)
	}
	return buf.Bytes()
}

// mockS3 records all Put calls and content lookups for test assertions.
type mockS3 struct {
	mu      sync.Mutex
	puts    []string
	lookups int
	bucket  string
}

type trackedRevision struct {
	originalPath string
	imageType    string
	objectKeys   []string
}

type recordingRevisionTracker struct {
	mu    sync.Mutex
	calls []trackedRevision
	err   error
}

func (t *recordingRevisionTracker) StartArtworkRevision(ctx context.Context, originalPath, imageType string) (bool, error) {
	known := slices.ContainsFunc(t.recorded(), func(call trackedRevision) bool { return call.originalPath == originalPath })
	return !known, t.TrackArtworkRevision(ctx, originalPath, imageType, nil)
}

func (t *recordingRevisionTracker) TrackArtworkRevision(_ context.Context, originalPath, imageType string, objectKeys []string) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.calls = append(t.calls, trackedRevision{
		originalPath: originalPath,
		imageType:    imageType,
		objectKeys:   append([]string(nil), objectKeys...),
	})
	return t.err
}

func (t *recordingRevisionTracker) recorded() []trackedRevision {
	t.mu.Lock()
	defer t.mu.Unlock()
	result := make([]trackedRevision, len(t.calls))
	copy(result, t.calls)
	return result
}

func (m *mockS3) Put(_ context.Context, key string, _ []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.puts = append(m.puts, key)
	return nil
}

func (m *mockS3) Bucket() string { return m.bucket }

func (m *mockS3) Matches(_ context.Context, key string, _ []byte) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.lookups++
	return slices.Contains(m.puts, key), nil
}

func (m *mockS3) keys() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.puts)
}

func TestCacheBytesTracksPendingThenExactRevision(t *testing.T) {
	s3 := &mockS3{bucket: "artwork"}
	tracker := &recordingRevisionTracker{}
	cacher := newWithHTTPClient(s3, nil)
	cacher.SetArtworkRevisionTracker(tracker)

	result, err := cacher.CacheBytes(context.Background(), makeTestJPEG(t), CacheRequest{
		ProviderID:  testTMDBProviderID,
		ContentType: testMoviesContentType,
		ContentID:   "335984",
		ImageType:   metadata.ImagePoster,
	})
	if err != nil {
		t.Fatalf("CacheBytes: %v", err)
	}

	calls := tracker.recorded()
	if len(calls) != 2 {
		t.Fatalf("tracker calls = %d, want pending and complete manifests", len(calls))
	}
	if calls[0].originalPath != result.OriginalPath {
		t.Fatalf("tracked original = %q, want %q", calls[0].originalPath, result.OriginalPath)
	}
	if calls[0].imageType != "poster" {
		t.Fatalf("tracked image type = %q, want poster", calls[0].imageType)
	}
	if len(calls[0].objectKeys) != 0 {
		t.Fatalf("pending keys = %v, want none before uploads complete", calls[0].objectKeys)
	}
	wantKeys := make([]string, 0, len(result.VariantPaths))
	for _, key := range result.VariantPaths {
		wantKeys = append(wantKeys, key)
	}
	sort.Strings(wantKeys)
	if !slices.Equal(calls[1].objectKeys, wantKeys) {
		t.Fatalf("completed keys = %v, want %v", calls[1].objectKeys, wantKeys)
	}
}

// A revision nobody uploaded before is stored without asking the store for each
// size first. One on record is compared, and not uploaded again.
func TestCacheBytesLooksUpOnlyKnownRevisions(t *testing.T) {
	s3 := &mockS3{bucket: "artwork"}
	cacher := newWithHTTPClient(s3, nil)
	cacher.SetArtworkRevisionTracker(&recordingRevisionTracker{})
	data := makeTestJPEG(t)
	req := CacheRequest{ProviderID: testTMDBProviderID, ContentType: testMoviesContentType, ContentID: "335984", ImageType: metadata.ImagePoster}

	first, err := cacher.CacheBytes(t.Context(), data, req)
	if err != nil {
		t.Fatal(err)
	}
	sizes := len(first.VariantPaths)
	if s3.lookups != 0 || first.UploadedVariants != sizes {
		t.Errorf("new revision: %d lookups and %d uploads, want 0 and %d", s3.lookups, first.UploadedVariants, sizes)
	}
	again, err := cacher.CacheBytes(t.Context(), data, req)
	if err != nil {
		t.Fatal(err)
	}
	if s3.lookups != sizes || again.ExistingVariants != sizes || len(s3.puts) != sizes {
		t.Errorf("known revision: %d lookups, %d reused, %d uploads in all, want %d each", s3.lookups, again.ExistingVariants, len(s3.puts), sizes)
	}
}

func TestCacheBytesDoesNotUploadWhenRevisionTrackingFails(t *testing.T) {
	s3 := &mockS3{bucket: "artwork"}
	tracker := &recordingRevisionTracker{err: errors.New("registry unavailable")}
	cacher := newWithHTTPClient(s3, nil)
	cacher.SetArtworkRevisionTracker(tracker)

	_, err := cacher.CacheBytes(context.Background(), makeTestJPEG(t), CacheRequest{
		ProviderID:  testTMDBProviderID,
		ContentType: testMoviesContentType,
		ContentID:   "335984",
		ImageType:   metadata.ImagePoster,
	})
	if err == nil || !strings.Contains(err.Error(), "track artwork revision") {
		t.Fatalf("CacheBytes error = %v, want tracking failure", err)
	}
	if got := len(s3.keys()); got != 0 {
		t.Fatalf("uploaded objects = %d, want 0", got)
	}
}

// startImageServer starts an httptest server that serves JPEG data.
// If statusCode != 200, it returns that status with an empty body.
func startImageServer(t *testing.T, data []byte, statusCode int) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if statusCode != http.StatusOK {
			w.WriteHeader(statusCode)
			return
		}
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = w.Write(data)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// Without private access the cache refuses a local-network source, including
// a host name that only resolves to one when the transport dials it. With
// private access it still refuses a blocked address such as cloud metadata.
func TestCacheRefusesPrivateSources(t *testing.T) {
	srv := startImageServer(t, makeTestJPEG(t), http.StatusOK)
	for _, tc := range []struct {
		name          string
		sourceURL     string
		privateAccess bool
		want          error
	}{
		{"local network", srv.URL + "/poster.jpg", false, netguard.ErrPrivateDestination},
		{"host resolving to local network", strings.Replace(srv.URL, "127.0.0.1", "localhost", 1) + "/poster.jpg", false, netguard.ErrPrivateDestination},
		{"blocked with private access", "http://169.254.169.254/latest/poster.jpg", true, netguard.ErrBlockedDestination},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			if tc.privateAccess {
				ctx = netguard.WithPrivateAccess(ctx)
			}
			s3 := &mockS3{bucket: "media"}
			_, err := New(s3).Cache(ctx, CacheRequest{
				SourceURL:   tc.sourceURL,
				ProviderID:  "tmdb",
				ContentType: "movies",
				ContentID:   "550",
				ImageType:   metadata.ImagePoster,
			})
			if !errors.Is(err, tc.want) {
				t.Fatalf("Cache error = %v, want %v", err, tc.want)
			}
			if got := s3.keys(); len(got) != 0 {
				t.Fatalf("uploaded keys = %v, want none", got)
			}
		})
	}
}

func newWithHTTPClient(s3 ObjectPutter, client *http.Client) *Cacher {
	if client == nil {
		client = http.DefaultClient
	}
	return &Cacher{s3: s3, httpClient: client}
}
