package server

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"mime"
	"net/http"
	pathpkg "path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/Silo-Server/silo-server/internal/branding"
	"github.com/Silo-Server/silo-server/internal/httpetag"
	"github.com/Silo-Server/silo-server/internal/httpstream"
)

// WebDistFS holds the embedded frontend build output.
// When nil, FrontendHandler returns a placeholder response.
var WebDistFS fs.FS

// Branding supplies white-label customization (server name, favicon, manifest)
// to the SPA shell. When nil, the frontend is served exactly as built.
var Branding *branding.Service

// frontendContentSecurityPolicy is served with every SPA HTML response.
//
// SECURITY: this policy is the primary mitigation for malicious ebook content.
// The in-app reader (foliate-js) renders book chapters in same-origin blob:
// iframes with allow-scripts (required to work around a WebKit bug), and
// blob:/srcdoc documents inherit the embedding document's CSP. With
// script-src 'self', scripts embedded in an EPUB (blob:/inline/data: sources)
// cannot execute, so a hostile book cannot read localStorage tokens or call
// the API. Do not add 'unsafe-inline', 'unsafe-eval', blob:, or data: to
// script-src without revisiting that threat model.
//
// 'self' still lets a book name a script by URL on this origin, and API
// routes return bytes users and libraries supply. Those do not run because
// every API response carries X-Content-Type-Options: nosniff
// (httpstream.NoSniff on the native router), so a browser refuses one as a
// script unless it is typed as one. No API route may answer with a script
// type for bytes a user, a library or a remote host supplied. Plugin routes
// choose their own response types and are trusted as the plugin is.
//
// Allowances beyond 'self' exist for concrete app needs:
//   - script-src 'wasm-unsafe-eval': JASSUB (libass) subtitle rendering and
//     node-unrar-js CBR extraction compile WebAssembly.
//   - style-src blob: and 'unsafe-inline': foliate-js loads EPUB stylesheets
//     via blob: URLs; the app uses inline style attributes.
//   - img-src/media-src http(s): artwork can come from TMDB/TVDB/S3 public
//     URLs, and stream URLs may point at standalone proxy/transcode workers
//     on another origin (proxy public_url, plain http on LANs).
//   - connect-src http(s)/ws(s): realtime session hub WebSockets, browser-side
//     Plex auth (plex.tv), and HLS fetches against standalone worker origins.
//   - font-src blob: data: for reader book fonts, which load from blob: URLs.
//     The UI fonts are self-hosted under /assets/, so no font CDN is listed.
//   - frame-src youtube-nocookie.com: the item-detail trailer modal embeds
//     remote trailers via YouTube's privacy-enhanced iframe host.
const frontendContentSecurityPolicy = "default-src 'self'; " +
	"script-src 'self' 'wasm-unsafe-eval'; " +
	"style-src 'self' 'unsafe-inline' blob:; " +
	"img-src 'self' blob: data: http: https:; " +
	"font-src 'self' blob: data:; " +
	"media-src 'self' blob: http: https:; " +
	"connect-src 'self' ws: wss: http: https:; " +
	"worker-src 'self' blob:; " +
	"frame-src 'self' blob: https://www.youtube-nocookie.com; " +
	"object-src 'none'; " +
	"base-uri 'self'; " +
	"form-action 'self'"

// presetAvatarsDeprecated is when the public /profile-avatars/ files were
// deprecated, 2026-12-22, in the RFC 9745 date form.
const presetAvatarsDeprecated = "@1797897600"

// FrontendHandler returns an http.Handler that serves the embedded SPA.
// It serves static files from WebDistFS and falls back to index.html for
// SPA routing (any path that doesn't match a file).
func FrontendHandler() http.Handler {
	if WebDistFS == nil {
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/plain")
			w.Header().Set("X-Content-Type-Options", "nosniff")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("Frontend not built. Run: cd web && bun run build"))
		})
	}

	// The embedded build output is immutable for the process lifetime, so the
	// unbranded shell can be read once here. A read failure falls back to a
	// per-request error response.
	rawIndex, _ := fs.ReadFile(WebDistFS, "index.html")

	return &frontendHandler{
		fileServer: http.FileServer(http.FS(WebDistFS)),
		rawIndex:   rawIndex,
	}
}

// frontendHandler serves the embedded SPA. It is a struct rather than a
// closure so its caches are scoped to one handler instance and reset when a
// new handler is constructed over a different WebDistFS (as tests do).
type frontendHandler struct {
	fileServer http.Handler
	rawIndex   []byte // unbranded index.html, read once at construction

	// staticFiles caches what serving each bundled file needs. The embedded
	// FS never changes, so a path's entry is built at most once.
	staticFiles sync.Map // path string -> *staticFile
	staticLoads singleflight.Group

	// shell and manifest cache the branded index.html and site.webmanifest
	// for the last-seen branding snapshot.
	shell    renderCache
	manifest renderCache
}

// renderedDoc is a document rendered from one branding snapshot, with its
// validator. Each content coding of it is compressed once, on first use, so
// steady-state requests (mostly the 304 revalidations that no-cache makes the
// common case) skip re-rendering, re-hashing and re-compressing it.
type renderedDoc struct {
	brandingKey string
	body        *httpstream.ImmutableBody
	etag        string
}

// renderCache holds the document rendered for the last-seen branding key.
type renderCache struct {
	// mu serializes misses, so requests that miss together share one
	// rendering and therefore one compression per coding.
	mu  sync.Mutex
	doc atomic.Pointer[renderedDoc]
}

// get returns the cached document when it was rendered for brandingKey, and
// otherwise renders, caches and returns a new one.
func (c *renderCache) get(brandingKey string, render func() []byte) *renderedDoc {
	if doc := c.cached(brandingKey); doc != nil {
		return doc
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	// Another request may have rendered it while this one waited.
	if doc := c.cached(brandingKey); doc != nil {
		return doc
	}
	body := render()
	doc := &renderedDoc{
		brandingKey: brandingKey,
		body:        httpstream.NewImmutableBody(body),
		// Weak: the same tag names every content coding of the document.
		etag: httpetag.WeakContentTag(body).String(),
	}
	c.doc.Store(doc)
	return doc
}

// cached returns the cached document when it was rendered for brandingKey.
func (c *renderCache) cached(brandingKey string) *renderedDoc {
	if doc := c.doc.Load(); doc != nil && doc.brandingKey == brandingKey {
		return doc
	}
	return nil
}

// staticFile is what serving one bundled file needs.
type staticFile struct {
	// contentType is set on every negotiated response, so an encoded body
	// carries the file's type rather than one sniffed from compressed bytes.
	contentType string
	// codings lists the content codings that have a sidecar, in offer order,
	// and sizes the byte length of each one's sidecar.
	codings []string
	sizes   []int64
	// etag is the validator of a file that keeps its URL across builds, and
	// "" for an /assets/ file, which is immutable. It is weak when the file
	// has sidecars, because it then names every content coding of the file.
	etag string
}

// precompressedCodings are the sidecars precompressStaticAssets in
// web/vite.config.ts writes, in the order they are offered: brotli is
// smaller, and every client decodes gzip.
var precompressedCodings = [...]struct{ name, suffix string }{
	{name: "br", suffix: ".br"},
	{name: "gzip", suffix: ".gz"},
}

// renderedCodings are the codings offered for a rendered document. Each is
// compressed once per rendering, so every coding the compressor has is offered.
var renderedCodings = httpstream.Codings()

func (h *frontendHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	path := r.URL.Path
	if path == "/" && r.Method == http.MethodHead {
		if report := r.Header.Get("X-Silo-Asset-Failure"); report != "" {
			h.logAssetFailure(report)
		}
	}
	if isPrecompressedSidecarPath(path) {
		// Sidecars are implementation details selected through content
		// negotiation. Serving them directly exposes the compressed bytes without
		// Content-Encoding and creates a second public URL for the same file.
		http.NotFound(w, r)
		return
	}
	if r.Method == http.MethodHead && r.Header.Get("Range") != "" {
		// RFC 9110 14.2 defines Range for GET only, so a HEAD describes the
		// whole response a GET would get.
		r = r.Clone(r.Context())
		r.Header.Del("Range")
	}

	// Dynamic branding endpoints must be handled before the static file
	// server, which would otherwise serve the bundled defaults shadowing
	// them. Both fall through to the static asset when no override applies.
	if Branding != nil {
		switch path {
		case "/site.webmanifest":
			h.serveDynamicManifest(w, r)
			return
		case "/favicon.ico":
			if serveCustomFavicon(w, r) {
				return
			}
		}
	}

	// Try to serve the file directly. index.html is excluded so the SPA
	// HTML always goes through the fallback below and carries the CSP.
	if path != "/" && path != "/index.html" && !strings.HasSuffix(path, "/") {
		if f, err := WebDistFS.Open(strings.TrimPrefix(path, "/")); err == nil {
			_ = f.Close()
			h.serveStaticFile(w, r, path)
			return
		}
	}

	// A missing /assets/ file is a content-hashed chunk from another build,
	// not an app route: answering with the shell makes dynamic imports fail
	// on a text/html module. A 404 surfaces the real condition so the client
	// preload-error handler can reload onto the current build.
	if strings.HasPrefix(path, "/assets/") {
		http.NotFound(w, r)
		return
	}

	// SPA fallback: serve the (branded) index.html shell.
	shell, ok := h.brandedShell(r)
	if !ok {
		http.Error(w, "index.html not found", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Security-Policy", frontendContentSecurityPolicy)
	// Requests the page makes send only its origin as Referer, never its
	// path: a password reset or invitation link issued before tokens moved
	// to the fragment carries its token there.
	w.Header().Set("Referrer-Policy", "strict-origin")
	// The HTML shell keeps a stable URL across builds, so it must never be
	// served stale: every deploy changes which content-hashed /assets/*
	// bundles it references. no-cache lets browsers and CDNs store it but
	// forces revalidation on each load; the ETag turns an unchanged shell
	// into a cheap 304.
	w.Header().Set("Cache-Control", "no-cache")
	serveRendered(w, r, shell)
}

// serveStaticFile serves the bundled file at path, from its .br or .gz
// sidecar when the client accepts one.
func (h *frontendHandler) serveStaticFile(w http.ResponseWriter, r *http.Request, path string) {
	if strings.HasPrefix(path, "/assets/") {
		// Vite content-hashes /assets/ filenames, so those URLs are
		// immutable: a new build produces new URLs, which is what lets
		// browsers cache them for a year yet pick up deploys.
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	} else {
		// Every other bundled file (service worker, icons, vendor bundles)
		// keeps its URL across builds, so it must be revalidated. The
		// embedded FS carries no modtimes, meaning http.FileServer emits no
		// validator of its own: without the ETag, no-cache would force a full
		// re-download on every use instead of a 304.
		w.Header().Set("Cache-Control", "no-cache")
	}
	if strings.HasPrefix(path, "/profile-avatars/") {
		// Retired in favor of the signed links the API hands out
		// (internal/apiv2/preset_avatars.go). Released apps still request it.
		w.Header().Set("Deprecation", presetAvatarsDeprecated)
		w.Header().Set("Link", `<https://siloserver.org/docs/api/>; rel="deprecation"`)
	}
	file := h.staticFile(path)
	if file == nil { // a directory
		h.fileServer.ServeHTTP(w, r)
		return
	}
	if file.etag != "" {
		w.Header().Set("ETag", file.etag)
	}
	if len(file.codings) == 0 {
		h.fileServer.ServeHTTP(w, r)
		return
	}

	httpstream.AddVary(w.Header(), "Accept-Encoding")
	w.Header().Set("Content-Type", file.contentType)
	coding := negotiateCoding(r, file.codings)
	if coding == "" {
		h.fileServer.ServeHTTP(w, r)
		return
	}
	w.Header().Set("Content-Encoding", coding)
	sidecar := r.Clone(r.Context())
	sidecar.URL.Path = path + sidecarSuffix(coding)
	// A range selects bytes of the file, not of an encoding of it.
	sidecar.Header.Del("Range")
	h.fileServer.ServeHTTP(encodedLengthWriter{w, file.sizes[slices.Index(file.codings, coding)]}, sidecar)
}

// encodedLengthWriter sets Content-Length on a 200 response, which
// http.ServeContent leaves out once Content-Encoding is set. Without it a GET
// gets a length only when net/http buffers the whole body, and a HEAD never.
type encodedLengthWriter struct {
	http.ResponseWriter
	length int64
}

func (w encodedLengthWriter) WriteHeader(code int) {
	if code == http.StatusOK {
		w.Header().Set("Content-Length", strconv.FormatInt(w.length, 10))
	}
	w.ResponseWriter.WriteHeader(code)
}

// staticFile returns what serving the bundled file at path needs, building it
// on first use, or nil when path names a directory.
func (h *frontendHandler) staticFile(path string) *staticFile {
	v, ok := h.staticFiles.Load(path)
	if !ok {
		// Reading and hashing the decoder source archive is expensive. Share
		// that work across concurrent misses without delaying other paths.
		v, _, _ = h.staticLoads.Do(path, func() (any, error) {
			if cached, ok := h.staticFiles.Load(path); ok {
				return cached, nil
			}
			return h.loadStaticFile(path), nil
		})
	}
	file, _ := v.(*staticFile)
	return file
}

func (h *frontendHandler) loadStaticFile(path string) *staticFile {
	name := strings.TrimPrefix(path, "/")
	data, err := fs.ReadFile(WebDistFS, name)
	if err != nil {
		return nil
	}
	file := &staticFile{contentType: mime.TypeByExtension(pathpkg.Ext(name))}
	if file.contentType == "" {
		// As http.ServeContent types a file it has no extension type for.
		file.contentType = http.DetectContentType(data)
	}
	for _, c := range precompressedCodings {
		if info, err := fs.Stat(WebDistFS, name+c.suffix); err == nil && info.Mode().IsRegular() {
			file.codings = append(file.codings, c.name)
			file.sizes = append(file.sizes, info.Size())
		}
	}
	switch {
	case strings.HasPrefix(path, "/assets/"): // immutable, so no validator
	case len(file.codings) > 0:
		file.etag = httpetag.WeakContentTag(data).String()
	default:
		file.etag = contentETag(data)
	}
	h.staticFiles.Store(path, file)
	return file
}

// serveRendered serves doc in the content coding the request prefers, or as
// identity when an encoding would be no smaller.
func serveRendered(w http.ResponseWriter, r *http.Request, doc *renderedDoc) {
	httpstream.AddVary(w.Header(), "Accept-Encoding")
	w.Header().Set("ETag", doc.etag)
	body, _ := doc.body.Encoded("") // identity: the raw body, never an error
	if coding := negotiateCoding(r, renderedCodings); coding != "" {
		if encoded, err := doc.body.Encoded(coding); err == nil && len(encoded) < len(body) {
			w.Header().Set("Content-Encoding", coding)
			w = encodedLengthWriter{w, int64(len(encoded))}
			body = encoded
			if r.Header.Get("Range") != "" {
				// A range selects bytes of the document, not of an encoding of it.
				r = r.Clone(r.Context())
				r.Header.Del("Range")
			}
		}
	}
	http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(body))
}

// negotiateCoding returns the content coding among offered to send r, or ""
// for identity. A Range request gets identity whenever it accepts identity,
// so the range applies to the bytes it names. A request that accepts none of
// offered gets identity even when it refuses identity, which RFC 9110 12.5.3
// allows and the API compressor does too.
func negotiateCoding(r *http.Request, offered []string) string {
	coding, identityOK := httpstream.NegotiateCoding(r.Header.Values("Accept-Encoding"), offered)
	if identityOK && r.Header.Get("Range") != "" {
		return ""
	}
	return coding
}

// isPrecompressedSidecarPath matches the sidecars the Vite build writes next
// to bundled files (precompressStaticAssets in web/vite.config.ts).
func isPrecompressedSidecarPath(path string) bool {
	for _, c := range precompressedCodings {
		if strings.HasSuffix(path, c.suffix) {
			return true
		}
	}
	return false
}

// sidecarSuffix returns the file suffix of the sidecar for coding.
func sidecarSuffix(coding string) string {
	for _, c := range precompressedCodings {
		if c.name == coding {
			return c.suffix
		}
	}
	return ""
}

// brandedShell returns the branding-rendered index.html, reusing the cached
// rendering while the branding snapshot is unchanged.
func (h *frontendHandler) brandedShell(r *http.Request) (*renderedDoc, bool) {
	if h.rawIndex == nil {
		return nil, false
	}
	if Branding == nil {
		return h.shell.get("", func() []byte { return h.rawIndex }), true
	}
	snap := Branding.Load(r.Context())
	return h.shell.get(snap.RenderKey(), func() []byte {
		return branding.RenderIndexHTML(h.rawIndex, snap)
	}), true
}

// contentETag derives a strong validator from a bundled file's bytes so a
// no-cache file can answer conditional requests with a 304 instead of
// re-sending the body. Truncated SHA-256 is ample for cache validation (not a
// security token).
func contentETag(b []byte) string {
	sum := sha256.Sum256(b)
	return `"` + hex.EncodeToString(sum[:16]) + `"`
}

// serveDynamicManifest writes the branding-aware web app manifest.
func (h *frontendHandler) serveDynamicManifest(w http.ResponseWriter, r *http.Request) {
	snap := Branding.Load(r.Context())
	manifest := h.manifest.get(snap.RenderKey(), func() []byte {
		return branding.RenderManifest(snap)
	})
	w.Header().Set("Content-Type", "application/manifest+json")
	// Stable path whose content follows the branding, so it revalidates like
	// the shell: a max-age would keep a renamed server's old name and
	// theme_color in browsers until it expired. The content ETag makes an
	// unchanged manifest a 304.
	w.Header().Set("Cache-Control", "no-cache")
	serveRendered(w, r, manifest)
}

// serveCustomFavicon serves the admin-uploaded favicon at /favicon.ico when one
// is configured, so direct requests (browsers, crawlers) get the branded icon.
// Returns false when there is no custom favicon, letting the caller fall through
// to the bundled static file.
func serveCustomFavicon(w http.ResponseWriter, r *http.Request) bool {
	data, contentType, ref, err := Branding.GetAsset(r.Context(), branding.KindFavicon)
	if err != nil {
		return false
	}
	// X-Content-Type-Options is already set on the response by the caller. The
	// favicon may be an admin-uploaded SVG; harden it against script execution
	// on direct navigation (stored-XSS defense), matching the API asset route.
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Security-Policy", branding.AssetContentSecurityPolicy)
	w.Header().Set("ETag", `"`+ref+`"`)
	// Stable path (no content hash in the URL), so revalidate on every use: a
	// max-age would keep serving a replaced favicon until it expired. The ETag
	// lets browsers skip the body when unchanged. ServeContent handles
	// If-None-Match with RFC 9110 semantics (weak comparison, ETag lists)
	// rather than a naive string compare.
	w.Header().Set("Cache-Control", "no-cache")
	http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(data))
	return true
}
