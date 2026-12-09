package playback

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/andybalholm/brotli"
	"github.com/klauspost/compress/zstd"

	"github.com/Silo-Server/silo-server/internal/httpstream"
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
	case "br":
		r = brotli.NewReader(bytes.NewReader(body))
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

func TestWriteHLSManifestNegotiatesCodingsAndHeaders(t *testing.T) {
	var b strings.Builder
	b.WriteString("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:2\n")
	for i := range 200 {
		b.WriteString("#EXTINF:2.000,\nsegment/seg_")
		b.WriteString(strconv.Itoa(i))
		b.WriteString(".ts\n")
	}
	b.WriteString("#EXT-X-ENDLIST\n")
	vod := []byte(b.String())

	// Realistic copy-video master playlist between 256 B and 1024 B.
	master := []byte("#EXTM3U\n" +
		"#EXT-X-STREAM-INF:BANDWIDTH=18500000,AVERAGE-BANDWIDTH=18500000,VIDEO-RANGE=PQ,CODECS=\"dvh1.08.06,mp4a.40.2\",RESOLUTION=3840x2160,FRAME-RATE=23.976\n" +
		"/Videos/item-1/hls/ps-1/stream.m3u8?MediaSourceId=ms-42&PlaySessionId=ps-1\n" +
		"#EXT-X-STREAM-INF:BANDWIDTH=18500000,AVERAGE-BANDWIDTH=18500000,VIDEO-RANGE=PQ,CODECS=\"hvc1.2.4.L150.B0,mp4a.40.2\",RESOLUTION=3840x2160,FRAME-RATE=23.976\n" +
		"/Videos/item-1/hls/ps-1/stream.m3u8?MediaSourceId=ms-42&PlaySessionId=ps-1\n")
	tiny := []byte("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-ENDLIST\n")

	for _, tc := range []struct {
		name     string
		accept   string
		manifest []byte
		wantEnc  string
	}{
		{name: "browser prefers zstd", accept: "gzip, deflate, br, zstd", manifest: vod, wantEnc: "zstd"},
		{name: "URLSession prefers br", accept: "gzip, deflate, br", manifest: vod, wantEnc: "br"},
		{name: "AVPlayer/ExoPlayer/Jellyfin gzip only", accept: "gzip", manifest: vod, wantEnc: "gzip"},
		{name: "x-gzip alias", accept: "X-GZIP", manifest: vod, wantEnc: "gzip"},
		{name: "client q-value beats server order", accept: "zstd;q=0.5, br;q=0.8, gzip", manifest: vod, wantEnc: "gzip"},
		{name: "q=0 refuses zstd", accept: "zstd;q=0, br, gzip", manifest: vod, wantEnc: "br"},
		{name: "identity outweighs gzip", accept: "identity;q=1, gzip;q=0.5", manifest: vod, wantEnc: ""},
		{name: "malformed q-values ignored", accept: "zstd;q=NaN, br;q=2, gzip;q=0.5", manifest: vod, wantEnc: "gzip"},
		{name: "identity explicit", accept: "identity", manifest: vod, wantEnc: ""},
		{name: "no Accept-Encoding", accept: "", manifest: vod, wantEnc: ""},
		{name: "master playlist compresses above 256 B", accept: "gzip, deflate, br, zstd", manifest: master, wantEnc: "zstd"},
		{name: "master playlist compresses with gzip", accept: "gzip", manifest: master, wantEnc: "gzip"},
		{name: "tiny playlist stays uncompressed when identity allowed", accept: "zstd, br, gzip", manifest: tiny, wantEnc: ""},
		{name: "tiny playlist compresses when identity refused", accept: "br, identity;q=0", manifest: tiny, wantEnc: "br"},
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
			if got := rr.Header().Get("Content-Type"); got != "application/vnd.apple.mpegurl" {
				t.Fatalf("Content-Type = %q", got)
			}
			if got := rr.Header().Get("Cache-Control"); got != "no-store, no-transform, max-age=0" {
				t.Fatalf("Cache-Control = %q", got)
			}
			if got := rr.Header().Get("Pragma"); got != "" {
				t.Fatalf("Pragma = %q, want empty", got)
			}
			if got := rr.Header().Values("Vary"); len(got) != 1 || got[0] != "Accept-Encoding" {
				t.Fatalf("Vary = %q, want [Accept-Encoding]", got)
			}
			if tc.wantEnc != "" && len(tc.manifest) >= hlsManifestCompressMinBytes && rr.Body.Len() >= len(tc.manifest) {
				t.Fatalf("expected compression to shrink body: got %d from %d", rr.Body.Len(), len(tc.manifest))
			}
			if decoded := decodeManifestBody(t, tc.wantEnc, rr.Body.Bytes()); !bytes.Equal(decoded, tc.manifest) {
				t.Fatalf("decoded manifest mismatch")
			}
		})
	}
}

func TestWriteHLSManifestCallerHeadersHeadAndPooling(t *testing.T) {
	var b strings.Builder
	b.WriteString("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:2\n")
	for i := range 200 {
		b.WriteString("#EXTINF:2.000,\nsegment/seg_")
		b.WriteString(strconv.Itoa(i))
		b.WriteString(".ts\n")
	}
	b.WriteString("#EXT-X-ENDLIST\n")
	vod := []byte(b.String())

	t.Run("preserves caller Content-Type, Cache-Control, and Vary without duplicating", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/tiles.m3u8", nil)
		req.Header.Set("Accept-Encoding", "gzip")
		rr := httptest.NewRecorder()
		rr.Header().Set("Content-Type", "application/x-mpegURL")
		rr.Header().Set("Cache-Control", "private, no-cache")
		rr.Header().Add("Vary", "Accept-Encoding")

		WriteHLSManifest(rr, req, vod)

		if got := rr.Header().Get("Content-Type"); got != "application/x-mpegURL" {
			t.Fatalf("Content-Type = %q, want application/x-mpegURL", got)
		}
		if got := rr.Header().Get("Cache-Control"); got != "private, no-cache, no-transform" {
			t.Fatalf("Cache-Control = %q, want private, no-cache, no-transform", got)
		}
		if got := rr.Header().Values("Vary"); len(got) != 1 || got[0] != "Accept-Encoding" {
			t.Fatalf("Vary = %q, want single Accept-Encoding", got)
		}
	})

	t.Run("HEAD writes encoded Content-Length with empty body", func(t *testing.T) {
		getReq := httptest.NewRequest(http.MethodGet, "/output.m3u8", nil)
		getReq.Header.Set("Accept-Encoding", "zstd")
		getRec := httptest.NewRecorder()
		WriteHLSManifest(getRec, getReq, vod)

		headReq := httptest.NewRequest(http.MethodHead, "/output.m3u8", nil)
		headReq.Header.Set("Accept-Encoding", "zstd")
		headRec := httptest.NewRecorder()
		WriteHLSManifest(headRec, headReq, vod)

		if headRec.Code != http.StatusOK || headRec.Body.Len() != 0 {
			t.Fatalf("HEAD = %d, body len = %d, want 200 with empty body", headRec.Code, headRec.Body.Len())
		}
		if headRec.Header().Get("Content-Encoding") != "zstd" || headRec.Header().Get("Content-Length") != getRec.Header().Get("Content-Length") {
			t.Fatalf("HEAD headers (%q, %q) != GET (%q, %q)",
				headRec.Header().Get("Content-Encoding"), headRec.Header().Get("Content-Length"),
				getRec.Header().Get("Content-Encoding"), getRec.Header().Get("Content-Length"))
		}
	})

	t.Run("pooled encoders are race-free across concurrent requests", func(t *testing.T) {
		var wg sync.WaitGroup
		for _, accept := range []string{"zstd", "br", "gzip"} {
			for range 8 {
				wg.Go(func() {
					req := httptest.NewRequest(http.MethodGet, "/master.m3u8", nil)
					req.Header.Set("Accept-Encoding", accept)
					rr := httptest.NewRecorder()
					WriteHLSManifest(rr, req, vod)
					if got := decodeManifestBody(t, rr.Header().Get("Content-Encoding"), rr.Body.Bytes()); !bytes.Equal(got, vod) {
						t.Errorf("%s decoded body mismatch", accept)
					}
				})
			}
		}
		wg.Wait()
	})
}

func TestManifestRelayAcceptEncoding(t *testing.T) {
	for _, tc := range []struct {
		accept        string
		want          string
		oldAcceptsGz  bool
		newNegotiates string
	}{
		{accept: "gzip, deflate, br, zstd", want: "zstd, br, gzip", oldAcceptsGz: true, newNegotiates: "zstd"},
		{accept: "gzip, deflate, br", want: "br, gzip", oldAcceptsGz: true, newNegotiates: "br"},
		{accept: "gzip", want: "gzip", oldAcceptsGz: true, newNegotiates: "gzip"},
		{accept: "x-gzip", want: "gzip", oldAcceptsGz: true, newNegotiates: "gzip"},
		{accept: "*", want: "zstd, br, gzip", oldAcceptsGz: true, newNegotiates: "zstd"},
		{accept: "br;q=0.8, zstd;q=0.5, gzip;q=0.2", want: "br;q=0.8, zstd;q=0.5, gzip;q=0.2", oldAcceptsGz: true, newNegotiates: "br"},
		{accept: "gzip, br;q=0.5", want: "gzip, br;q=0.5", oldAcceptsGz: true, newNegotiates: "gzip"},
		{accept: "br;q=0.9, identity;q=0.8, gzip;q=0.5", want: "br", oldAcceptsGz: false, newNegotiates: "br"},
		{accept: "br, identity;q=0", want: "br, identity;q=0", oldAcceptsGz: false, newNegotiates: "br"},
		{accept: "gzip, identity;q=0", want: "gzip, identity;q=0", oldAcceptsGz: true, newNegotiates: "gzip"},
		{accept: "identity", want: "identity", oldAcceptsGz: false, newNegotiates: ""},
		{accept: "", want: "identity", oldAcceptsGz: false, newNegotiates: ""},
		{accept: "deflate", want: "identity", oldAcceptsGz: false, newNegotiates: ""},
		{accept: "*;q=0", want: "identity", oldAcceptsGz: false, newNegotiates: ""},
	} {
		t.Run(tc.accept, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/master.m3u8", nil)
			if tc.accept != "" {
				req.Header.Set("Accept-Encoding", tc.accept)
			}
			got := ManifestRelayAcceptEncoding(req)
			if got != tc.want {
				t.Fatalf("ManifestRelayAcceptEncoding(%q) = %q, want %q", tc.accept, got, tc.want)
			}
			// Guard rolling-upgrade compatibility with older gzip-only transcode nodes.
			if oldGot := httpstream.AcceptsGzip([]string{got}); oldGot != tc.oldAcceptsGz {
				t.Fatalf("old node AcceptsGzip(%q) = %v, want %v", got, oldGot, tc.oldAcceptsGz)
			}
			// Guard round-trip negotiation on newer transcode nodes.
			nodeReq := httptest.NewRequest(http.MethodGet, "/master.m3u8", nil)
			nodeReq.Header.Set("Accept-Encoding", got)
			coding, _ := negotiateManifestCoding(nodeReq)
			gotCoding := ""
			if coding != nil {
				gotCoding = coding.name
			}
			if gotCoding != tc.newNegotiates {
				t.Fatalf("new node negotiated %q from %q, want %q", gotCoding, got, tc.newNegotiates)
			}
		})
	}
}
