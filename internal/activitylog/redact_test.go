package activitylog

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
)

// A path-reference HLS URL carries the signed stream reference as a path
// segment. A request no route matched has no route parameter that names it,
// and records its path as its pattern as well, so neither field may keep it.
func TestMiddlewareRedactsPathStreamReference(t *testing.T) {
	const token = "eyJhbGciOiJIUzI1NiJ9.eyJzaWQiOiJzZXNzLTEifQ.c2lnbmF0dXJl"
	const reference = "/api/v2/playback/transcode/sess-1/st/"
	capture := &captureWriter{}
	router := chi.NewRouter()
	router.Use(NewMiddleware(capture, "node"))
	var matched string
	router.Get("/api/v2/playback/transcode/{session_id}/st/{st}/master.m3u8", func(_ http.ResponseWriter, r *http.Request) {
		matched = RedactSecretPathParams(r, r.URL.Path)
	})

	for _, tc := range []struct{ target, want string }{
		{reference + token + "/missing", reference + "[redacted]/missing"},
		{reference + token, reference + "[redacted]"},
		// %65 is "e": the token with its first character escaped.
		{reference + "%65" + token[1:] + "/missing", reference + "[redacted]/missing"},
	} {
		capture.entries = nil
		router.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, tc.target, nil))
		if len(capture.entries) != 1 {
			t.Fatalf("%s: entries = %+v, want one", tc.target, capture.entries)
		}
		entry := capture.entries[0]
		if entry.StatusCode != http.StatusNotFound || entry.Path != tc.want || entry.PathPattern != tc.want {
			t.Errorf("%s: status %d, path %q, pattern %q; want 404 and %q for both", tc.target, entry.StatusCode, entry.Path, entry.PathPattern, tc.want)
		}
	}

	router.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, reference+"%65"+token[1:]+"/master.m3u8", nil))
	if want := reference + "[redacted]/master.m3u8"; matched != want {
		t.Errorf("matched route: redacted path = %q, want %q", matched, want)
	}
}
