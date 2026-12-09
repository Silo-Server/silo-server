package jellycompat

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
)

// TestWriteJSONWithETag: a reply up to maxETagBody gets a weak ETag and a
// GET naming it gets a 304; a longer reply goes out whole without a
// validator, and a request method other than GET or HEAD never gets a 304.
func TestWriteJSONWithETag(t *testing.T) {
	small := map[string]string{"Name": "Item"}
	large := map[string]string{"Overview": strings.Repeat("x", maxETagBody)}
	serve := func(method string, v any, ifNoneMatch string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "/Items", nil)
		if ifNoneMatch != "" {
			req.Header.Set("If-None-Match", ifNoneMatch)
		}
		rec := httptest.NewRecorder()
		writeJSONWithETag(rec, req, v)
		return rec
	}

	first := serve(http.MethodGet, small, "")
	etag := first.Header().Get("ETag")
	if first.Code != http.StatusOK || !strings.HasPrefix(etag, `W/"`) || first.Header().Get("Cache-Control") != compatJSONCacheControl {
		t.Fatalf("small reply: status=%d header=%v", first.Code, first.Header())
	}
	if got := serve(http.MethodGet, small, etag); got.Code != http.StatusNotModified || got.Body.Len() != 0 || got.Header().Get("Vary") != "Accept-Encoding" {
		t.Errorf("revalidation: status=%d body=%q header=%v", got.Code, got.Body.String(), got.Header())
	}
	if got := serve(http.MethodPost, small, etag); got.Code != http.StatusOK {
		t.Errorf("POST naming the tag: status=%d, want 200", got.Code)
	}

	// The Infuse variant, whose image tags the middleware rewrites, has a
	// tag of its own.
	infuse := httptest.NewRequest(http.MethodGet, "/Items", nil)
	infuse.Header.Set("User-Agent", "Infuse-Direct/7.1")
	infuse.Header.Set("If-None-Match", etag)
	rec := httptest.NewRecorder()
	writeJSONWithETag(rec, infuse, small)
	infuseTag := rec.Header().Get("ETag")
	if rec.Code != http.StatusOK || infuseTag == etag {
		t.Errorf("Infuse naming the plain tag: status=%d ETag=%q, want 200 with a tag other than %q", rec.Code, infuseTag, etag)
	}
	infuse.Header.Set("If-None-Match", infuseTag)
	rec = httptest.NewRecorder()
	writeJSONWithETag(rec, infuse, small)
	if rec.Code != http.StatusNotModified {
		t.Errorf("Infuse revalidation: status=%d, want 304", rec.Code)
	}
	if got := serve(http.MethodGet, small, infuseTag); got.Code != http.StatusOK {
		t.Errorf("plain client naming the Infuse tag: status=%d, want 200", got.Code)
	}
	// HTML is never rewritten, so Infuse gets its plain tag.
	page := httptest.NewRequest(http.MethodGet, "/web/index.html", nil)
	page.Header.Set("User-Agent", "Infuse-Direct/7.1")
	rec = httptest.NewRecorder()
	writeBytesWithETag(rec, page, "text/html; charset=utf-8", "no-cache", []byte("<html></html>"))
	if got := rec.Header().Get("ETag"); strings.Contains(got, compatImageProxyTagSuffix) {
		t.Errorf("Infuse web page ETag = %q, want no image-proxy suffix", got)
	}

	got := serve(http.MethodGet, large, "*")
	want, _ := json.Marshal(large)
	if got.Code != http.StatusOK || got.Header().Get("ETag") != "" || !bytes.Equal(bytes.TrimSpace(got.Body.Bytes()), want) {
		t.Errorf("large reply: status=%d ETag=%q body length %d, want 200 without ETag and %d bytes", got.Code, got.Header().Get("ETag"), got.Body.Len(), len(want))
	}

	// A reused buffer that a reply outgrows grows no further than maxETagBody.
	body := &etagBody{w: httptest.NewRecorder(), buf: make([]byte, 0, maxETagBody*3/4)}
	if _, err := body.Write(make([]byte, maxETagBody*7/8)); err != nil || body.streaming || cap(body.buf) > maxETagBody {
		t.Errorf("held %d bytes in a buffer of %d (streaming=%v, err=%v), want at most %d", len(body.buf), cap(body.buf), body.streaming, err, maxETagBody)
	}
}

// TestCompatRewriteKeepsStatedLength: the Infuse image-tag rewrite lengthens
// a JSON reply after writeJSONWithETag stated its length, so the length it
// sends must be the rewritten body's. Stored SVG artwork keeps its storage
// ETag, and Jellyfin Web is anonymous, so the compat compressor leaves both
// identity.
func TestCompatRewriteKeepsStatedLength(t *testing.T) {
	r := chi.NewRouter()
	r.Use(compatCompressor())
	r.Use(compatImageProxyTagVariantMiddleware(nil))
	r.Get("/Items/item", func(w http.ResponseWriter, r *http.Request) {
		writeJSONWithETag(w, r, map[string]any{"Id": "item", "ImageTags": map[string]string{"Primary": "tag"}})
	})
	svg := `<svg xmlns="http://www.w3.org/2000/svg">` + strings.Repeat(`<rect width="1" height="1"/>`, 40) + `</svg>`
	r.Get("/Items/item/Images/Logo", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "image/svg+xml")
		w.Header().Set("ETag", `"stored"`)
		_, _ = io.WriteString(w, svg)
	})
	script := strings.Repeat("console.log('bundle');\n", 40)
	r.Get("/web/main.js", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/javascript")
		_, _ = io.WriteString(w, script)
	})
	srv := httptest.NewServer(r)
	defer srv.Close()
	get := func(path, acceptEncoding string) (http.Header, int64, []byte) {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, srv.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("User-Agent", "Infuse-Direct/7.1")
		req.Header.Set("Accept-Encoding", acceptEncoding)
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("%s: reading body: %v", path, err)
		}
		return resp.Header, resp.ContentLength, body
	}

	_, length, body := get("/Items/item", "identity")
	if length != int64(len(body)) || !bytes.Contains(body, []byte(`"tag-p"`)) {
		t.Errorf("rewritten JSON: Content-Length=%d, read %d bytes %q", length, len(body), body)
	}
	header, _, body := get("/Items/item/Images/Logo", "gzip")
	if header.Get("Content-Encoding") != "" || header.Get("ETag") != `"stored"` || string(body) != svg {
		t.Errorf("SVG artwork: Content-Encoding=%q ETag=%q, want identity with the stored tag", header.Get("Content-Encoding"), header.Get("ETag"))
	}
	if header, _, body := get("/web/main.js", "gzip"); header.Get("Content-Encoding") != "" || string(body) != script {
		t.Errorf("Jellyfin Web asset: Content-Encoding=%q, want identity", header.Get("Content-Encoding"))
	}
}
