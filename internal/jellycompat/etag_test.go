package jellycompat

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
)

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

// A reply too long for an ETag still carries one viewer's watch state, so a
// shared cache must not keep it for another.
func TestLongJSONReplyIsPrivate(t *testing.T) {
	rec := httptest.NewRecorder()
	writeJSONWithETag(rec, httptest.NewRequest(http.MethodGet, "/Items", nil), strings.Repeat("x", maxETagBody))
	if got := rec.Header().Get("Cache-Control"); got != compatJSONCacheControl {
		t.Fatalf("Cache-Control = %q, want %q", got, compatJSONCacheControl)
	}
}
