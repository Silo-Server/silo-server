package apiv2

import (
	"bytes"
	"net/http"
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
				t.Fatalf("ETag = %q, want weak tag", etag)
			}
			head := do(t, h, http.MethodHead, tc.path, "", nil)
			if head.Code != http.StatusOK || head.Body.Len() != 0 || head.Header().Get("Content-Length") != get.Header().Get("Content-Length") || head.Header().Get("ETag") != etag {
				t.Fatalf("HEAD: status=%d, bytes=%d, headers=%v", head.Code, head.Body.Len(), head.Header())
			}

			// Conditional revalidation returns 304 on both GET and HEAD.
			for _, method := range []string{http.MethodGet, http.MethodHead} {
				cached := do(t, h, method, tc.path, "", map[string]string{"If-None-Match": etag, "Accept-Encoding": "br"})
				if cached.Code != http.StatusNotModified || cached.Body.Len() != 0 || cached.Header().Get("ETag") != etag || cached.Header().Get("Cache-Control") != docsCachePolicy {
					t.Fatalf("%s 304: status=%d bytes=%d hdr=%v", method, cached.Code, cached.Body.Len(), cached.Header())
				}
				if vary := cached.Header().Values("Vary"); len(vary) != 1 || vary[0] != "Accept-Encoding" {
					t.Fatalf("%s 304 Vary = %v", method, vary)
				}
			}
			// Stale If-Match is 412 with ETag; malformed If-None-Match is 400 without ETag.
			stale := do(t, h, http.MethodGet, tc.path, "", map[string]string{"If-Match": etag})
			requireProblem(t, stale, TypePreconditionFailed)
			if stale.Header().Get("ETag") != etag {
				t.Fatalf("412 ETag = %q, want %q", stale.Header().Get("ETag"), etag)
			}
			bad := do(t, h, http.MethodGet, tc.path, "", map[string]string{"If-None-Match": "broken"})
			requireProblem(t, bad, TypeMalformedRequest)
			if bad.Header().Get("ETag") != "" {
				t.Fatalf("400 unexpectedly carried ETag %q", bad.Header().Get("ETag"))
			}

			// Precompressed GET and HEAD negotiate br, zstd, and gzip with exact
			// encoded Content-Length and single Vary: Accept-Encoding.
			for _, ae := range []string{"br", "zstd", "gzip"} {
				comp := do(t, h, http.MethodGet, tc.path, "", map[string]string{"Accept-Encoding": ae})
				if comp.Code != http.StatusOK || comp.Header().Get("Content-Encoding") != ae || comp.Header().Get("ETag") != etag {
					t.Fatalf("GET (%s): status=%d enc=%q etag=%q", ae, comp.Code, comp.Header().Get("Content-Encoding"), comp.Header().Get("ETag"))
				}
				if vary := comp.Header().Values("Vary"); len(vary) != 1 || vary[0] != "Accept-Encoding" {
					t.Fatalf("GET (%s) Vary = %v", ae, vary)
				}
				if cl := comp.Header().Get("Content-Length"); cl != strconv.Itoa(comp.Body.Len()) {
					t.Fatalf("GET (%s) Content-Length = %q, body=%d", ae, cl, comp.Body.Len())
				}
				if decoded := decodeStaticBody(t, ae, comp.Body.Bytes()); !bytes.Equal(decoded, tc.raw) {
					t.Fatalf("GET (%s) decoded body differs from embedded asset", ae)
				}
				headComp := do(t, h, http.MethodHead, tc.path, "", map[string]string{"Accept-Encoding": ae})
				if headComp.Code != http.StatusOK || headComp.Body.Len() != 0 || headComp.Header().Get("Content-Encoding") != ae || headComp.Header().Get("Content-Length") != comp.Header().Get("Content-Length") {
					t.Fatalf("HEAD (%s): status=%d bytes=%d hdr=%v", ae, headComp.Code, headComp.Body.Len(), headComp.Header())
				}
			}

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
