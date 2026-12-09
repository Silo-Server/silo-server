package abs

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"net/http"
	"reflect"
	"strconv"
	"strings"
)

// weakETag returns a 128-bit SHA-256 weak entity-tag (RFC 9110 §8.8.3) for body.
func weakETag(body []byte) string {
	sum := sha256.Sum256(body)
	return `W/"` + hex.EncodeToString(sum[:16]) + `"`
}

// writeJSONCached marshals v as compact JSON, tags the response with a weak
// SHA-256 ETag and Cache-Control: private, no-cache, and answers 304 Not
// Modified when If-None-Match matches on GET or HEAD. Call only after
// authentication and access checks have succeeded.
func writeJSONCached(w http.ResponseWriter, r *http.Request, v any) {
	body, err := json.Marshal(v)
	if err != nil {
		slog.ErrorContext(r.Context(), "abs marshal cached json failed", "component", "audiobooks", "path", r.URL.Path, "err", err)
		writeABSStatus(w, http.StatusInternalServerError)
		return
	}

	etag := weakETag(body)
	h := w.Header()
	h.Set("ETag", etag)
	h.Set("Cache-Control", "private, no-cache")

	if (r.Method == http.MethodGet || r.Method == http.MethodHead) && ifNoneMatchMatches(r.Header.Values("If-None-Match"), etag) {
		// httpstream.CompressExcept skips 304 responses, so attach Vary here so
		// 304 carries the same cache key header as 200 (RFC 9110 §15.4.5).
		addVaryToken(h, "Accept-Encoding")
		w.WriteHeader(http.StatusNotModified)
		return
	}

	h.Set("Content-Type", "application/json")
	h.Set("Content-Length", strconv.Itoa(len(body)))
	// Avoid duplicating Vary: Accept-Encoding when httpstream's compressor is
	// already wrapping w (it adds Vary: Accept-Encoding itself on 200 JSON).
	if !behindHTTPStreamCompressor(w) {
		addVaryToken(h, "Accept-Encoding")
	}
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(body)
	}
}

// ifNoneMatchMatches evaluates RFC 9110 §13.1.2 If-None-Match using weak
// comparison (§8.8.3.2) across all header field lines.
func ifNoneMatchMatches(headers []string, etag string) bool {
	want, ok := etagOpaque(etag)
	if !ok {
		return false
	}
	for _, hdr := range headers {
		s := strings.TrimSpace(hdr)
		if s == "" {
			continue
		}
		if s == "*" {
			return true
		}
		for len(s) > 0 {
			s = strings.TrimLeft(s, " \t,")
			if s == "" {
				break
			}
			// RFC 9110 §8.8.3: the weak prefix W/ is case-sensitive.
			tok := strings.TrimPrefix(s, "W/")
			if len(tok) == 0 || tok[0] != '"' {
				if idx := strings.IndexByte(s, ','); idx >= 0 {
					s = s[idx+1:]
					continue
				}
				break
			}
			end := strings.IndexByte(tok[1:], '"')
			if end < 0 {
				break
			}
			opaque := tok[:end+2]
			after := strings.TrimLeft(tok[end+2:], " \t")
			if after != "" && after[0] != ',' {
				if idx := strings.IndexByte(after, ','); idx >= 0 {
					s = after[idx+1:]
					continue
				}
				break
			}
			if opaque == want {
				return true
			}
			s = after
		}
	}
	return false
}

func etagOpaque(etag string) (string, bool) {
	etag = strings.TrimPrefix(etag, "W/")
	if len(etag) < 2 || etag[0] != '"' || etag[len(etag)-1] != '"' {
		return "", false
	}
	return etag, true
}

// addVaryToken adds token to Vary if it is not already present (case-insensitive).
func addVaryToken(h http.Header, token string) {
	for _, line := range h.Values("Vary") {
		for part := range strings.SplitSeq(line, ",") {
			if strings.EqualFold(strings.TrimSpace(part), token) {
				return
			}
		}
	}
	h.Add("Vary", token)
}

// behindHTTPStreamCompressor reports whether w (or a writer it unwraps) is
// httpstream's response compression middleware.
func behindHTTPStreamCompressor(w http.ResponseWriter) bool {
	for cur := w; cur != nil; {
		t := reflect.TypeOf(cur)
		if t != nil {
			if t.Kind() == reflect.Pointer {
				t = t.Elem()
			}
			if t.Name() == "compressWriter" && strings.HasSuffix(t.PkgPath(), "/internal/httpstream") {
				return true
			}
		}
		u, ok := cur.(interface{ Unwrap() http.ResponseWriter })
		if !ok {
			return false
		}
		next := u.Unwrap()
		if next == cur {
			return false
		}
		cur = next
	}
	return false
}
