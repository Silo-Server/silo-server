package proxy

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/httpstream"
	"github.com/Silo-Server/silo-server/internal/streamtoken"
)

// writeOldNodeManifest is WriteHLSManifest as a node from before zstd and br
// ran it: gzip at level 1 for a playlist of 1 KiB or more when the request
// negotiates gzip, and identity otherwise.
func writeOldNodeManifest(w http.ResponseWriter, r *http.Request, playlist []byte) {
	h := w.Header()
	h.Set("Content-Type", "application/vnd.apple.mpegurl")
	h.Set("Cache-Control", "no-store, no-transform, max-age=0")
	h.Set("Pragma", "no-cache")
	h.Add("Vary", "Accept-Encoding")
	body := playlist
	if len(playlist) >= 1024 && httpstream.AcceptsGzip(r.Header.Values("Accept-Encoding")) {
		var buf bytes.Buffer
		gz, _ := gzip.NewWriterLevel(&buf, gzip.BestSpeed)
		_, _ = gz.Write(playlist)
		_ = gz.Close()
		h.Set("Content-Encoding", "gzip")
		body = buf.Bytes()
	}
	h.Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

// Behind a node from before zstd and br, the proxy encodes the node's
// identity playlist again for a client that refuses identity, stating the
// encoded length on a HEAD too, and forwards a gzip answer the client accepts
// unchanged.
func TestProxyManifestFromOldNode(t *testing.T) {
	var b strings.Builder
	b.WriteString("#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:2\n#EXT-X-PLAYLIST-TYPE:VOD\n")
	for i := range 120 {
		fmt.Fprintf(&b, "#EXTINF:2.002000,\nsegment/seg_%05d.m4s\n", i)
	}
	b.WriteString("#EXT-X-ENDLIST\n")
	playlist := []byte(b.String())
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeOldNodeManifest(w, r, playlist)
	}))
	defer node.Close()
	server := newCompletionTestProxy(node.Client())
	claims := &streamtoken.Claims{SessionID: "public", TranscodeNode: node.URL}
	brBody, err := httpstream.EncodeBody("br", playlist)
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		method, accept, wantEnc string
	}{
		{method: http.MethodGet, accept: "br, identity;q=0", wantEnc: "br"},
		{method: http.MethodHead, accept: "br, identity;q=0", wantEnc: "br"},
		{method: http.MethodGet, accept: "gzip", wantEnc: "gzip"},
	} {
		t.Run(tc.method+" "+tc.accept, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, "/stream/transcode/token/master.m3u8", nil)
			req.Header.Set("Accept-Encoding", tc.accept)
			rr := httptest.NewRecorder()
			server.proxyToTranscodeNode(rr, req, claims, "/transcode/remote/master.m3u8", "")

			if rr.Code != http.StatusOK || rr.Header().Get("Content-Encoding") != tc.wantEnc {
				t.Fatalf("relay = (%d, enc=%q), want (200, %q)", rr.Code, rr.Header().Get("Content-Encoding"), tc.wantEnc)
			}
			if tc.method == http.MethodHead {
				if got := rr.Header().Get("Content-Length"); got != strconv.Itoa(len(brBody)) {
					t.Fatalf("HEAD Content-Length = %q, want %d", got, len(brBody))
				}
				return
			}
			if got := rr.Header().Get("Content-Length"); got != strconv.Itoa(rr.Body.Len()) {
				t.Fatalf("Content-Length = %q, body %d bytes", got, rr.Body.Len())
			}
			plain, err := httpstream.DecodeBody(tc.wantEnc, rr.Body.Bytes())
			if err != nil || !bytes.Equal(plain, playlist) {
				t.Fatalf("relayed playlist differs from the node's (decode error %v)", err)
			}
		})
	}
}
