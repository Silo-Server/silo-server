package server

import (
	"bytes"
	"compress/gzip"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"testing/synctest"

	"github.com/andybalholm/brotli"
	"github.com/klauspost/compress/zstd"
	"golang.org/x/time/rate"

	"github.com/Silo-Server/silo-server/internal/branding"
	"github.com/Silo-Server/silo-server/internal/httpstream"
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
			if got := rr.Header().Get("Document-Isolation-Policy"); got != "isolate-and-credentialless" {
				t.Fatalf("document isolation policy = %q", got)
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

	asset := httptest.NewRecorder()
	handler.ServeHTTP(asset, httptest.NewRequest(http.MethodGet, "/assets/app.js", nil))
	if got := asset.Header().Get("Document-Isolation-Policy"); got != "" {
		t.Fatalf("static file inherited the shell's document isolation policy: %q", got)
	}
}

// newNegotiatingFrontend serves files with real .br and .gz sidecars, the
// way the Vite build writes them, and a branded shell and manifest. It
// returns the handler and the FS paths of every sidecar.
func newNegotiatingFrontend(t *testing.T) (http.Handler, []string) {
	t.Helper()
	text := func(line string) []byte { return []byte(strings.Repeat(line, 40)) }
	files := fstest.MapFS{
		"index.html": &fstest.MapFile{Data: []byte("<!doctype html><head><title>Silo</title>" +
			strings.Repeat(`<link rel="modulepreload" href="/assets/chunk.js" />`, 20) + "</head>")},
	}
	var sidecars []string
	add := func(name string, data []byte, codings ...string) {
		files[name] = &fstest.MapFile{Data: data}
		for _, coding := range codings {
			encoded, err := httpstream.EncodeBody(coding, data)
			if err != nil {
				t.Fatal(err)
			}
			sidecar := name + sidecarSuffix(coding)
			files[sidecar] = &fstest.MapFile{Data: encoded}
			sidecars = append(sidecars, sidecar)
		}
	}
	add("assets/app-Abc123.js", text("export const app = 1;\n"), "br", "gzip")
	add("sw.js", text("self.addEventListener('fetch', () => {});\n"), "br", "gzip")
	add("vendor/pdfjs/pdf.worker.min.mjs", text("export const worker = 1;\n"), "gzip")
	// No extension type: the encoded response must keep the identity's type.
	add("favicon.ico", append([]byte("\x00\x00\x01\x00"), text("icon")...), "br", "gzip")

	prevFS, prevBranding := WebDistFS, Branding
	WebDistFS = files
	Branding = branding.NewService(fakeSettings{branding.KeyServerName: "Acme Media"}, nil)
	t.Cleanup(func() { WebDistFS, Branding = prevFS, prevBranding })
	return FrontendHandler(), sidecars
}

// decodeContent undoes the response's Content-Encoding.
func decodeContent(t *testing.T, coding string, body []byte) []byte {
	t.Helper()
	var r io.Reader
	switch coding {
	case "":
		return body
	case "br":
		r = brotli.NewReader(bytes.NewReader(body))
	case "gzip":
		gz, err := gzip.NewReader(bytes.NewReader(body))
		if err != nil {
			t.Fatalf("gzip: %v", err)
		}
		r = gz
	case "zstd":
		zr, err := zstd.NewReader(bytes.NewReader(body))
		if err != nil {
			t.Fatalf("zstd: %v", err)
		}
		defer zr.Close()
		r = zr
	default:
		t.Fatalf("unexpected Content-Encoding %q", coding)
	}
	decoded, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("decode %s: %v", coding, err)
	}
	return decoded
}

func varyAcceptEncodingCount(h http.Header) int {
	n := 0
	for _, line := range h.Values("Vary") {
		for token := range strings.SplitSeq(line, ",") {
			if strings.EqualFold(strings.TrimSpace(token), "Accept-Encoding") {
				n++
			}
		}
	}
	return n
}

type serveFunc func(method, path string, header map[string]string) *httptest.ResponseRecorder

type negotiationCase struct {
	path string
	// static names the FS file for a bundled file; the server may pick only
	// a coding whose sidecar exists. Rendered documents have none.
	static string
	// revalidated resources keep their URL and carry a weak ETag.
	revalidated bool
}

const browserAcceptEncoding = "gzip, deflate, br, zstd"

// TestFrontendNegotiatesContentCoding guards serving bundled files from their
// build-time sidecars, and the shell and manifest from encodings computed once
// per branding: whichever coding the server picks must decode to the identity
// body, and the response must say it varies, validate, and answer HEAD, 304
// and Range requests as RFC 9110 requires. No assertion names the coding the
// server prefers.
func TestFrontendNegotiatesContentCoding(t *testing.T) {
	handler, sidecars := newNegotiatingFrontend(t)
	serve := func(method, path string, header map[string]string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, nil)
		for k, v := range header {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	for _, tc := range []negotiationCase{
		{path: "/assets/app-Abc123.js", static: "assets/app-Abc123.js"},
		{path: "/sw.js", static: "sw.js", revalidated: true},
		{path: "/vendor/pdfjs/pdf.worker.min.mjs", static: "vendor/pdfjs/pdf.worker.min.mjs", revalidated: true},
		{path: "/favicon.ico", static: "favicon.ico", revalidated: true},
		{path: "/", revalidated: true},
		{path: "/site.webmanifest", revalidated: true},
	} {
		t.Run(tc.path, func(t *testing.T) {
			identity := serve(http.MethodGet, tc.path, nil)
			if identity.Code != http.StatusOK || identity.Header().Get("Content-Encoding") != "" {
				t.Fatalf("no Accept-Encoding: status %d, Content-Encoding %q",
					identity.Code, identity.Header().Get("Content-Encoding"))
			}
			original := identity.Body.Bytes()
			if tc.static != "" && !bytes.Equal(original, WebDistFS.(fstest.MapFS)[tc.static].Data) {
				t.Fatal("identity body differs from the bundled file")
			}
			for _, accept := range []string{"identity", "gzip", "br", "zstd", "*", "br;q=0, gzip", browserAcceptEncoding} {
				checkNegotiated(t, serve, tc, accept, identity)
			}

			if tc.revalidated {
				get := serve(http.MethodGet, tc.path, map[string]string{"Accept-Encoding": browserAcceptEncoding})
				notModified := serve(http.MethodGet, tc.path, map[string]string{
					"Accept-Encoding": browserAcceptEncoding,
					"If-None-Match":   get.Header().Get("ETag"),
				})
				if notModified.Code != http.StatusNotModified {
					t.Fatalf("If-None-Match: status %d, want 304", notModified.Code)
				}
				if n := varyAcceptEncodingCount(notModified.Header()); n != 1 {
					t.Fatalf("304: Vary names Accept-Encoding %d times", n)
				}
			}

			ranged := serve(http.MethodGet, tc.path, map[string]string{
				"Accept-Encoding": browserAcceptEncoding,
				"Range":           "bytes=0-3",
			})
			if ranged.Code != http.StatusPartialContent || ranged.Header().Get("Content-Encoding") != "" ||
				!bytes.Equal(ranged.Body.Bytes(), original[:4]) {
				t.Fatalf("Range: status %d, Content-Encoding %q, body %q; want 206 identity %q",
					ranged.Code, ranged.Header().Get("Content-Encoding"), ranged.Body.Bytes(), original[:4])
			}
			if n := varyAcceptEncodingCount(ranged.Header()); n != 1 {
				t.Fatalf("Range: Vary names Accept-Encoding %d times", n)
			}
		})
	}

	for _, sidecar := range sidecars {
		if rec := serve(http.MethodGet, "/"+sidecar, nil); rec.Code != http.StatusNotFound {
			t.Fatalf("/%s: status %d, want 404", sidecar, rec.Code)
		}
	}
}

// checkNegotiated checks the GET and HEAD responses for one Accept-Encoding
// against identity, the response to a request without one.
func checkNegotiated(t *testing.T, serve serveFunc, tc negotiationCase, accept string, identity *httptest.ResponseRecorder) {
	t.Helper()
	header := map[string]string{"Accept-Encoding": accept}
	get := serve(http.MethodGet, tc.path, header)
	coding := get.Header().Get("Content-Encoding")
	if get.Code != http.StatusOK {
		t.Fatalf("%q: status %d", accept, get.Code)
	}
	if !bytes.Equal(decodeContent(t, coding, get.Body.Bytes()), identity.Body.Bytes()) {
		t.Fatalf("%q: %q body does not decode to the identity body", accept, coding)
	}
	if coding != "" && tc.static != "" {
		if _, ok := WebDistFS.(fstest.MapFS)[tc.static+sidecarSuffix(coding)]; !ok {
			t.Fatalf("%q: served %q, which has no sidecar", accept, coding)
		}
	}
	if accept == browserAcceptEncoding && coding == "" {
		t.Fatalf("%q: served identity", accept)
	}
	if got, want := get.Header().Get("Content-Type"), identity.Header().Get("Content-Type"); got != want {
		t.Fatalf("%q: Content-Type %q, identity has %q", accept, got, want)
	}
	// HEAD writes no body, so the size a GET sends must be set explicitly.
	if got, want := get.Header().Get("Content-Length"), strconv.Itoa(get.Body.Len()); got != want {
		t.Fatalf("%q: Content-Length %q, body has %s bytes", accept, got, want)
	}
	if n := varyAcceptEncodingCount(get.Header()); n != 1 {
		t.Fatalf("%q: Vary names Accept-Encoding %d times: %q", accept, n, get.Header().Values("Vary"))
	}
	etag := get.Header().Get("ETag")
	if tc.revalidated && !strings.HasPrefix(etag, `W/"`) {
		t.Fatalf("%q: ETag %q is not weak, yet names every coding", accept, etag)
	}
	if etag != identity.Header().Get("ETag") {
		t.Fatalf("%q: ETag %q differs from identity's %q", accept, etag, identity.Header().Get("ETag"))
	}

	for _, ranged := range []bool{false, true} {
		headHeader := map[string]string{"Accept-Encoding": accept}
		if ranged {
			// RFC 9110 14.2 defines Range for GET only, so HEAD ignores it.
			headHeader["Range"] = "bytes=0-3"
		}
		head := serve(http.MethodHead, tc.path, headHeader)
		for _, field := range []string{"Content-Encoding", "Content-Length", "Content-Range", "Content-Type", "ETag", "Vary"} {
			if got, want := head.Header().Get(field), get.Header().Get(field); got != want {
				t.Fatalf("%q, Range %t: HEAD %s %q, GET has %q", accept, ranged, field, got, want)
			}
		}
		if head.Code != http.StatusOK || head.Body.Len() != 0 {
			t.Fatalf("%q, Range %t: HEAD status %d with %d body bytes", accept, ranged, head.Code, head.Body.Len())
		}
	}
}

type gatedFrontendFS struct {
	fstest.MapFS
	reads   atomic.Int32
	release chan struct{}
}

func (f *gatedFrontendFS) ReadFile(name string) ([]byte, error) {
	f.reads.Add(1)
	<-f.release
	return f.MapFS.ReadFile(name)
}

func TestFrontendSharesStaticFileMetadata(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const name = "licenses/player-source.zip"
		data := []byte("synthetic source archive")
		files := &gatedFrontendFS{
			MapFS:   fstest.MapFS{name: {Data: data}},
			release: make(chan struct{}),
		}
		prev := WebDistFS
		WebDistFS = files
		defer func() { WebDistFS = prev }()
		h := &frontendHandler{}
		results := make(chan *staticFile, 2)
		for range 2 {
			go func() { results <- h.staticFile("/" + name) }()
		}
		// Hold the first read until both callers are waiting for metadata.
		synctest.Wait()
		close(files.release)
		first, second := <-results, <-results
		if got := files.reads.Load(); got != 1 {
			t.Fatalf("read the same embedded file %d times, want 1", got)
		}
		if first == nil || first != second || first.etag != contentETag(data) {
			t.Fatal("expected a shared validator for the source archive")
		}
	})
}

func TestFrontendAssetFailureLog(t *testing.T) {
	previousLimit := assetFailureLimit
	assetFailureLimit = rate.NewLimiter(previousLimit.Limit(), previousLimit.Burst())
	t.Cleanup(func() { assetFailureLimit = previousLimit })

	prev := WebDistFS
	WebDistFS = fstest.MapFS{
		"assets/index-abcdefgh.js":         {Data: []byte("another index module")},
		"index.html":                       {Data: []byte(`<script type="module" src="/assets/index-12345678.js"></script>`)},
		"assets/index-12345678.js":         {Data: []byte("entry")},
		"assets/SeriesContent-Abcd1234.js": {Data: []byte("module")},
	}
	t.Cleanup(func() { WebDistFS = prev })
	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	handler := FrontendHandler()
	for _, report := range []string{
		"resource item index-12345678.js SeriesContent-Abcd1234.js 0",
		"resource library index-abcdefgh.js LibraryPage-1234abcd.js 404",
		"resource item index-12345678.js SeriesContent-Abcd1234.js?code=PRIVATE 200",
		"resource /item/PRIVATE index-12345678.js SeriesContent-Abcd1234.js 0",
		"resource item index-12345678.js ../PRIVATE.js 0",
	} {
		req := httptest.NewRequest(http.MethodHead, "/", nil)
		req.Header.Set("X-Silo-Asset-Failure", report)
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("diagnostics changed the shell response to %d", rr.Code)
		}
	}
	if strings.Contains(logs.String(), "PRIVATE") || bytes.Count(logs.Bytes(), []byte("\n")) != 2 {
		t.Fatalf("expected only two valid reports, got %s", logs.String())
	}
	for _, want := range []string{`"asset":"SeriesContent-Abcd1234.js"`, `"asset_state":"present"`, `"asset_state":"missing"`, `"entry_current":true`, `"entry_current":false`} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("missing %s in %s", want, logs.String())
		}
	}
}
