package branding

import (
	"bytes"
	"context"
	"errors"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/blobstore"
)

type memSettings struct {
	mu   sync.Mutex
	vals map[string]string
}

func (m *memSettings) Get(_ context.Context, key string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.vals[key], nil
}

func (m *memSettings) Set(_ context.Context, key, value string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.vals[key] = value
	return nil
}

type countingAssetStore struct {
	mu      sync.Mutex
	objects map[string][]byte
	gets    int
	stats   int
	bytes   int64
}

func (s *countingAssetStore) Put(_ context.Context, key string, data []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.objects[key] = bytes.Clone(data)
	return nil
}

func (s *countingAssetStore) Get(_ context.Context, key string) (io.ReadCloser, blobstore.ObjectInfo, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.gets++
	data, ok := s.objects[key]
	if !ok {
		return nil, blobstore.ObjectInfo{}, blobstore.ErrNotFound
	}
	s.bytes += int64(len(data))
	return io.NopCloser(bytes.NewReader(bytes.Clone(data))), blobstore.ObjectInfo{Key: key, Size: int64(len(data))}, nil
}

func (s *countingAssetStore) Stat(_ context.Context, key string) (blobstore.ObjectInfo, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stats++
	data, ok := s.objects[key]
	if !ok {
		return blobstore.ObjectInfo{}, blobstore.ErrNotFound
	}
	return blobstore.ObjectInfo{Key: key, Size: int64(len(data))}, nil
}

func TestServiceCachesBrandingAssetsByKindAndRef(t *testing.T) {
	settings := &memSettings{vals: map[string]string{
		"branding.favicon_ref": "v1.svg",
	}}
	v1Bytes := []byte(`<svg xmlns="http://www.w3.org/2000/svg"><circle r="1"/></svg>`)
	v2Bytes := []byte(`<svg xmlns="http://www.w3.org/2000/svg"><rect width="2" height="2"/></svg>`)
	store := &countingAssetStore{objects: map[string][]byte{
		"branding/favicon/v1.svg": v1Bytes,
		"branding/favicon/v2.svg": v2Bytes,
	}}
	svc := NewService(settings, store)

	// AssetRef hits settings only (0 S3 calls).
	ref, ct, err := svc.AssetRef(t.Context(), KindFavicon)
	if err != nil || ref != "v1.svg" || ct != "image/svg+xml" {
		t.Fatalf("AssetRef = (%q, %q, %v)", ref, ct, err)
	}
	if store.gets != 0 || store.stats != 0 {
		t.Fatalf("AssetRef touched store: gets=%d stats=%d", store.gets, store.stats)
	}

	// Cold AssetSize stats the object without reading its body.
	size, err := svc.AssetSize(t.Context(), KindFavicon, ref)
	if err != nil || size != int64(len(v1Bytes)) {
		t.Fatalf("cold AssetSize = (%d, %v)", size, err)
	}
	if store.gets != 0 || store.stats != 1 || store.bytes != 0 {
		t.Fatalf("cold AssetSize store traffic: gets=%d stats=%d bytes=%d", store.gets, store.stats, store.bytes)
	}

	// The first read fetches the object; later reads and sizes come from memory.
	for range 2 {
		got, err := svc.AssetData(t.Context(), KindFavicon, ref)
		if err != nil || !bytes.Equal(got, v1Bytes) {
			t.Fatalf("AssetData = (%q, %v)", got, err)
		}
	}
	if _, err := svc.AssetSize(t.Context(), KindFavicon, ref); err != nil {
		t.Fatalf("warm AssetSize err = %v", err)
	}
	if store.gets != 1 || store.stats != 1 || store.bytes != int64(len(v1Bytes)) {
		t.Fatalf("warm repeat reads hit store: gets=%d stats=%d bytes=%d", store.gets, store.stats, store.bytes)
	}

	// Cross-replica update: settings ref rotates to v2.svg -> cache misses and loads v2.
	_ = settings.Set(t.Context(), "branding.favicon_ref", "v2.svg")
	got3, _, ref3, err := svc.GetAsset(t.Context(), KindFavicon)
	if err != nil || ref3 != "v2.svg" || !bytes.Equal(got3, v2Bytes) {
		t.Fatalf("rotated GetAsset = (%q, %q, %v)", got3, ref3, err)
	}
	if store.gets != 2 {
		t.Fatalf("rotated GetAsset gets=%d, want 2", store.gets)
	}

	// DeleteAsset evicts cache and returns ErrAssetNotConfigured without touching store.
	if err := svc.DeleteAsset(t.Context(), KindFavicon); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := svc.GetAsset(t.Context(), KindFavicon); !errors.Is(err, ErrAssetNotConfigured) {
		t.Fatalf("deleted GetAsset err = %v, want ErrAssetNotConfigured", err)
	}
	if store.gets != 2 {
		t.Fatalf("deleted GetAsset touched store: gets=%d", store.gets)
	}
}

// Cached bytes stand in for storage only for cachedAssetTTL, so a replica
// with a warm cache stops serving an object deleted out of band.
func TestServiceCachedAssetExpires(t *testing.T) {
	data := []byte(`<svg xmlns="http://www.w3.org/2000/svg"><circle r="1"/></svg>`)
	settings := &memSettings{vals: map[string]string{"branding.favicon_ref": "v1.svg"}}
	store := &countingAssetStore{objects: map[string][]byte{"branding/favicon/v1.svg": data}}
	svc := NewService(settings, store)
	now := time.Unix(1_700_000_000, 0)
	svc.now = func() time.Time { return now }

	if _, err := svc.AssetData(t.Context(), KindFavicon, "v1.svg"); err != nil {
		t.Fatal(err)
	}
	delete(store.objects, "branding/favicon/v1.svg")
	now = now.Add(cachedAssetTTL - time.Second)
	if _, err := svc.AssetData(t.Context(), KindFavicon, "v1.svg"); err != nil || store.gets != 1 {
		t.Fatalf("within the TTL: err=%v gets=%d, want the cached bytes", err, store.gets)
	}
	now = now.Add(time.Second)
	if _, err := svc.AssetSize(t.Context(), KindFavicon, "v1.svg"); !errors.Is(err, ErrAssetNotConfigured) {
		t.Fatalf("AssetSize after the TTL err = %v, want ErrAssetNotConfigured", err)
	}
	if _, err := svc.AssetData(t.Context(), KindFavicon, "v1.svg"); !errors.Is(err, ErrAssetNotConfigured) {
		t.Fatalf("AssetData after the TTL err = %v, want ErrAssetNotConfigured", err)
	}
}
