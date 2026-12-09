package server

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/andybalholm/brotli"
	"github.com/klauspost/compress/zstd"

	"github.com/Silo-Server/silo-server/internal/branding"
)

func TestFrontendHandlerSetsSecurityHeadersOnSPAHTML(t *testing.T) {
	prev := WebDistFS
	WebDistFS = fstest.MapFS{
		"index.html": &fstest.MapFile{Data: []byte("<!doctype html><div id=\"root\"></div>")},
		"assets/app.js": &fstest.MapFile{
			Data: []byte("console.log(1)"),
		},
	}
	t.Cleanup(func() { WebDistFS = prev })

	handler := FrontendHandler()

	for _, path := range []string{"/", "/index.html", "/library/ebooks", "/reset-password/old-form-token"} {
		t.Run(path, func(t *testing.T) {
			rr := httptest.NewRecorder()
			handler.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, path, nil))

			if rr.Code != http.StatusOK {
				t.Fatalf("status = %d", rr.Code)
			}
			if got := rr.Header().Get("Content-Type"); got != "text/html; charset=utf-8" {
				t.Fatalf("content-type = %q", got)
			}
			csp := rr.Header().Get("Content-Security-Policy")
			if csp != frontendContentSecurityPolicy {
				t.Fatalf("csp = %q", csp)
			}
			// A link in the old path form must not hand its token to every
			// asset and API request as a Referer.
			if got := rr.Header().Get("Referrer-Policy"); got != "strict-origin" {
				t.Fatalf("referrer-policy = %q", got)
			}
			// The ebook-reader threat model depends on these directives; fail
			// loudly if they are weakened.
			for _, directive := range []string{
				"script-src 'self' 'wasm-unsafe-eval'",
				"object-src 'none'",
				"base-uri 'self'",
			} {
				if !strings.Contains(csp, directive) {
					t.Fatalf("csp missing %q: %q", directive, csp)
				}
			}
			if strings.Contains(csp, "script-src 'self' 'wasm-unsafe-eval' ") {
				t.Fatalf("script-src must not carry extra sources: %q", csp)
			}
			if got := rr.Header().Get("X-Content-Type-Options"); got != "nosniff" {
				t.Fatalf("x-content-type-options = %q", got)
			}
		})
	}
}

func newFrontendTestHandler(t *testing.T) http.Handler {
	t.Helper()
	prev := WebDistFS
	WebDistFS = fstest.MapFS{
		"index.html":       &fstest.MapFile{Data: []byte("<!doctype html><div id=\"root\"></div>")},
		"assets/app.js":    &fstest.MapFile{Data: []byte("console.log(1)")},
		"assets/app.js.br": &fstest.MapFile{Data: []byte("br-compressed")},
		"assets/app.js.gz": &fstest.MapFile{Data: []byte("gzip-compressed")},
		"assets/plain.js":  &fstest.MapFile{Data: []byte("plain")},
		// WASM gets sidecars too: the JASSUB subtitle renderer is ~2 MB raw.
		"assets/sub.wasm":    &fstest.MapFile{Data: []byte("\x00asm-identity")},
		"assets/sub.wasm.br": &fstest.MapFile{Data: []byte("wasm-br")},
		"assets/sub.wasm.gz": &fstest.MapFile{Data: []byte("wasm-gzip")},
		"sw.js":              &fstest.MapFile{Data: []byte("self.addEventListener('fetch', () => {})")},
	}
	t.Cleanup(func() { WebDistFS = prev })
	return FrontendHandler()
}

func TestFrontendPrecompressedSidecarsAreNotPublicPaths(t *testing.T) {
	handler := newFrontendTestHandler(t)

	for _, path := range []string{
		"/assets/app.js.br",
		"/assets/app.js.gz",
		"/assets/sub.wasm.br",
		"/assets/sub.wasm.gz",
	} {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("%s status = %d, want 404", path, rec.Code)
		}
	}
}

func decodeFrontendBody(t *testing.T, encoding string, raw []byte) []byte {
	t.Helper()
	switch encoding {
	case "":
		return raw
	case "gzip":
		zr, err := gzip.NewReader(bytes.NewReader(raw))
		if err != nil {
			t.Fatalf("gzip reader: %v", err)
		}
		defer func() { _ = zr.Close() }()
		out, err := io.ReadAll(zr)
		if err != nil {
			t.Fatalf("gzip read: %v", err)
		}
		return out
	case "br":
		out, err := io.ReadAll(brotli.NewReader(bytes.NewReader(raw)))
		if err != nil {
			t.Fatalf("brotli read: %v", err)
		}
		return out
	case "zstd":
		zr, err := zstd.NewReader(bytes.NewReader(raw))
		if err != nil {
			t.Fatalf("zstd reader: %v", err)
		}
		defer zr.Close()
		out, err := io.ReadAll(zr)
		if err != nil {
			t.Fatalf("zstd read: %v", err)
		}
		return out
	default:
		t.Fatalf("unexpected Content-Encoding %q", encoding)
		return nil
	}
}

func assertSingleVaryAcceptEncoding(t *testing.T, label string, h http.Header) {
	t.Helper()
	if vary := h.Values("Vary"); len(vary) != 1 || vary[0] != "Accept-Encoding" {
		t.Fatalf("%s: Vary = %v, want single Accept-Encoding", label, vary)
	}
}

func assertCompressedAssetAnd304(t *testing.T, handler http.Handler, path, ae, wantCE string, want []byte) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.Header.Set("Accept-Encoding", ae)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("%s (%s): status = %d, want 200", path, ae, rec.Code)
	}
	if got := rec.Header().Get("Content-Encoding"); got != wantCE {
		t.Fatalf("%s (%s): Content-Encoding = %q, want %q", path, ae, got, wantCE)
	}
	assertSingleVaryAcceptEncoding(t, path+" ("+ae+")", rec.Header())
	if rec.Body.Len() >= len(want) {
		t.Fatalf("%s (%s): compressed len %d not smaller than raw %d", path, ae, rec.Body.Len(), len(want))
	}
	if gotCL := rec.Header().Get("Content-Length"); gotCL != strconv.Itoa(rec.Body.Len()) {
		t.Fatalf("%s (%s): Content-Length = %q, want %d", path, ae, gotCL, rec.Body.Len())
	}
	if got := decodeFrontendBody(t, wantCE, rec.Body.Bytes()); !bytes.Equal(got, want) {
		t.Fatalf("%s (%s): decoded body mismatch", path, ae)
	}
	etag := rec.Header().Get("ETag")
	if !strings.HasPrefix(etag, `W/"`) {
		t.Fatalf("%s: ETag = %q, want weak validator", path, etag)
	}

	revalReq := httptest.NewRequest(http.MethodGet, path, nil)
	revalReq.Header.Set("Accept-Encoding", ae)
	revalReq.Header.Set("If-None-Match", etag)
	revalRec := httptest.NewRecorder()
	handler.ServeHTTP(revalRec, revalReq)
	if revalRec.Code != http.StatusNotModified || revalRec.Body.Len() != 0 {
		t.Fatalf("%s 304: status=%d bodyLen=%d, want 304 empty", path, revalRec.Code, revalRec.Body.Len())
	}
	assertSingleVaryAcceptEncoding(t, path+" 304", revalRec.Header())
}

func assertHeadReportsIdentityLength(t *testing.T, handler http.Handler, path string, wantLen int) {
	t.Helper()
	req := httptest.NewRequest(http.MethodHead, path, nil)
	req.Header.Set("Accept-Encoding", "gzip, deflate, br, zstd")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Body.Len() != 0 {
		t.Fatalf("%s HEAD: status=%d bodyLen=%d, want 200 empty", path, rec.Code, rec.Body.Len())
	}
	if ce := rec.Header().Get("Content-Encoding"); ce != "" {
		t.Fatalf("%s HEAD: Content-Encoding = %q, want empty", path, ce)
	}
	if cl := rec.Header().Get("Content-Length"); cl != strconv.Itoa(wantLen) {
		t.Fatalf("%s HEAD: Content-Length = %q, want %d", path, cl, wantLen)
	}
	assertSingleVaryAcceptEncoding(t, path+" HEAD", rec.Header())
}

func TestFrontendHandlerCompressesStaticAssetsAndRevalidates(t *testing.T) {
	indexHTML := []byte("<!doctype html><html><head><title>Silo</title></head><body>" + strings.Repeat("<div class=\"shell\">content</div>", 32) + "</body></html>")
	workerJS := []byte("export const worker = () => {" + strings.Repeat(" return 42; ", 200) + "};")
	wasmBytes := append([]byte("\x00asm\x01\x00\x00\x00"), bytes.Repeat([]byte("wasm-section-data-"), 80)...)
	// Valid TrueType magic prefix so http.DetectContentType returns font/ttf
	// even on hosts without /etc/mime.types.
	ttfBytes := append([]byte{0x00, 0x01, 0x00, 0x00, 0x00}, bytes.Repeat([]byte("glyph-table-"), 80)...)
	svgBytes := []byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 64 64">` + strings.Repeat(`<circle cx="32" cy="32" r="24"/>`, 20) + `</svg>`)
	manifestBytes := []byte(`{"name":"Silo","short_name":"Silo","display":"standalone","icons":[{"src":"/web-app-icon-192.png","sizes":"192x192","type":"image/png"},{"src":"/web-app-icon-512.png","sizes":"512x512","type":"image/png"}],"theme_color":"#1718c9","background_color":"#1718c9","start_url":"/","scope":"/"}`)

	prev := WebDistFS
	WebDistFS = fstest.MapFS{
		"index.html":                                 &fstest.MapFile{Data: indexHTML},
		"site.webmanifest":                           &fstest.MapFile{Data: manifestBytes},
		"vendor/pdfjs/pdf.worker.min.mjs":            &fstest.MapFile{Data: workerJS},
		"vendor/pdfjs/wasm/openjpeg.wasm":            &fstest.MapFile{Data: wasmBytes},
		"vendor/pdfjs/standard_fonts/Liberation.ttf": &fstest.MapFile{Data: ttfBytes},
		"profile-avatars/avatar-1.svg":               &fstest.MapFile{Data: svgBytes},
	}
	t.Cleanup(func() { WebDistFS = prev })

	handler := FrontendHandler()
	cases := []struct {
		path string
		want []byte
	}{
		{"/", indexHTML},
		{"/site.webmanifest", manifestBytes},
		{"/vendor/pdfjs/pdf.worker.min.mjs", workerJS},
		{"/vendor/pdfjs/wasm/openjpeg.wasm", wasmBytes},
		{"/vendor/pdfjs/standard_fonts/Liberation.ttf", ttfBytes},
		{"/profile-avatars/avatar-1.svg", svgBytes},
	}

	for _, tc := range cases {
		t.Run(tc.path, func(t *testing.T) {
			for _, ae := range []struct {
				header string
				wantCE string
			}{
				{"gzip, deflate, br, zstd", "zstd"},
				{"gzip, deflate, br", "br"},
				{"gzip", "gzip"},
			} {
				assertCompressedAssetAnd304(t, handler, tc.path, ae.header, ae.wantCE, tc.want)
			}
			assertHeadReportsIdentityLength(t, handler, tc.path, len(tc.want))
		})
	}
}

func TestFrontendHandlerRangeAndPrecompressedSidecars(t *testing.T) {
	workerJS := []byte("export const worker = () => {" + strings.Repeat(" return 42; ", 200) + "};")
	plainAssetJS := []byte("export function boot() {" + strings.Repeat(" console.log('ok'); ", 60) + "}")

	prev := WebDistFS
	WebDistFS = fstest.MapFS{
		"index.html":                      &fstest.MapFile{Data: []byte("<!doctype html>")},
		"vendor/pdfjs/pdf.worker.min.mjs": &fstest.MapFile{Data: workerJS},
		"assets/app.js":                   &fstest.MapFile{Data: []byte("console.log('identity')")},
		"assets/app.js.br":                &fstest.MapFile{Data: []byte("precompressed-br-bytes")},
		"assets/plain.js":                 &fstest.MapFile{Data: plainAssetJS},
	}
	t.Cleanup(func() { WebDistFS = prev })

	handler := FrontendHandler()

	t.Run("range_request_stays_identity_206", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/vendor/pdfjs/pdf.worker.min.mjs", nil)
		req.Header.Set("Accept-Encoding", "gzip, br, zstd")
		req.Header.Set("Range", "bytes=0-15")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		if rec.Code != http.StatusPartialContent || rec.Header().Get("Content-Encoding") != "" {
			t.Fatalf("status=%d ce=%q, want 206 identity", rec.Code, rec.Header().Get("Content-Encoding"))
		}
		if !bytes.Equal(rec.Body.Bytes(), workerJS[:16]) {
			t.Fatalf("range body = %q, want %q", rec.Body.Bytes(), workerJS[:16])
		}
	})

	t.Run("precompressed_sidecar_is_not_double_encoded", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/assets/app.js", nil)
		req.Header.Set("Accept-Encoding", "gzip, deflate, br, zstd")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK || rec.Header().Get("Content-Encoding") != "br" {
			t.Fatalf("status=%d ce=%q, want 200 br", rec.Code, rec.Header().Get("Content-Encoding"))
		}
		assertSingleVaryAcceptEncoding(t, "/assets/app.js", rec.Header())
		if rec.Body.String() != "precompressed-br-bytes" {
			t.Fatalf("body = %q, want precompressed sidecar bytes untouched", rec.Body.String())
		}
	})

	t.Run("assets_without_sidecar_compress_dynamically", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/assets/plain.js", nil)
		req.Header.Set("Accept-Encoding", "gzip, br, zstd")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK || rec.Header().Get("Content-Encoding") != "zstd" {
			t.Fatalf("status=%d ce=%q, want 200 zstd", rec.Code, rec.Header().Get("Content-Encoding"))
		}
		assertSingleVaryAcceptEncoding(t, "/assets/plain.js", rec.Header())
		if got := decodeFrontendBody(t, "zstd", rec.Body.Bytes()); !bytes.Equal(got, plainAssetJS) {
			t.Fatal("decoded dynamic asset body mismatch")
		}
	})
}

func TestFrontendHandlerBinaryAssetsAndTemplateCaching(t *testing.T) {
	jpgBytes := append([]byte{0xff, 0xd8, 0xff, 0xe0}, bytes.Repeat([]byte("jpeg-payload-"), 80)...)
	webpBytes := append([]byte("RIFF\x24\x00\x00\x00WEBP"), bytes.Repeat([]byte("webp-payload-"), 80)...)
	woff2Bytes := append([]byte("wOF2"), bytes.Repeat([]byte("font-payload-"), 80)...)

	prev := WebDistFS
	WebDistFS = fstest.MapFS{
		"index.html":                                  &fstest.MapFile{Data: []byte("<!doctype html>")},
		"images/collection-templates/top.jpg":         &fstest.MapFile{Data: jpgBytes},
		"images/collection-templates/thumbs/top.webp": &fstest.MapFile{Data: webpBytes},
		"silo-icon-128.webp":                          &fstest.MapFile{Data: webpBytes},
		"assets/ui.woff2":                             &fstest.MapFile{Data: woff2Bytes},
	}
	t.Cleanup(func() { WebDistFS = prev })

	handler := FrontendHandler()
	for _, tc := range []struct {
		path   string
		wantCC string
		want   []byte
	}{
		{"/images/collection-templates/top.jpg", "public, max-age=86400", jpgBytes},
		{"/images/collection-templates/thumbs/top.webp", "public, max-age=86400", webpBytes},
		{"/silo-icon-128.webp", "no-cache", webpBytes},
		{"/assets/ui.woff2", "public, max-age=31536000, immutable", woff2Bytes},
	} {
		req := httptest.NewRequest(http.MethodGet, tc.path, nil)
		req.Header.Set("Accept-Encoding", "gzip, deflate, br, zstd")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK || rec.Header().Get("Content-Encoding") != "" || rec.Header().Get("Vary") != "" {
			t.Fatalf("%s: status=%d ce=%q vary=%q, want 200 uncompressed without Vary",
				tc.path, rec.Code, rec.Header().Get("Content-Encoding"), rec.Header().Get("Vary"))
		}
		if cc := rec.Header().Get("Cache-Control"); cc != tc.wantCC {
			t.Fatalf("%s: Cache-Control = %q, want %q", tc.path, cc, tc.wantCC)
		}
		if !bytes.Equal(rec.Body.Bytes(), tc.want) {
			t.Fatalf("%s: body mismatch", tc.path)
		}
		if !strings.HasPrefix(tc.path, "/assets/") {
			if etag := rec.Header().Get("ETag"); etag == "" || strings.HasPrefix(etag, "W/") {
				t.Fatalf("%s: ETag = %q, want strong validator", tc.path, etag)
			}
		}
	}
}

func TestFrontendCustomSvgFaviconCompressesWithWeakETag(t *testing.T) {
	svg := []byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 64 64">` + strings.Repeat(`<rect x="4" y="4" width="56" height="56"/>`, 20) + `</svg>`)
	store := &fakeAssetStore{data: map[string][]byte{"branding/favicon/abc.svg": svg}}
	prevFS, prevBranding := WebDistFS, Branding
	WebDistFS = fstest.MapFS{
		"index.html":  &fstest.MapFile{Data: []byte("<title>Silo</title>")},
		"favicon.ico": &fstest.MapFile{Data: []byte("STATIC_ICO")},
	}
	Branding = branding.NewService(fakeSettings{"branding.favicon_ref": "abc.svg"}, store)
	t.Cleanup(func() { WebDistFS, Branding = prevFS, prevBranding })

	handler := FrontendHandler()
	req := httptest.NewRequest(http.MethodGet, "/favicon.ico", nil)
	req.Header.Set("Accept-Encoding", "gzip, br, zstd")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if ce := rec.Header().Get("Content-Encoding"); ce != "zstd" {
		t.Fatalf("Content-Encoding = %q, want zstd", ce)
	}
	if etag := rec.Header().Get("ETag"); etag != `W/"abc.svg"` {
		t.Fatalf("ETag = %q, want W/\"abc.svg\"", etag)
	}
	if got := decodeFrontendBody(t, "zstd", rec.Body.Bytes()); !bytes.Equal(got, svg) {
		t.Fatal("decoded custom svg favicon body mismatch")
	}

	revalReq := httptest.NewRequest(http.MethodGet, "/favicon.ico", nil)
	revalReq.Header.Set("Accept-Encoding", "gzip, br, zstd")
	revalReq.Header.Set("If-None-Match", `W/"abc.svg"`)
	revalRec := httptest.NewRecorder()
	handler.ServeHTTP(revalRec, revalReq)
	if revalRec.Code != http.StatusNotModified {
		t.Fatalf("304 status = %d, want 304", revalRec.Code)
	}
	if vary := revalRec.Header().Values("Vary"); len(vary) != 1 || vary[0] != "Accept-Encoding" {
		t.Fatalf("304 Vary = %v, want single Accept-Encoding", vary)
	}
}
