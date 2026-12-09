package plugins

import (
	"net/http"
	"net/http/httptest"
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
