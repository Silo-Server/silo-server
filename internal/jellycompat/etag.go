package jellycompat

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
)

const (
	compatJSONContentType  = "application/json"
	compatJSONCacheControl = "private, no-cache"
)

type compatCompressorActiveContextKey struct{}

// markCompatCompressorActive notes on the request context that httpstream's
// compression middleware wraps the ResponseWriter for this request, so
// writeBytesWithETag does not emit a duplicate Vary: Accept-Encoding header on
// 200 responses that httpstream already negotiates.
func markCompatCompressorActive(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !skipCompatMediaCompression(r) {
			r = r.WithContext(context.WithValue(r.Context(), compatCompressorActiveContextKey{}, true))
		}
		next.ServeHTTP(w, r)
	})
}

func compatCompressorActive(ctx context.Context) bool {
	active, _ := ctx.Value(compatCompressorActiveContextKey{}).(bool)
	return active
}

// weakETag computes an RFC 9110 weak entity tag from the first 128 bits of the
// representation's SHA-256 digest. Weak tags remain valid across content
// codings (identity, gzip, br, zstd) and satisfy weak If-None-Match checks.
func weakETag(data []byte) string {
	sum := sha256.Sum256(data)
	return `W/"` + hex.EncodeToString(sum[:16]) + `"`
}

// ensureVaryAcceptEncoding appends Accept-Encoding to the Vary header when not
// already listed, preserving existing tokens such as Origin from CORS.
func ensureVaryAcceptEncoding(h http.Header) {
	for _, value := range h.Values("Vary") {
		for token := range strings.SplitSeq(value, ",") {
			if strings.EqualFold(strings.TrimSpace(token), "Accept-Encoding") {
				return
			}
		}
	}
	h.Add("Vary", "Accept-Encoding")
}

// ifNoneMatchMatches reports whether r carries an If-None-Match precondition
// that weakly matches etag (RFC 9110 §13.1.2). Only GET and HEAD requests are
// eligible for 304 Not Modified responses.
func ifNoneMatchMatches(r *http.Request, etag string) bool {
	if r == nil || (r.Method != http.MethodGet && r.Method != http.MethodHead) {
		return false
	}
	values := r.Header.Values("If-None-Match")
	if len(values) == 0 {
		return false
	}
	target := strings.TrimPrefix(strings.TrimSpace(etag), "W/")
	if target == "" {
		return false
	}
	for _, header := range values {
		if matchETagList(header, target) {
			return true
		}
	}
	return false
}

// matchETagList scans a comma-separated If-None-Match field value, respecting
// quoted strings so commas inside entity-tag opaque values do not split tags.
func matchETagList(header, target string) bool {
	s := strings.TrimSpace(header)
	if s == "*" {
		return true
	}
	for s != "" {
		s = strings.TrimLeft(s, " \t,")
		if s == "" {
			break
		}
		if strings.HasPrefix(s, "*") {
			rest := strings.TrimSpace(s[1:])
			if rest == "" || strings.HasPrefix(rest, ",") {
				return true
			}
		}
		// Optional case-sensitive W/ weak indicator (RFC 9110 §8.8.3).
		s = strings.TrimPrefix(s, "W/")
		if !strings.HasPrefix(s, `"`) {
			if idx := strings.IndexByte(s, ','); idx >= 0 {
				s = s[idx+1:]
				continue
			}
			break
		}
		end := strings.IndexByte(s[1:], '"')
		if end < 0 {
			break
		}
		if s[:end+2] == target {
			return true
		}
		s = s[end+2:]
	}
	return false
}

// writeJSONWithETag encodes v as JSON, attaches a weak ETag with private
// revalidation headers, answers 304 Not Modified when If-None-Match matches,
// and otherwise writes 200 OK with an explicit Content-Length. Callers on
// authenticated routes must complete auth and access checks before calling it.
func writeJSONWithETag(w http.ResponseWriter, r *http.Request, v any) {
	data, err := json.Marshal(v)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "InternalError", "Failed to encode response")
		return
	}
	writeBytesWithETag(w, r, compatJSONContentType, compatJSONCacheControl, data)
}

func writeBytesWithETag(w http.ResponseWriter, r *http.Request, contentType, cacheControl string, data []byte) {
	etag := weakETag(data)
	h := w.Header()
	h.Set("ETag", etag)
	h.Set("Cache-Control", cacheControl)
	if ifNoneMatchMatches(r, etag) {
		ensureVaryAcceptEncoding(h)
		w.WriteHeader(http.StatusNotModified)
		return
	}
	if r == nil || !compatCompressorActive(r.Context()) {
		ensureVaryAcceptEncoding(h)
	}
	h.Set("Content-Type", contentType)
	h.Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(http.StatusOK)
	if r == nil || r.Method != http.MethodHead {
		_, _ = w.Write(data)
	}
}
