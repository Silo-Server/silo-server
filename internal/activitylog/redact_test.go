package activitylog

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
)

func TestRedactSecretPathParams(t *testing.T) {
	cases := []struct {
		name   string
		params map[string]string
		path   string
		want   string
	}{
		{
			name:   "autoscan webhook token",
			params: map[string]string{"token": "2riBxLS4UcC8w8WdRoge8F0f8LOLkz4yPsPNA01gWBY"},
			path:   "/api/v1/autoscan/webhooks/2riBxLS4UcC8w8WdRoge8F0f8LOLkz4yPsPNA01gWBY",
			want:   "/api/v1/autoscan/webhooks/[redacted]",
		},
		{
			name:   "webhook-sync secret",
			params: map[string]string{"secret": "c98bffdbe95b5be34141e2a7f0327e1f"},
			path:   "/api/v1/webhook-sync/webhooks/c98bffdbe95b5be34141e2a7f0327e1f",
			want:   "/api/v1/webhook-sync/webhooks/[redacted]",
		},
		{
			name:   "non-secret params untouched",
			params: map[string]string{"id": "abc123"},
			path:   "/api/v1/admin/autoscan/sources/abc123",
			want:   "/api/v1/admin/autoscan/sources/abc123",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest("POST", tc.path, nil)
			routeCtx := chi.NewRouteContext()
			for k, v := range tc.params {
				routeCtx.URLParams.Add(k, v)
			}
			r = r.WithContext(context.WithValue(r.Context(), chi.RouteCtxKey, routeCtx))

			if got := RedactSecretPathParams(r, tc.path); got != tc.want {
				t.Fatalf("redacted path = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestRedactSecretPathParamsNoRouteContext(t *testing.T) {
	r := httptest.NewRequest("POST", "/api/v1/autoscan/webhooks/tok", nil)
	if got := RedactSecretPathParams(r, r.URL.Path); got != r.URL.Path {
		t.Fatalf("path without route context must pass through, got %q", got)
	}
}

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
