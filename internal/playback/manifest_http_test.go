package playback

import (
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

func TestWriteHLSManifestGzipAndIdentity(t *testing.T) {
	var b strings.Builder
	b.WriteString("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:2\n")
	for i := range 200 {
		b.WriteString("#EXTINF:2.000,\nsegment/seg_")
		b.WriteString(strconv.Itoa(i))
		b.WriteString(".ts\n")
	}
	b.WriteString("#EXT-X-ENDLIST\n")
	raw := []byte(b.String())

	t.Run("compresses large manifest when client accepts gzip with exact Content-Length", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/master.m3u8", nil)
		req.Header.Set("Accept-Encoding", "gzip, deflate")
		rr := httptest.NewRecorder()

		WriteHLSManifest(rr, req, raw)

		if rr.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rr.Code)
		}
		if got := rr.Header().Get("Content-Encoding"); got != "gzip" {
			t.Fatalf("Content-Encoding = %q, want gzip", got)
		}
		if got := rr.Header().Get("Content-Length"); got != strconv.Itoa(rr.Body.Len()) {
			t.Fatalf("Content-Length = %q, want %d", got, rr.Body.Len())
		}
		if rr.Body.Len() >= len(raw)/2 {
			t.Fatalf("expected strong compression, got %d bytes from %d", rr.Body.Len(), len(raw))
		}
		zr, err := gzip.NewReader(rr.Body)
		if err != nil {
			t.Fatalf("gzip.NewReader: %v", err)
		}
		defer func() { _ = zr.Close() }()
		decoded, err := io.ReadAll(zr)
		if err != nil {
			t.Fatalf("read gunzipped body: %v", err)
		}
		if string(decoded) != string(raw) {
			t.Fatalf("decoded manifest mismatch")
		}
	})

	t.Run("preserves uncompressed bytes for Accept-Encoding identity", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/master.m3u8", nil)
		req.Header.Set("Accept-Encoding", "identity")
		rr := httptest.NewRecorder()

		WriteHLSManifest(rr, req, raw)

		if got := rr.Header().Get("Content-Encoding"); got != "" {
			t.Fatalf("Content-Encoding = %q, want empty", got)
		}
		if got := rr.Header().Get("Content-Length"); got != strconv.Itoa(len(raw)) {
			t.Fatalf("Content-Length = %q, want %d", got, len(raw))
		}
		if rr.Body.String() != string(raw) {
			t.Fatalf("identity body mismatch")
		}
	})

	t.Run("honors gzip q=0 rejection", func(t *testing.T) {
		if acceptsGzipEncoding("gzip;q=0, identity") {
			t.Fatalf("expected gzip;q=0 to be rejected")
		}
		if !acceptsGzipEncoding("br, gzip;q=0.8") {
			t.Fatalf("expected gzip;q=0.8 to be accepted")
		}
	})
}
