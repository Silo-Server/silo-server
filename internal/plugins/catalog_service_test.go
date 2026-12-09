package plugins

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
)

func TestFetchRepositoryIndexUsesIfNoneMatchAnd304(t *testing.T) {
	const (
		bodyV1 = `{"plugins":[{"manifest":{"plugin_id":"silo.tmdb","version":"1.0.0"},"binaries":{"linux/amd64":{"url":"https://example.invalid/p1","checksum":""}}}]}`
		bodyV2 = `{"plugins":[{"manifest":{"plugin_id":"silo.tmdb","version":"1.1.0"},"binaries":{"linux/amd64":{"url":"https://example.invalid/p2","checksum":""}}}]}`
	)
	var (
		currentBody atomic.Value
		currentETag atomic.Value
		status200s  atomic.Int32
		status304s  atomic.Int32
		lastINM     atomic.Value
	)
	currentBody.Store(bodyV1)
	currentETag.Store(`"etag-v1"`)
	lastINM.Store("")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		inm := r.Header.Get("If-None-Match")
		lastINM.Store(inm)
		etag := currentETag.Load().(string)
		if etag != "" {
			w.Header().Set("ETag", etag)
			if inm == etag {
				status304s.Add(1)
				w.WriteHeader(http.StatusNotModified)
				return
			}
		}
		status200s.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(currentBody.Load().(string)))
	}))
	t.Cleanup(srv.Close)

	svc := NewCatalogService(nil, CatalogServiceOptions{HTTPClient: srv.Client()})

	// 1. Cold fetch: 200 OK, caches ETag and body.
	idx1, err := svc.fetchRepositoryIndex(t.Context(), srv.URL+"/index.json", "test catalog")
	if err != nil {
		t.Fatalf("cold fetch: %v", err)
	}
	if len(idx1.Plugins) != 1 || idx1.Plugins[0].Manifest.GetVersion() != "1.0.0" {
		t.Fatalf("cold index = %+v", idx1)
	}
	if status200s.Load() != 1 || status304s.Load() != 0 {
		t.Fatalf("cold counts: 200=%d 304=%d", status200s.Load(), status304s.Load())
	}

	// Mutating the returned map must not poison subsequent 304 decodes.
	idx1.Plugins[0].Binaries["linux/amd64"] = PlatformBinary{URL: "mutated"}

	// 2. Warm poll: sends If-None-Match and reuses cached body on 304.
	idx2, err := svc.fetchRepositoryIndex(t.Context(), srv.URL+"/index.json", "test catalog")
	if err != nil {
		t.Fatalf("warm fetch: %v", err)
	}
	if lastINM.Load().(string) != `"etag-v1"` {
		t.Fatalf("If-None-Match = %q, want %q", lastINM.Load().(string), `"etag-v1"`)
	}
	if status200s.Load() != 1 || status304s.Load() != 1 {
		t.Fatalf("warm counts: 200=%d 304=%d, want 1/1", status200s.Load(), status304s.Load())
	}
	if idx2.Plugins[0].Binaries["linux/amd64"].URL != "https://example.invalid/p1" {
		t.Fatalf("304 decode saw caller mutation: %+v", idx2.Plugins[0].Binaries)
	}

	// 3. Size-limited call smaller than cached payload must not bypass the limit via 304.
	if _, err := svc.fetchRepositoryIndexLimited(t.Context(), srv.URL+"/index.json", "test catalog", 16); err == nil {
		t.Fatal("limited fetch bypassed size bound via ETag cache")
	}

	// 4. Updated catalog returns 200 with new ETag and refreshes cache.
	currentBody.Store(bodyV2)
	currentETag.Store(`"etag-v2"`)
	idx3, err := svc.fetchRepositoryIndex(t.Context(), srv.URL+"/index.json", "test catalog")
	if err != nil {
		t.Fatalf("updated fetch: %v", err)
	}
	if idx3.Plugins[0].Manifest.GetVersion() != "1.1.0" {
		t.Fatalf("updated version = %q, want 1.1.0", idx3.Plugins[0].Manifest.GetVersion())
	}
	// Next poll sends the refreshed ETag and gets 304 again.
	if _, err := svc.fetchRepositoryIndex(t.Context(), srv.URL+"/index.json", "test catalog"); err != nil {
		t.Fatalf("second warm fetch: %v", err)
	}
	if lastINM.Load().(string) != `"etag-v2"` || status304s.Load() != 2 {
		t.Fatalf("refreshed warm: INM=%q 304s=%d", lastINM.Load().(string), status304s.Load())
	}

	// 5. Server dropping ETag clears cached ETag so later requests omit If-None-Match.
	currentETag.Store("")
	if _, err := svc.fetchRepositoryIndex(t.Context(), srv.URL+"/index.json", "test catalog"); err != nil {
		t.Fatalf("no-etag fetch: %v", err)
	}
	if _, err := svc.fetchRepositoryIndex(t.Context(), srv.URL+"/index.json", "test catalog"); err != nil {
		t.Fatalf("post-clear fetch: %v", err)
	}
	if got := lastINM.Load().(string); got != "" {
		t.Fatalf("stale If-None-Match sent after ETag disappeared: %q", got)
	}
}

// A concurrent 304 whose refreshed ETag belongs to an older cached entry must
// never overwrite a newer 200 entry already stored in the index cache.
func TestFetchRepositoryIndex304DoesNotOverwriteNewer200Cache(t *testing.T) {
	const (
		bodyV1 = `{"plugins":[{"manifest":{"plugin_id":"silo.tmdb","version":"1.0.0"}}]}`
		bodyV2 = `{"plugins":[{"manifest":{"plugin_id":"silo.tmdb","version":"2.0.0"}}]}`
	)
	var reqCount atomic.Int32
	staleStarted := make(chan struct{})
	releaseStale := make(chan struct{})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch reqCount.Add(1) {
		case 1:
			w.Header().Set("ETag", `"v1"`)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(bodyV1))
		case 2:
			// Request A: holds with If-None-Match: "v1" until request B stores v2,
			// then answers 304 with a refreshed ETag for v1.
			close(staleStarted)
			select {
			case <-releaseStale:
			case <-r.Context().Done(): // the test failed before releasing it
				return
			}
			w.Header().Set("ETag", `W/"v1"`)
			w.WriteHeader(http.StatusNotModified)
		case 3:
			// Request B: returns a newer 200 response with ETag "v2".
			w.Header().Set("ETag", `"v2"`)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(bodyV2))
		default:
			if r.Header.Get("If-None-Match") == `"v2"` {
				w.Header().Set("ETag", `"v2"`)
				w.WriteHeader(http.StatusNotModified)
				return
			}
			t.Errorf("unexpected If-None-Match = %q after concurrent 200", r.Header.Get("If-None-Match"))
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	t.Cleanup(srv.Close)

	svc := NewCatalogService(nil, CatalogServiceOptions{HTTPClient: srv.Client()})
	indexURL := srv.URL + "/index.json"

	if _, err := svc.fetchRepositoryIndex(t.Context(), indexURL, "test catalog"); err != nil {
		t.Fatalf("seed v1: %v", err)
	}

	staleDone := make(chan error, 1)
	go func() {
		_, err := svc.fetchRepositoryIndex(t.Context(), indexURL, "test catalog")
		staleDone <- err
	}()
	<-staleStarted

	// Request B updates the cache to v2 while request A is in flight.
	idxB, err := svc.fetchRepositoryIndex(t.Context(), indexURL, "test catalog")
	if err != nil || idxB.Plugins[0].Manifest.GetVersion() != "2.0.0" {
		t.Fatalf("concurrent 200 fetch: idx=%+v err=%v", idxB, err)
	}

	// Release request A's delayed 304 (ETag W/"v1").
	close(releaseStale)
	if err := <-staleDone; err != nil {
		t.Fatalf("delayed 304 fetch: %v", err)
	}

	// Next poll must still send If-None-Match: "v2" and decode v2, not v1.
	idxNext, err := svc.fetchRepositoryIndex(t.Context(), indexURL, "test catalog")
	if err != nil {
		t.Fatalf("post-race poll: %v", err)
	}
	if got := idxNext.Plugins[0].Manifest.GetVersion(); got != "2.0.0" {
		t.Fatalf("cached version regressed to %q, want 2.0.0", got)
	}
}

// A repository that redirects to a new URL serving the same ETag gets the new
// body, not a 304 for the old one: the validator goes only to the URL that
// issued it.
func TestFetchRepositoryIndexSendsValidatorOnlyToItsURL(t *testing.T) {
	const (
		bodyOld = `{"plugins":[{"manifest":{"plugin_id":"silo.tmdb","version":"1.0.0"}}]}`
		bodyNew = `{"plugins":[{"manifest":{"plugin_id":"silo.tmdb","version":"2.0.0"}}]}`
	)
	var redirect atomic.Bool
	var redirectConditional, moved304s atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("ETag", `"same"`)
		switch {
		case r.URL.Path == "/index.json" && redirect.Load():
			if r.Header.Get("If-None-Match") != "" {
				redirectConditional.Add(1)
			}
			http.Redirect(w, r, "/moved.json", http.StatusFound)
		case r.URL.Path == "/index.json":
			_, _ = w.Write([]byte(bodyOld))
		case r.Header.Get("If-None-Match") == `"same"`:
			moved304s.Add(1)
			w.WriteHeader(http.StatusNotModified)
		default:
			_, _ = w.Write([]byte(bodyNew))
		}
	}))
	t.Cleanup(srv.Close)
	svc := NewCatalogService(nil, CatalogServiceOptions{HTTPClient: srv.Client()})
	indexURL := srv.URL + "/index.json"

	if _, err := svc.fetchRepositoryIndex(t.Context(), indexURL, "test catalog"); err != nil {
		t.Fatalf("seed: %v", err)
	}
	redirect.Store(true)
	for i := range 2 {
		idx, err := svc.fetchRepositoryIndex(t.Context(), indexURL, "test catalog")
		if err != nil {
			t.Fatalf("fetch %d after redirect: %v", i, err)
		}
		if got := idx.Plugins[0].Manifest.GetVersion(); got != "2.0.0" {
			t.Fatalf("fetch %d after redirect served version %q, want 2.0.0", i, got)
		}
	}
	// The first fetch sends the old validator to the old URL only; the second
	// sends the new one to the moved URL only.
	if redirectConditional.Load() != 1 || moved304s.Load() != 1 {
		t.Fatalf("conditional requests: %d to the old URL, %d to the moved one; want 1 each", redirectConditional.Load(), moved304s.Load())
	}
}

// An index served with Cache-Control: no-store is not kept, and it replaces
// any entry kept from an earlier response.
func TestFetchRepositoryIndexHonorsNoStore(t *testing.T) {
	var noStore atomic.Bool
	var conditional atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("If-None-Match") != "" {
			conditional.Add(1)
		}
		w.Header().Set("ETag", `"v1"`)
		if noStore.Load() {
			w.Header().Set("Cache-Control", "private, No-Store")
		}
		_, _ = w.Write([]byte(`{"plugins":[]}`))
	}))
	t.Cleanup(srv.Close)
	svc := NewCatalogService(nil, CatalogServiceOptions{HTTPClient: srv.Client()})
	indexURL := srv.URL + "/index.json"

	if _, err := svc.fetchRepositoryIndex(t.Context(), indexURL, "test catalog"); err != nil {
		t.Fatalf("seed: %v", err)
	}
	noStore.Store(true)
	for i := range 2 {
		if _, err := svc.fetchRepositoryIndex(t.Context(), indexURL, "test catalog"); err != nil {
			t.Fatalf("no-store fetch %d: %v", i, err)
		}
	}
	if _, ok := svc.indexCache.get(indexURL); ok || conditional.Load() != 1 {
		t.Fatalf("after no-store: cached = %v, conditional requests = %d; want none cached and 1", ok, conditional.Load())
	}
}

// The index cache counts keys, ETags and URLs with bodies against its bounds,
// drops an entry over them along with the stale entry it replaces, and evicts
// other entries to stay within the total bound.
func TestRepositoryIndexCacheBounds(t *testing.T) {
	var cache repositoryIndexCache
	validator := func(etag string) packageResourceValidator {
		return packageResourceValidator{etag: etag, url: "https://example.invalid/index.json"}
	}
	cache.store("a", validator(`"a1"`), []byte(`{"plugins":[]}`))
	cache.store("a", validator(`"a2"`), make([]byte, maxCachedRepositoryIndexBytes-8))
	if _, ok := cache.get("a"); ok || cache.bytes != 0 {
		t.Fatalf("index over the bound with its URL: cached = %v, bytes = %d, want neither", ok, cache.bytes)
	}

	longETag := strings.Repeat("e", maxCachedRepositoryIndexETagBytes+1)
	cache.store("a", validator(longETag), []byte(`{"plugins":[]}`))
	if _, ok := cache.get("a"); ok {
		t.Fatal("an ETag over its bound was cached")
	}
	cache.store("a", validator(`"a3"`), []byte(`{"plugins":[]}`))
	cache.refreshETag("a", validator(`"a3"`), longETag)
	if _, ok := cache.get("a"); ok || cache.bytes != 0 {
		t.Fatalf("a 304 lengthening the ETag past its bound: cached = %v, bytes = %d, want neither", ok, cache.bytes)
	}

	fits := maxRepositoryIndexCacheBytes / maxCachedRepositoryIndexBytes
	large := make([]byte, maxCachedRepositoryIndexBytes-64)
	for i := range fits + 2 {
		cache.store(strconv.Itoa(i), validator(`"e"`), large)
	}
	total := 0
	for key, entry := range cache.entries {
		total += len(key) + len(entry.validator.etag) + len(entry.validator.url) + len(entry.raw)
	}
	if len(cache.entries) != fits || cache.bytes != total || total > maxRepositoryIndexCacheBytes {
		t.Fatalf("cache holds %d entries, counts %d bytes of %d; want %d entries within %d bytes", len(cache.entries), cache.bytes, total, fits, maxRepositoryIndexCacheBytes)
	}
	if _, ok := cache.get(strconv.Itoa(fits + 1)); !ok {
		t.Fatal("the newest index was evicted")
	}
}
