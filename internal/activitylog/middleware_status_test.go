package activitylog

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// A request its client abandoned is recorded as 499 when it got no response
// or a server error: the client never saw an answer, so it is not a server
// failure. Anything else keeps the status that was written.
func TestMiddlewareRecordsAbandonedRequests(t *testing.T) {
	canceled := func() context.Context {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		return ctx
	}
	expired := func() context.Context {
		ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		t.Cleanup(cancel)
		return ctx
	}
	for _, tc := range []struct {
		name   string
		ctx    func() context.Context
		status int // 0 writes nothing
		want   int
	}{
		{"client gone, nothing written", canceled, 0, StatusClientClosedRequest},
		{"client gone, server error", canceled, http.StatusInternalServerError, StatusClientClosedRequest},
		{"client gone, not found", canceled, http.StatusNotFound, http.StatusNotFound},
		{"client gone, success started", canceled, http.StatusOK, http.StatusOK},
		{"client waiting, server error", context.Background, http.StatusInternalServerError, http.StatusInternalServerError},
		{"client waiting, nothing written", context.Background, 0, http.StatusOK},
		{"deadline, server error", expired, http.StatusServiceUnavailable, http.StatusServiceUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			capture := &captureWriter{}
			h := NewMiddleware(capture, "node")(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if tc.status != 0 {
					w.WriteHeader(tc.status)
				}
			}))
			h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/api/v2/libraries", nil).WithContext(tc.ctx()))
			if len(capture.entries) != 1 || capture.entries[0].StatusCode != tc.want {
				t.Fatalf("entries = %+v, want status %d", capture.entries, tc.want)
			}
		})
	}
}

// A play writes one row, at its start, and a range that fails keeps its row.
// A preflight the API answers before a page's cross-origin request is no
// activity of its own, on any path. A preflight the API refuses, and an
// OPTIONS a handler serves itself, keep their rows.
func TestMiddlewareSkipsAnsweredPreflights(t *testing.T) {
	for _, tc := range []struct {
		name     string
		answered bool // the API granted the preflight
		status   int
		wantRows int
	}{
		{"answered", true, http.StatusNoContent, 0},
		{"refused", false, http.StatusMethodNotAllowed, 1},
		{"served by a handler", false, http.StatusOK, 1},
	} {
		capture := &captureWriter{}
		h := NewMiddleware(capture, "node")(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if tc.answered {
				w.Header().Set("Access-Control-Allow-Methods", http.MethodGet)
			}
			w.WriteHeader(tc.status)
		}))
		req := httptest.NewRequest(http.MethodOptions, "/api/v2/libraries", nil)
		req.Header.Set("Origin", "null")
		req.Header.Set("Access-Control-Request-Method", http.MethodGet)
		h.ServeHTTP(httptest.NewRecorder(), req)
		if len(capture.entries) != tc.wantRows {
			t.Fatalf("%s: entries = %+v, want %d", tc.name, capture.entries, tc.wantRows)
		}
	}
}

// Every range of a play carries the same playback session, so the first byte is
// what tells a start from a continuation: a continuation that succeeded, or
// that its client abandoned, adds nothing to the one row the play already has.
func TestMiddlewareLogsOneRowPerPlay(t *testing.T) {
	const stream = "/api/v2/stream/s1"
	for _, tc := range []struct {
		name       string
		method     string
		path       string
		rangeValue string
		status     int  // 0 writes nothing
		abandoned  bool // the client went away before the handler ran
		wantRows   int
		wantStatus int
	}{
		{"no range", http.MethodGet, stream, "", http.StatusOK, false, 1, http.StatusOK},
		{"open-ended range from byte 0", http.MethodGet, stream, "bytes=0-", http.StatusPartialContent, false, 1, http.StatusPartialContent},
		{"closed range from byte 0", http.MethodGet, stream, "bytes=0-16777215", http.StatusPartialContent, false, 1, http.StatusPartialContent},
		{"closed range past byte 0", http.MethodGet, stream, "bytes=16777216-18874367", http.StatusPartialContent, false, 0, 0},
		{"suffix range", http.MethodGet, stream, "bytes=-1024", http.StatusPartialContent, false, 0, 0},
		{"refused range past byte 0", http.MethodGet, stream, "bytes=16777216-", http.StatusRequestedRangeNotSatisfiable, false, 1, http.StatusRequestedRangeNotSatisfiable},
		{"abandoned range past byte 0", http.MethodGet, stream, "bytes=16777216-18874367", 0, true, 0, 0},
		{"range that does not parse", http.MethodGet, stream, "bytes=abc", http.StatusRequestedRangeNotSatisfiable, false, 1, http.StatusRequestedRangeNotSatisfiable},
		{"range past byte 0 answered with the stream from its origin", http.MethodGet, stream, "bytes=16777216-", http.StatusOK, false, 1, http.StatusOK},
		{"range past byte 0 outside the stream paths", http.MethodGet, "/api/v2/libraries", "bytes=100-", http.StatusPartialContent, false, 1, http.StatusPartialContent},
	} {
		t.Run(tc.name, func(t *testing.T) {
			capture := &captureWriter{}
			h := NewMiddleware(capture, "node")(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if tc.status != 0 {
					w.WriteHeader(tc.status)
				}
			}))
			ctx := context.Background()
			if tc.abandoned {
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			}
			req := httptest.NewRequest(tc.method, tc.path, nil).WithContext(ctx)
			if tc.rangeValue != "" {
				req.Header.Set("Range", tc.rangeValue)
			}
			h.ServeHTTP(httptest.NewRecorder(), req)
			if len(capture.entries) != tc.wantRows {
				t.Fatalf("entries = %+v, want %d", capture.entries, tc.wantRows)
			}
			if tc.wantRows == 1 && capture.entries[0].StatusCode != tc.wantStatus {
				t.Fatalf("status = %d, want %d", capture.entries[0].StatusCode, tc.wantStatus)
			}
		})
	}
}
