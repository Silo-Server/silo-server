package apiv2

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/blobstore"
	"github.com/Silo-Server/silo-server/internal/branding"
)

type brandingSettings map[string]string

func (s brandingSettings) Get(_ context.Context, key string) (string, error) { return s[key], nil }
func (s brandingSettings) Set(_ context.Context, key, value string) error    { s[key] = value; return nil }

type brandingAssets struct{}

func (brandingAssets) Put(context.Context, string, []byte) error { return nil }
func (brandingAssets) Get(_ context.Context, key string) (io.ReadCloser, blobstore.ObjectInfo, error) {
	return io.NopCloser(bytes.NewReader([]byte(`<svg xmlns="http://www.w3.org/2000/svg"/>`))), blobstore.ObjectInfo{Key: key, Size: 42}, nil
}
func (brandingAssets) Stat(context.Context, string) (blobstore.ObjectInfo, error) {
	return blobstore.ObjectInfo{}, nil
}
func brandingHandler() http.Handler {
	settings := brandingSettings{branding.KeyServerName: "Synthetic Server", "branding.favicon_ref": "abc.svg", branding.KeyAccentColor: "#5bc39d"}
	return NewHandler(Dependencies{Branding: branding.NewService(settings, brandingAssets{})})
}
func TestBrandingAssetConditionalVersionAndHead(t *testing.T) {
	h := brandingHandler()
	path := Prefix + "/branding/assets/favicon?v=abc.svg"
	got := do(t, h, "GET", path, "", map[string]string{"Accept": "image/svg+xml"})
	if got.Code != 200 || got.Header().Get("Content-Type") != "image/svg+xml" || !strings.HasPrefix(got.Body.String(), "<svg") || got.Header().Get("ETag") != `"abc.svg"` || got.Header().Get("Cache-Control") != "public, max-age=2592000, immutable" || got.Header().Get("Content-Security-Policy") != branding.AssetContentSecurityPolicy || got.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatal(got.Code, got.Header(), got.Body.String())
	}
	head := do(t, h, "HEAD", path, "", nil)
	if head.Code != 200 || head.Body.Len() != 0 || head.Header().Get("Content-Length") != got.Header().Get("Content-Length") {
		t.Fatal(head.Code, head.Header(), head.Body.String())
	}
	cached := do(t, h, "GET", path, "", map[string]string{"If-None-Match": `W/"abc.svg", "other"`})
	if cached.Code != 304 || cached.Body.Len() != 0 || cached.Header().Get("ETag") != `"abc.svg"` {
		t.Fatal(cached.Code, cached.Header())
	}
	requireProblem(t, do(t, h, "GET", path, "", map[string]string{"If-Match": `"stale"`}), TypePreconditionFailed)
	stale := do(t, h, "GET", Prefix+"/branding/assets/favicon?v=old.svg", "", nil)
	requireProblem(t, stale, TypeNotFound)
	if strings.Contains(stale.Header().Get("Cache-Control"), "immutable") {
		t.Fatal("stale URL was cacheable")
	}
	current := do(t, h, "GET", Prefix+"/branding/assets/favicon", "", nil)
	if current.Code != 200 || strings.Contains(current.Header().Get("Cache-Control"), "immutable") {
		t.Fatal(current.Code, current.Header())
	}
	requireProblem(t, do(t, h, "GET", Prefix+"/branding/assets/unknown", "", nil), TypeNotFound)
	requireProblem(t, do(t, h, "GET", Prefix+"/branding/assets/mark", "", nil), TypeNotFound)
	requireProblem(t, do(t, NewHandler(Dependencies{}), "GET", path, "", nil), TypeDependencyUnavailable)
}

type countingBrandingStore struct {
	objects map[string][]byte
	gets    int
	stats   int
}

func (s *countingBrandingStore) Put(_ context.Context, key string, data []byte) error {
	s.objects[key] = bytes.Clone(data)
	return nil
}

func (s *countingBrandingStore) Get(_ context.Context, key string) (io.ReadCloser, blobstore.ObjectInfo, error) {
	s.gets++
	data, ok := s.objects[key]
	if !ok {
		return nil, blobstore.ObjectInfo{}, blobstore.ErrNotFound
	}
	return io.NopCloser(bytes.NewReader(bytes.Clone(data))), blobstore.ObjectInfo{Key: key, Size: int64(len(data))}, nil
}

func (s *countingBrandingStore) Stat(_ context.Context, key string) (blobstore.ObjectInfo, error) {
	s.stats++
	data, ok := s.objects[key]
	if !ok {
		return blobstore.ObjectInfo{}, blobstore.ErrNotFound
	}
	return blobstore.ObjectInfo{Key: key, Size: int64(len(data))}, nil
}

type countingBrandingSettings struct {
	brandingSettings
	gets int
}

func (s *countingBrandingSettings) Get(ctx context.Context, key string) (string, error) {
	s.gets++
	return s.brandingSettings.Get(ctx, key)
}

// TestBrandingAssetReadsSettingsOnceAndStorageOnlyWhenNeeded pins the cost of
// an asset request: one settings read (a Postgres query in production), no
// storage call for a 304, 412 or stale version, a Stat for a cold HEAD, and one
// object read for the first GET after which memory serves.
func TestBrandingAssetReadsSettingsOnceAndStorageOnlyWhenNeeded(t *testing.T) {
	body := []byte(`<svg xmlns="http://www.w3.org/2000/svg"><circle r="4"/></svg>`)
	store := &countingBrandingStore{objects: map[string][]byte{
		"branding/favicon/abc.svg": body,
	}}
	settings := &countingBrandingSettings{brandingSettings: brandingSettings{
		"branding.favicon_ref":  "abc.svg",
		"branding.wordmark_ref": "missing.webp",
	}}
	h := NewHandler(Dependencies{Branding: branding.NewService(settings, store)})
	path := Prefix + "/branding/assets/favicon?v=abc.svg"
	request := func(method, target string, hdr map[string]string) *httptest.ResponseRecorder {
		t.Helper()
		settings.gets = 0
		rec := do(t, h, method, target, "", hdr)
		if settings.gets != 1 {
			t.Fatalf("%s %s %v read settings %d times, want 1", method, target, hdr, settings.gets)
		}
		return rec
	}

	notMod := request(http.MethodGet, path, map[string]string{"If-None-Match": `"abc.svg"`})
	if notMod.Code != http.StatusNotModified || notMod.Header().Get("ETag") != `"abc.svg"` || notMod.Header().Get("Cache-Control") != "public, max-age=2592000, immutable" {
		t.Fatalf("cold 304: status=%d headers=%v", notMod.Code, notMod.Header())
	}
	requireProblem(t, request(http.MethodGet, Prefix+"/branding/assets/favicon?v=stale.svg", nil), TypeNotFound)
	requireProblem(t, request(http.MethodGet, path, map[string]string{"If-Match": `"other"`}), TypePreconditionFailed)
	if store.gets != 0 || store.stats != 0 {
		t.Fatalf("304, stale version and 412 touched storage: gets=%d stats=%d", store.gets, store.stats)
	}

	wantLen := strconv.Itoa(len(body))
	head := request(http.MethodHead, path, nil)
	if head.Code != http.StatusOK || head.Body.Len() != 0 || head.Header().Get("Content-Length") != wantLen {
		t.Fatalf("cold HEAD: status=%d len=%d headers=%v", head.Code, head.Body.Len(), head.Header())
	}
	if store.gets != 0 || store.stats != 1 {
		t.Fatalf("cold HEAD storage calls: gets=%d stats=%d, want 0/1", store.gets, store.stats)
	}

	for i := range 3 {
		got := request(http.MethodGet, path, nil)
		if got.Code != http.StatusOK || got.Body.String() != string(body) {
			t.Fatalf("GET #%d: status=%d body=%q", i, got.Code, got.Body.String())
		}
	}
	warmHead := request(http.MethodHead, path, nil)
	if warmHead.Code != http.StatusOK || warmHead.Header().Get("Content-Length") != wantLen {
		t.Fatalf("warm HEAD: status=%d headers=%v", warmHead.Code, warmHead.Header())
	}
	if store.gets != 1 || store.stats != 1 {
		t.Fatalf("repeat hits touched storage: gets=%d stats=%d, want 1/1", store.gets, store.stats)
	}

	// A ref whose object is missing answers 404 without the immutable lifetime.
	missing := request(http.MethodGet, Prefix+"/branding/assets/wordmark?v=missing.webp", nil)
	requireProblem(t, missing, TypeNotFound)
	if strings.Contains(missing.Header().Get("Cache-Control"), "immutable") {
		t.Fatalf("missing object 404 leaked immutable Cache-Control: %q", missing.Header().Get("Cache-Control"))
	}
}
