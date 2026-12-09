package playback

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

// The remux handler also answers on the direct UDP path, whose HTTP/3 client
// refuses a response that carries a connection-specific field.
func TestServeRemuxSetsNoConnectionSpecificField(t *testing.T) {
	dir := t.TempDir()
	source := filepath.Join(dir, "movie.mkv")
	if err := os.WriteFile(source, []byte("not really a movie"), 0o644); err != nil {
		t.Fatal(err)
	}
	ffmpeg := filepath.Join(dir, "ffmpeg")
	if err := os.WriteFile(ffmpeg, []byte("#!/bin/sh\nprintf remuxed\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	opts := RemuxServeOptions{FFmpegPath: ffmpeg, ContentType: RemuxContentType(true), AudioOnly: true}
	if err := ServeRemuxWithOptions(rec, httptest.NewRequest(http.MethodGet, "/stream", nil), source, "mp4", 0, false, 0, 0, opts); err != nil {
		t.Fatal(err)
	}
	if rec.Body.String() != "remuxed" {
		t.Fatalf("body = %q, want remuxed", rec.Body.String())
	}
	for _, name := range []string{"Connection", "Keep-Alive", "Proxy-Connection", "Transfer-Encoding", "Upgrade"} {
		if values := rec.Header().Values(name); len(values) > 0 {
			t.Errorf("%s = %q; HTTP/3 refuses a connection-specific field", name, values)
		}
	}
}
