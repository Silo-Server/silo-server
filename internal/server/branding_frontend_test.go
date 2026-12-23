package server

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/fstest"

	"github.com/Silo-Server/silo-server/internal/blobstore"
	"github.com/Silo-Server/silo-server/internal/branding"
)

// fakeSettings is an in-memory branding.SettingsStore.
type fakeSettings map[string]string

func (f fakeSettings) Get(_ context.Context, key string) (string, error) { return f[key], nil }
func (f fakeSettings) Set(_ context.Context, key, value string) error    { f[key] = value; return nil }

// fakeAssetStore is an in-memory branding.AssetStore.
type fakeAssetStore struct{ data map[string][]byte }

func (f *fakeAssetStore) Put(_ context.Context, key string, data []byte) error {
	f.data[key] = data
	return nil
}
func (f *fakeAssetStore) Get(_ context.Context, key string) (io.ReadCloser, blobstore.ObjectInfo, error) {
	if d, ok := f.data[key]; ok {
		return io.NopCloser(bytes.NewReader(d)), blobstore.ObjectInfo{Key: key, Size: int64(len(d))}, nil
	}
	return nil, blobstore.ObjectInfo{}, blobstore.ErrNotFound
}
func (f *fakeAssetStore) Stat(_ context.Context, key string) (blobstore.ObjectInfo, error) {
	if d, ok := f.data[key]; ok {
		return blobstore.ObjectInfo{Key: key, Size: int64(len(d))}, nil
	}
	return blobstore.ObjectInfo{}, blobstore.ErrNotFound
}

// TestFrontendCustomSvgFaviconIsHardened guards the stored-XSS mitigation: an
// admin-uploaded SVG favicon must be served with nosniff + a sandboxing CSP so
// it cannot execute scripts when navigated to directly on the app origin.
func TestFrontendCustomSvgFaviconIsHardened(t *testing.T) {
	store := &fakeAssetStore{data: map[string][]byte{"branding/favicon/abc.svg": []byte("<svg/>")}}
	prevFS, prevBranding := WebDistFS, Branding
	WebDistFS = fstest.MapFS{
		"index.html":  &fstest.MapFile{Data: []byte("<title>Silo</title>")},
		"favicon.ico": &fstest.MapFile{Data: []byte("STATIC_ICO")},
	}
	Branding = branding.NewService(fakeSettings{"branding.favicon_ref": "abc.svg"}, store)
	t.Cleanup(func() { WebDistFS, Branding = prevFS, prevBranding })

	rr := httptest.NewRecorder()
	FrontendHandler().ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/favicon.ico", nil))

	if rr.Code != http.StatusOK || rr.Body.String() != "<svg/>" {
		t.Fatalf("expected custom svg favicon, got status=%d body=%q", rr.Code, rr.Body.String())
	}
	if got := rr.Header().Get("Content-Security-Policy"); got != branding.AssetContentSecurityPolicy {
		t.Fatalf("favicon CSP = %q, want sandboxing policy", got)
	}
	if got := rr.Header().Get("X-Content-Type-Options"); got != "nosniff" {
		t.Fatalf("favicon nosniff = %q", got)
	}
}
