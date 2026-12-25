package jellycompat

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"

	"github.com/Silo-Server/silo-server/internal/database/queryattr"
	"github.com/Silo-Server/silo-server/internal/httpstream"
	"github.com/Silo-Server/silo-server/internal/logredact"
)

// statusResponseWriter records the response status for the request log and
// the request metrics. It forwards the optional writer interfaces so media
// keeps sendfile, progressive bodies keep flushing, and the session socket can
// hijack the connection.
type statusResponseWriter struct {
	http.ResponseWriter
	status   int
	hijacked bool
}

// WriteHeader records and forwards the status, except on a hijacked
// connection: net/http sends nothing for it there, so a recoverer's 500 after
// a hijack must not replace the hijacked outcome here or in the activity log
// beneath.
func (w *statusResponseWriter) WriteHeader(status int) {
	if w.hijacked {
		return
	}
	w.status = status
	w.ResponseWriter.WriteHeader(status)
}

func (w *statusResponseWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.ResponseWriter.Write(b)
}

func (w *statusResponseWriter) ReadFrom(src io.Reader) (int64, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return httpstream.ForwardReadFrom(w.ResponseWriter, w, src, 0, nil)
}

// Hijack reaches the connection through any Unwrap-only writers beneath. A
// hijack alone does not prove which status the handler sent on the raw
// connection, so it is recorded as a flag rather than a fabricated status.
func (w *statusResponseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, rw, err := http.NewResponseController(w.ResponseWriter).Hijack()
	if err == nil {
		w.hijacked = true
	}
	return conn, rw, err
}

// Flush implements http.Flusher so progressive responses (subtitle extracts,
// streamed media) keep flushing through the wrapper.
func (w *statusResponseWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Unwrap returns the underlying ResponseWriter for http.ResponseController.
func (w *statusResponseWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func requestLoggerMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, db := queryattr.StartRequest(r.Context())
		if db != nil {
			r = r.WithContext(ctx)
		}
		start := time.Now()
		ww := &statusResponseWriter{ResponseWriter: w}

		httpstream.Serve(next, ww, r, func(aborted bool) {
			routePattern := ""
			if routeCtx := chi.RouteContext(r.Context()); routeCtx != nil {
				routePattern = routeCtx.RoutePattern()
			}

			//nolint:goconst // slog keys, spelled out like every other request log line
			attrs := []any{
				"component", "jellycompat",
				"request_id", middleware.GetReqID(r.Context()),
				"method", r.Method,
				"path", redactHLSPlaySessionID(r.URL.Path),
				"original_path", redactHLSPlaySessionID(firstNonEmpty(originalPathFromContext(r.Context()), r.URL.Path)),
				"query", logredact.SanitizeQuery(r.URL.RawQuery),
				"route", routePattern,
				"status", statusOrDefault(ww.status),
				"duration_ms", time.Since(start).Milliseconds(),
				"remote_addr", r.RemoteAddr,
				"user_agent", r.UserAgent(),
				"content_length", r.ContentLength,
				"auth_kind", authKind(r),
			}
			attrs = append(attrs, db.LogAttrs()...)
			// The path and query no longer name the play, so this is what ties a
			// request to the other log lines about it.
			if id := firstNonEmpty(newCaseInsensitiveQuery(r.URL.Query()).Get("PlaySessionId"), chi.URLParam(r, "playlistId")); id != "" {
				attrs = append(attrs, "play_session_id", playSessionFingerprint(id))
			}
			if aborted {
				attrs = append(attrs, "outcome", "aborted")
			}
			slog.InfoContext(r.Context(), "jellycompat request", attrs...)
		})
	})
}

// redactHLSPlaySessionID masks the play session ID that HLS routes carry as
// their {playlistId} segment: /Videos/{id}/hls/{playlistId}/... and the
// variants with one more segment before "hls". The ID alone authorizes that
// play's media requests, so it must not reach a log. Matching the path shape
// rather than the matched route also covers a request the router refused,
// such as a HEAD, and the client's own spelling of the path.
func redactHLSPlaySessionID(path string) string {
	segments := strings.Split(path, "/")
	for i := 2; i+1 < len(segments); i++ {
		if !strings.EqualFold(segments[i], compatHLSPathSegment) {
			continue
		}
		if strings.EqualFold(segments[i-2], "Videos") || i >= 3 && strings.EqualFold(segments[i-3], "Videos") {
			segments[i+1] = logredact.Placeholder
			return strings.Join(segments, "/")
		}
	}
	return path
}

// playSessionFingerprint is what log lines record instead of a play session
// ID. The same ID always gives the same value, on every API server, so lines
// about one play can still be matched up, but the value cannot be turned back
// into the ID or used in its place.
func playSessionFingerprint(id string) string {
	if id == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(id))
	return hex.EncodeToString(sum[:8])
}

func statusOrDefault(status int) int {
	if status == 0 {
		return http.StatusOK
	}
	return status
}

// debugMaxBodyCapture is the maximum response body size captured for debug logging.
const debugMaxBodyCapture = 256 * 1024 // 256 KB

// debugResponseWriter captures the response status and body for debug logging.
type debugResponseWriter struct {
	http.ResponseWriter
	status      int
	body        bytes.Buffer
	captured    int
	totalBytes  int
	detected    bool
	skipBody    bool
	contentType string
}

func (w *debugResponseWriter) WriteHeader(status int) {
	w.status = status
	w.ResponseWriter.WriteHeader(status)
}

func (w *debugResponseWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	if !w.detected {
		ct := strings.TrimSpace(w.Header().Get("Content-Type"))
		if ct == "" && len(b) > 0 {
			sniffLen := len(b)
			if sniffLen > 512 {
				sniffLen = 512
			}
			ct = http.DetectContentType(b[:sniffLen])
		}
		w.contentType = ct
		w.skipBody = !isTextualContentType(ct)
		w.detected = true
	}
	w.totalBytes += len(b)
	if !w.skipBody && w.captured < debugMaxBodyCapture {
		remaining := debugMaxBodyCapture - w.captured
		toCapture := len(b)
		if toCapture > remaining {
			toCapture = remaining
		}
		w.body.Write(b[:toCapture])
		w.captured += toCapture
	}
	return w.ResponseWriter.Write(b)
}

func (w *debugResponseWriter) ReadFrom(src io.Reader) (int64, error) {
	ct := strings.TrimSpace(w.Header().Get("Content-Type"))
	if !w.detected && ct == "" {
		return io.Copy(httpstream.WriterOnly(w), src)
	}
	if !w.detected {
		w.contentType = ct
		w.skipBody = !isTextualContentType(ct)
		w.detected = true
	}
	if !w.skipBody {
		return io.Copy(httpstream.WriterOnly(w), src)
	}
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return httpstream.ForwardReadFrom(w.ResponseWriter, w, src, httpstream.ReadFromChunkDefault, func(n int64, _ error) {
		w.totalBytes += int(n)
	})
}

func (w *debugResponseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	if hj, ok := w.ResponseWriter.(http.Hijacker); ok {
		return hj.Hijack()
	}
	return nil, nil, fmt.Errorf("underlying ResponseWriter does not implement http.Hijacker")
}

// Flush implements http.Flusher. The debug writer tees into its capture
// buffer on Write, so flushing the underlying writer is always safe.
func (w *debugResponseWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Unwrap returns the underlying ResponseWriter for http.ResponseController.
func (w *debugResponseWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

// newDebugLogMiddleware logs request/response diagnostics with credentials
// redacted. Non-JSON bodies are omitted. Enable with JELLYCOMPAT_DEBUG_LOG.
// When userAgentFilter is non-empty, only requests whose User-Agent contains
// the filter string (case-insensitive) are logged.
func newDebugLogMiddleware(logFile io.Writer, userAgentFilter string) func(http.Handler) http.Handler {
	var mu sync.Mutex
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if userAgentFilter != "" && !strings.Contains(strings.ToLower(r.UserAgent()), strings.ToLower(userAgentFilter)) {
				next.ServeHTTP(w, r)
				return
			}

			// Capture request body for POST/PUT/PATCH.
			var requestCapture *debugRequestBody
			if r.Body != nil && (r.Method == http.MethodPost || r.Method == http.MethodPut || r.Method == http.MethodPatch) {
				requestCapture = &debugRequestBody{ReadCloser: r.Body}
				r.Body = requestCapture
			}

			start := time.Now()
			dw := &debugResponseWriter{ResponseWriter: w}
			returned := false
			// Deferred, because the recoverer that answers a handler's panic is
			// outside this middleware.
			defer func() {
				elapsed := time.Since(start)

				reqID := middleware.GetReqID(r.Context())
				status := strconv.Itoa(statusOrDefault(dw.status))
				if !returned {
					status = fmt.Sprintf("handler panicked (wrote %d)", dw.status)
				}
				logURL := *r.URL
				if masked := redactHLSPlaySessionID(logURL.Path); masked != logURL.Path {
					logURL.Path, logURL.RawPath = masked, ""
				}

				mu.Lock()
				defer mu.Unlock()

				_, _ = fmt.Fprintf(logFile, "=== %s %s %s [%s] %dms ===\n",
					start.Format("2006/01/02 15:04:05"),
					r.Method,
					logredact.SanitizeRequestURL(logURL.String()),
					reqID,
					elapsed.Milliseconds(),
				)
				_, _ = fmt.Fprintf(logFile, "Remote: %s  User-Agent: %s\n", r.RemoteAddr, r.UserAgent())
				_, _ = fmt.Fprintf(logFile, "Status: %s\n", status)

				if requestCapture != nil && requestCapture.body.Len() > 0 {
					_, _ = fmt.Fprintf(logFile, "Request Body (%d bytes captured):\n", requestCapture.body.Len())
					if requestCapture.truncated {
						_, _ = fmt.Fprintf(logFile, "[truncated at %d bytes]\n", debugMaxBodyCapture)
					}
					writeIndentedJSON(logFile, requestCapture.body.Bytes())
				}

				switch {
				case dw.body.Len() > 0:
					_, _ = fmt.Fprintf(logFile, "Response (content-type=%s, %d bytes):\n", displayContentType(dw.contentType), dw.totalBytes)
					if dw.captured >= debugMaxBodyCapture {
						_, _ = fmt.Fprintf(logFile, "[truncated at %d bytes]\n", debugMaxBodyCapture)
					}
					writeIndentedJSON(logFile, dw.body.Bytes())
				case dw.skipBody && dw.totalBytes > 0:
					_, _ = fmt.Fprintf(logFile, "Response: [binary content-type=%s bytes=%d]\n", displayContentType(dw.contentType), dw.totalBytes)
				default:
					_, _ = fmt.Fprintln(logFile, "Response: (empty)")
				}
				_, _ = fmt.Fprintln(logFile)
			}()
			next.ServeHTTP(dw, r)
			returned = true
		})
	}
}

// debugRequestBody observes reads without consuming ahead of the handler or
// changing the request's length, read errors or Close result.
type debugRequestBody struct {
	io.ReadCloser
	body      bytes.Buffer
	truncated bool
}

func (b *debugRequestBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	remaining := debugMaxBodyCapture - b.body.Len()
	if n > remaining {
		b.truncated = true
	}
	if remaining > 0 {
		_, _ = b.body.Write(p[:min(n, remaining)])
	}
	return n, err
}

// writeIndentedJSON writes only redacted structured bodies, never a raw-text
// fallback that could contain passwords, form credentials or stream URLs.
func writeIndentedJSON(w io.Writer, b []byte) {
	_, _ = w.Write(logredact.SanitizeJSON(b))
	_, _ = fmt.Fprintln(w)
}

// isTextualContentType reports whether a captured body with Content-Type ct is
// safe to write verbatim into the text log file.
func isTextualContentType(ct string) bool {
	if ct == "" {
		return false
	}
	if i := strings.IndexByte(ct, ';'); i >= 0 {
		ct = ct[:i]
	}
	ct = strings.ToLower(strings.TrimSpace(ct))
	if ct == "" {
		return false
	}
	switch ct {
	case "application/json",
		"application/xml",
		"application/x-mpegurl",
		"application/vnd.apple.mpegurl",
		"application/javascript",
		"application/ecmascript":
		return true
	}
	if strings.HasPrefix(ct, "text/") {
		return true
	}
	if strings.HasPrefix(ct, "application/") &&
		(strings.HasSuffix(ct, "+json") || strings.HasSuffix(ct, "+xml")) {
		return true
	}
	return false
}

func displayContentType(ct string) string {
	if ct == "" {
		return "unknown"
	}
	return ct
}

func authKind(r *http.Request) string {
	for _, headerName := range []string{"Authorization", "X-Emby-Authorization"} {
		header := strings.TrimSpace(r.Header.Get(headerName))
		lower := strings.ToLower(header)
		switch {
		case strings.HasPrefix(lower, "mediabrowser "):
			return "mediabrowser"
		case strings.HasPrefix(lower, "emby "):
			return "mediabrowser"
		case strings.HasPrefix(lower, "bearer "):
			return "bearer"
		}
	}
	switch {
	case strings.TrimSpace(r.Header.Get("X-Emby-Token")) != "":
		return "x-emby-token"
	case strings.TrimSpace(r.Header.Get("X-Mediabrowser-Token")) != "":
		return "x-mediabrowser-token"
	case strings.TrimSpace(newCaseInsensitiveQuery(r.URL.Query()).Get("ApiKey")) != "":
		return "api_key"
	case strings.TrimSpace(newCaseInsensitiveQuery(r.URL.Query()).Get("api_key")) != "":
		return "api_key"
	default:
		return "none"
	}
}
