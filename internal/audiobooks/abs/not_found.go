package abs

import (
	"context"
	"html"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"
)

// Requests no route matches answer as Express answers them on
// Audiobookshelf: 404 with finalhandler's "Cannot METHOD /path" page. Every
// /api path needs a valid token first, so an unknown /api route answers 401
// without one, as Audiobookshelf's auth middleware runs before its router.
// A method a route does not serve is the same 404, except HEAD on a GET
// route, which Express serves as the GET without its body.

// expressNotFoundPage is finalhandler's error page around an escaped message.
func expressNotFoundPage(msg string) string {
	return "<!DOCTYPE html>\n<html lang=\"en\">\n<head>\n<meta charset=\"utf-8\">\n<title>Error</title>\n</head>\n<body>\n<pre>" +
		html.EscapeString(msg) + "</pre>\n</body>\n</html>\n"
}

// writeExpressNotFound writes Express's 404 for r.
func writeExpressNotFound(w http.ResponseWriter, r *http.Request) {
	body := expressNotFoundPage("Cannot " + r.Method + " " + r.URL.EscapedPath())
	h := w.Header()
	h.Set("Content-Security-Policy", "default-src 'none'")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(http.StatusNotFound)
	if r.Method != http.MethodHead {
		_, _ = w.Write([]byte(body)) //nolint:gosec // G705: expressNotFoundPage escapes the path
	}
}

// absPathPrefix is the prefix Silo also serves the Audiobookshelf routes
// under.
const absPathPrefix = "/abs"

// isABSAPIPath reports whether p is under /api (or Silo's /abs/api alias).
func isABSAPIPath(p string) bool {
	return strings.HasPrefix(strings.TrimPrefix(p, absPathPrefix)+"/", "/api/")
}

// handleNotFound answers a request no route matches.
func (h *Handler) handleNotFound(w http.ResponseWriter, r *http.Request) {
	if isABSAPIPath(r.URL.Path) {
		h.bearerAuth(http.HandlerFunc(writeExpressNotFound)).ServeHTTP(w, r)
		return
	}
	writeExpressNotFound(w, r)
}

// methodNotAllowed answers a request whose path a route matches for other
// methods: HEAD runs safe GET routes without their body; mutating GET routes
// and any other method get the not-found answer.
func (h *Handler) methodNotAllowed(root http.Handler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead && !isMutatingABSGet(r.URL.Path) {
			if rctx := chi.RouteContext(r.Context()); rctx != nil && rctx.Routes != nil &&
				rctx.Routes.Match(chi.NewRouteContext(), http.MethodGet, r.URL.Path) {
				// A nil routing context makes the router match the request
				// afresh.
				get := r.WithContext(context.WithValue(r.Context(), chi.RouteCtxKey, nil))
				get.Method = http.MethodGet
				root.ServeHTTP(headResponseWriter{w}, get)
				return
			}
		}
		h.handleNotFound(w, r)
	}
}

// isMutatingABSGet reports GET paths whose Audiobookshelf handler performs a
// state mutation or side effect, so HEAD requests never trigger them.
func isMutatingABSGet(path string) bool {
	p := strings.TrimSuffix(path, "/")
	for _, suffix := range []string{
		"/remove-from-continue-listening",
		"/readd-to-continue-listening",
		"/matchall",
		"/apply",
		"/notifications/test",
		"/checknew",
		"/clear-queue",
	} {
		if strings.HasSuffix(p, suffix) {
			return true
		}
	}
	return strings.Contains(p, "/notifications/") && strings.HasSuffix(p, "/test")
}

// headResponseWriter discards the body of a GET served for HEAD while
// preserving Unwrap so http.ResponseController reaches the underlying writer.
type headResponseWriter struct{ http.ResponseWriter }

func (w headResponseWriter) Write(p []byte) (int, error) { return len(p), nil }

func (w headResponseWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
