package middleware

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
)

// A request no route matched logs its path as its path_pattern too, so a
// stream reference carried in a path-reference HLS URL is redacted in both
// fields, not only in path.
func TestRequestLoggerRedactsUnmatchedStreamReferencePath(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	const token = "s3cr3t-stream-token"
	router := chi.NewRouter()
	router.Use(RequestLogger("test-node"))
	router.Get("/api/v1/health", func(http.ResponseWriter, *http.Request) {})
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/playback/transcode/sess-1/st/"+token+"/master.m3u8", nil))

	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec.Code)
	}
	out := logs.String()
	if !strings.Contains(out, "api request") {
		t.Fatalf("request log = %q, want an api request line", out)
	}
	if strings.Contains(out, token) || !strings.Contains(out, "path_pattern=/api/v1/playback/transcode/sess-1/st/[redacted]/master.m3u8") {
		t.Fatalf("request log = %q, want path and path_pattern with the stream reference redacted", out)
	}
}
