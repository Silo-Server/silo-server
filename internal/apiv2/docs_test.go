package apiv2

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/httpstream"
)

func TestAPIDocsAssets(t *testing.T) {
	h := httpstream.CompressWithExclusions(nil, IdentityEncoded)(NewHandler(Dependencies{}))
	for _, tc := range []struct {
		path, mediaType, contains string
		raw                       []byte
	}{
		{"/api/v2/docs", "text/html", "<title>Silo API documentation</title>", docsHTML},
		{"/api/v2/docs/init.js", "text/javascript", "openapi.json", docsInitializer},
		{"/api/v2/docs/swagger-ui-bundle.js", "text/javascript", "SwaggerUIBundle", docsScript},
		{"/api/v2/docs/swagger-ui.css", "text/css", ".swagger-ui", docsStylesheet},
		{"/api/v2/docs/swagger-ui-bundle.js.LICENSE.txt", "text/plain", "Apache License", docsLicenseNotices},
	} {
		t.Run(tc.path, func(t *testing.T) {
			// A browser's Accept header must not enter the JSON negotiation gate.
			get := do(t, h, http.MethodGet, tc.path, "", map[string]string{"Accept": tc.mediaType})
			if get.Code != http.StatusOK || !strings.Contains(get.Body.String(), tc.contains) {
				t.Fatalf("GET: status=%d, bytes=%d", get.Code, get.Body.Len())
			}
			if get.Header().Get("Content-Type") != tc.mediaType+"; charset=utf-8" || get.Header().Get("Content-Length") != strconv.Itoa(get.Body.Len()) {
				t.Fatalf("asset headers: %v", get.Header())
			}
			if get.Header().Get("Cache-Control") != "no-cache" || get.Header().Get("X-Content-Type-Options") != "nosniff" || !strings.Contains(get.Header().Get("Content-Security-Policy"), "connect-src 'self'") {
				t.Fatalf("cache and browser policy: %v", get.Header())
			}
			etag := get.Header().Get("ETag")
			if !strings.HasPrefix(etag, `W/"`) {
				t.Fatalf("ETag = %q, want a weak tag", etag)
			}
			head := do(t, h, http.MethodHead, tc.path, "", nil)
			if head.Code != http.StatusOK || head.Body.Len() != 0 || head.Header().Get("Content-Length") != get.Header().Get("Content-Length") || head.Header().Get("ETag") != etag {
				t.Fatalf("HEAD: status=%d, bytes=%d, headers=%v", head.Code, head.Body.Len(), head.Header())
			}

			// The asset goes out precompressed with its encoded length, on
			// HEAD too, and every answer varies on Accept-Encoding.
			gz := map[string]string{"Accept-Encoding": "gzip"}
			comp := do(t, h, http.MethodGet, tc.path, "", gz)
			length := comp.Header().Get("Content-Length")
			if length != strconv.Itoa(comp.Body.Len()) || !bytes.Equal(gunzipped(t, comp).Body.Bytes(), tc.raw) {
				t.Fatalf("gzip GET: Content-Length %q for %d bytes, or the body differs", length, comp.Body.Len())
			}
			headComp := do(t, h, http.MethodHead, tc.path, "", gz)
			if headComp.Body.Len() != 0 || headComp.Header().Get("Content-Encoding") != "gzip" || headComp.Header().Get("Content-Length") != length {
				t.Fatalf("gzip HEAD: bytes=%d, headers=%v", headComp.Body.Len(), headComp.Header())
			}
			cached := do(t, h, http.MethodGet, tc.path, "", map[string]string{"If-None-Match": etag})
			if cached.Code != http.StatusNotModified || cached.Body.Len() != 0 || cached.Header().Get("ETag") != etag {
				t.Fatalf("304: status=%d, bytes=%d, headers=%v", cached.Code, cached.Body.Len(), cached.Header())
			}
			for _, rec := range []*httptest.ResponseRecorder{get, comp, cached} {
				if vary := rec.Header().Values("Vary"); len(vary) != 1 || vary[0] != "Accept-Encoding" {
					t.Fatalf("%d Vary = %v, want Accept-Encoding", rec.Code, vary)
				}
			}
			requireWeakReadIfMatch(t, h, tc.path, nil, etag)
			requireProblem(t, do(t, h, http.MethodGet, tc.path, "", map[string]string{"If-None-Match": "broken"}), TypeMalformedRequest)

			post := do(t, h, http.MethodPost, tc.path, "", nil)
			if post.Code != http.StatusMethodNotAllowed || post.Header().Get("Allow") != "GET, HEAD" {
				t.Fatalf("POST: status=%d, headers=%v", post.Code, post.Header())
			}
		})
	}
	for _, path := range []string{"/api/v2/docs/missing.js", "/api/v2/docs/LICENSE", "/api/v2/docs/README.md"} {
		if rec := do(t, h, http.MethodGet, path, "", nil); rec.Code != http.StatusNotFound {
			t.Errorf("unexpected asset %s: %d", path, rec.Code)
		}
	}
}
