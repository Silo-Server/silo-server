package jellycompat

import (
	"io"
	"net/http"
	"strings"

	"github.com/Silo-Server/silo-server/internal/httpstream"
)

const (
	compatMediaCacheControlDefault     = "private, no-store"
	compatMediaCacheControlNoTransform = "private, no-store, no-transform"
)

// compatAuthVaryHeaders lists the request headers ExtractToken inspects,
// derived from compatImageAuthVary so media and image routes stay in sync.
var compatAuthVaryHeaders = func() []string {
	parts := strings.Split(compatImageAuthVary, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}()

// compatMediaCacheControl ensures every response on an authorized media route
// forbids shared-cache storage and varies on Jellyfin auth headers without
// clobbering existing Vary fields (such as Origin or Accept-Encoding).
//
// Headers are finalized when the status commits so helpers like
// playback.SetHLSManifestHeaders still apply no-transform and relayed upstream
// headers cannot replace or duplicate Cache-Control.
func compatMediaCacheControl(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cw := &compatMediaCacheWriter{ResponseWriter: w}
		next.ServeHTTP(cw, r)
		if !cw.wroteHeader {
			ensureCompatMediaCacheHeaders(w.Header())
		}
	})
}

type compatMediaCacheWriter struct {
	http.ResponseWriter
	wroteHeader bool
}

func (w *compatMediaCacheWriter) WriteHeader(status int) {
	if !w.wroteHeader && status >= http.StatusOK {
		w.wroteHeader = true
		ensureCompatMediaCacheHeaders(w.Header())
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *compatMediaCacheWriter) Write(p []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(p)
}

// ReadFrom preserves the kernel sendfile path after headers have committed
// (http.ServeContent writes the status before copying). Before commitment,
// copy through Write so a source read failure on byte zero does not commit 200.
func (w *compatMediaCacheWriter) ReadFrom(src io.Reader) (int64, error) {
	if !w.wroteHeader {
		return io.Copy(httpstream.WriterOnly(w), src)
	}
	return httpstream.ForwardReadFrom(w.ResponseWriter, w, src, 0, nil)
}

func (w *compatMediaCacheWriter) Flush() {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	_ = http.NewResponseController(w.ResponseWriter).Flush()
}

func (w *compatMediaCacheWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func ensureCompatMediaCacheHeaders(h http.Header) {
	keepPrivate, hasNoTransform := inspectCompatCacheControl(h.Values("Cache-Control"))
	if !keepPrivate {
		if hasNoTransform {
			h.Set("Cache-Control", compatMediaCacheControlNoTransform)
		} else {
			h.Set("Cache-Control", compatMediaCacheControlDefault)
		}
	}
	h.Set("CDN-Cache-Control", "no-store")
	h.Set("Surrogate-Control", "no-store")
	for _, field := range compatAuthVaryHeaders {
		httpstream.AddVary(h, field)
	}
}

// inspectCompatCacheControl reports whether values is already a single
// unqualified private policy that forbids unvalidated reuse (for example
// "private, no-cache" on ETag-validated trickplay sheets) and whether any
// directive requested no-transform.
func inspectCompatCacheControl(values []string) (keepPrivate, hasNoTransform bool) {
	hasPrivate := false
	hasRevalidateOrNoStore := false
	hasShared := false
	hasQuote := false
	for _, line := range values {
		if strings.ContainsRune(line, '"') {
			hasQuote = true
		}
		for directive := range strings.SplitSeq(line, ",") {
			d := strings.TrimSpace(directive)
			if d == "" {
				continue
			}
			name, _, hasParam := strings.Cut(d, "=")
			switch strings.ToLower(strings.TrimSpace(name)) {
			case "private":
				if !hasParam {
					hasPrivate = true
				}
			case "no-store", "no-cache":
				if !hasParam {
					hasRevalidateOrNoStore = true
				}
			case "public", "s-maxage":
				hasShared = true
			case "no-transform":
				if !hasParam {
					hasNoTransform = true
				}
			}
		}
	}
	keepPrivate = len(values) == 1 && !hasQuote && hasPrivate && hasRevalidateOrNoStore && !hasShared
	return keepPrivate, hasNoTransform
}
