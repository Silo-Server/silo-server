package playback

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"
)

func decodeManifestBody(t *testing.T, encoding string, body []byte) []byte {
	t.Helper()
	var r io.Reader
	switch encoding {
	case "":
		return body
	case "gzip":
		zr, err := gzip.NewReader(bytes.NewReader(body))
		if err != nil {
			t.Fatalf("gzip.NewReader: %v", err)
		}
		defer func() { _ = zr.Close() }()
		r = zr
	case "zstd":
		zr, err := zstd.NewReader(bytes.NewReader(body))
		if err != nil {
			t.Fatalf("zstd.NewReader: %v", err)
		}
		defer zr.Close()
		r = zr
	default:
		t.Fatalf("unexpected Content-Encoding %q", encoding)
	}
	decoded, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("decode %s body: %v", encoding, err)
	}
	return decoded
}

func testVODManifest() []byte {
	var b strings.Builder
	b.WriteString("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:2\n")
	for i := range 200 {
		b.WriteString("#EXTINF:2.000,\nsegment/seg_")
		b.WriteString(strconv.Itoa(i))
		b.WriteString(".ts\n")
	}
	b.WriteString("#EXT-X-ENDLIST\n")
	return []byte(b.String())
}

// WriteHLSManifest states the encoded length, leaves a short playlist alone
// unless identity is refused, and decodes back to the playlist.
func TestWriteHLSManifestEncodesWithExactLength(t *testing.T) {
	vod := testVODManifest()
	short := []byte("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-ENDLIST\n")

	for _, tc := range []struct {
		name     string
		accept   string
		manifest []byte
		wantEnc  string
	}{
		{name: "browser", accept: "gzip, deflate, br, zstd", manifest: vod, wantEnc: "zstd"},
		{name: "gzip only", accept: "gzip", manifest: vod, wantEnc: "gzip"},
		{name: "identity", accept: "identity", manifest: vod, wantEnc: ""},
		{name: "no Accept-Encoding", manifest: vod, wantEnc: ""},
		{name: "short playlist stays identity", accept: "zstd, br, gzip", manifest: short, wantEnc: ""},
		{name: "short playlist encodes when identity is refused", accept: "gzip, identity;q=0", manifest: short, wantEnc: "gzip"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/master.m3u8", nil)
			if tc.accept != "" {
				req.Header.Set("Accept-Encoding", tc.accept)
			}
			rr := httptest.NewRecorder()

			WriteHLSManifest(rr, req, tc.manifest)

			if rr.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200", rr.Code)
			}
			if got := rr.Header().Get("Content-Encoding"); got != tc.wantEnc {
				t.Fatalf("Content-Encoding = %q, want %q", got, tc.wantEnc)
			}
			if got := rr.Header().Get("Content-Length"); got != strconv.Itoa(rr.Body.Len()) {
				t.Fatalf("Content-Length = %q, want %d", got, rr.Body.Len())
			}
			if got := rr.Header().Get("Cache-Control"); got != "no-store, no-transform, max-age=0" {
				t.Fatalf("Cache-Control = %q", got)
			}
			if got := rr.Header().Values("Vary"); len(got) != 1 || got[0] != "Accept-Encoding" {
				t.Fatalf("Vary = %q, want [Accept-Encoding]", got)
			}
			if decoded := decodeManifestBody(t, tc.wantEnc, rr.Body.Bytes()); !bytes.Equal(decoded, tc.manifest) {
				t.Fatalf("decoded manifest mismatch")
			}
		})
	}
}

// A caller's Content-Type and Cache-Control survive, and a Vary it already
// set is not repeated.
func TestWriteHLSManifestKeepsCallerHeaders(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/tiles.m3u8", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	rr := httptest.NewRecorder()
	rr.Header().Set("Content-Type", "application/x-mpegURL")
	rr.Header().Set("Cache-Control", "private, no-cache, no-transform")
	rr.Header().Add("Vary", "Accept-Encoding")

	WriteHLSManifest(rr, req, testVODManifest())

	if got := rr.Header().Get("Content-Type"); got != "application/x-mpegURL" {
		t.Fatalf("Content-Type = %q, want application/x-mpegURL", got)
	}
	if got := rr.Header().Get("Cache-Control"); got != "private, no-cache, no-transform" {
		t.Fatalf("Cache-Control = %q", got)
	}
	if got := rr.Header().Get("Pragma"); got != "" {
		t.Fatalf("Pragma = %q, want none beside a caller's Cache-Control", got)
	}
	if got := rr.Header().Values("Vary"); len(got) != 1 || got[0] != "Accept-Encoding" {
		t.Fatalf("Vary = %q, want single Accept-Encoding", got)
	}
	if got := rr.Header().Get("Content-Encoding"); got != "gzip" {
		t.Fatalf("Content-Encoding = %q, want gzip", got)
	}
}
