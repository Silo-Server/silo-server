package api

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/playback"
)

func TestSkipNativeMediaCompression(t *testing.T) {
	tests := []struct {
		method, path string
		want         bool
	}{
		{http.MethodGet, "/api/v2/stream/s1", true},
		{http.MethodHead, "/api/v2/stream/s1", true},
		{http.MethodGet, "/api/v2/playback/transcode/s1/segment/000.m4s", true},
		{http.MethodGet, "/api/v2/playback/transcode/s1/segment/sub_00001.vtt", false},
		{http.MethodGet, "/api/v2/playback/transcode/s1/segment/sub_3_00001.vtt", false},
		{http.MethodGet, "/api/v2/playback/transcode/s1/master.m3u8", false},
		{http.MethodGet, "/api/v3/stream/s1", false},
		{http.MethodHead, "/api/v2/playback/transcode/s1/segment/000.ts", true},
		{http.MethodGet, "/api/v2/downloads/d1/file", true},
		{http.MethodGet, "/api/v2/downloads/d1/file-proxy", true},
		{http.MethodGet, "/api/v2/direct-download", true},
		{http.MethodHead, "/api/v2/direct-download-proxy", true},
		{http.MethodGet, "/api/v2/ebooks/c1/files/f1/read", true},
		{http.MethodGet, "/api/v2/stream/s1/subtitles/1", false},
		{http.MethodGet, "/api/v2/stream/s1/subtitles/1.ass", false},
		{http.MethodGet, "/api/v2/stream/s1/subtitles/1.srt", false},
		{http.MethodGet, "/api/v2/stream/s1/subtitles/1.vtt", false},
		{http.MethodGet, "/api/v2/stream/s1/subtitles/1.sup", true},
		{http.MethodGet, "/api/v2/stream/s1/subtitles/1/fonts", false},
		{http.MethodGet, "/api/v2/stream/s1/", false},
		{http.MethodPost, "/api/v2/stream/s1", false},
		{http.MethodGet, "/API/v2/stream/s1", false},
	}
	for _, tt := range tests {
		t.Run(tt.method+" "+tt.path, func(t *testing.T) {
			if got := skipNativeMediaCompression(httptest.NewRequest(tt.method, tt.path, nil)); got != tt.want {
				t.Fatalf("skipNativeMediaCompression = %v, want %v", got, tt.want)
			}
		})
	}
}

func newNativeCompressionTestRouter(t *testing.T, payload []byte) http.Handler {
	t.Helper()
	cfg, err := config.LoadFromDB(map[string]string{})
	if err != nil {
		t.Fatalf("LoadFromDB: %v", err)
	}
	root := chi.NewRouter()
	useBaseMiddleware(root, Dependencies{Config: cfg})
	root.Get("/api/v2/stream/s1/subtitles/0.ass", func(w http.ResponseWriter, r *http.Request) {
		playback.ServeSubtitleRequest(w, r, payload, "ass")
	})
	root.Head("/api/v2/stream/s1/subtitles/0.ass", func(w http.ResponseWriter, r *http.Request) {
		playback.ServeSubtitleRequest(w, r, payload, "ass")
	})
	root.Get("/api/v2/stream/s1/subtitles/0.srt", func(w http.ResponseWriter, r *http.Request) {
		playback.ServeSubtitleRequest(w, r, payload, "srt")
	})
	root.Get("/api/v2/stream/s1/subtitles/0.vtt", func(w http.ResponseWriter, r *http.Request) {
		playback.ServeSubtitleRequest(w, r, payload, "vtt")
	})
	root.Get("/api/v2/playback/transcode/s1/segment/sub_00001.vtt", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/vtt; charset=utf-8")
		_, _ = w.Write(payload)
	})
	root.Get("/api/v2/assets/font.ttf", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "font/ttf")
		_, _ = w.Write(payload)
	})
	root.Get("/api/v2/assets/font.ttc", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "font/collection")
		_, _ = w.Write(payload)
	})
	root.Get("/api/v2/assets/sub.ttml", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/ttml+xml")
		_, _ = w.Write(payload)
	})
	return root
}

func TestNativeCompressionCoversSubtitlesFontsAndVTTSegments(t *testing.T) {
	//nolint:misspell // ASS uses the literal Dialogue record type.
	payload := bytes.Repeat([]byte("Dialogue: 0,0:00:01.00,0:00:05.00,Default,,0,0,0,,Line of subtitle text\n"), 40)

	server := httptest.NewServer(newNativeCompressionTestRouter(t, payload))
	t.Cleanup(server.Close)
	client := &http.Client{Transport: &http.Transport{DisableCompression: true}}
	t.Cleanup(client.CloseIdleConnections)

	for _, path := range []string{
		"/api/v2/stream/s1/subtitles/0.ass",
		"/api/v2/stream/s1/subtitles/0.srt",
		"/api/v2/stream/s1/subtitles/0.vtt",
		"/api/v2/playback/transcode/s1/segment/sub_00001.vtt",
		"/api/v2/assets/font.ttf",
		"/api/v2/assets/font.ttc",
		"/api/v2/assets/sub.ttml",
	} {
		t.Run(path, func(t *testing.T) {
			resp := nativeSocketRequest(t, client, http.MethodGet, server.URL+path, map[string]string{"Accept-Encoding": "gzip"})
			raw, err := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if err != nil {
				t.Fatal(err)
			}
			if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Encoding") != "gzip" {
				t.Fatalf("status=%d enc=%q", resp.StatusCode, resp.Header.Get("Content-Encoding"))
			}
			if got := countVaryToken(resp.Header.Values("Vary"), "Accept-Encoding"); got != 1 {
				t.Fatalf("200 Vary = %q, want exactly one Accept-Encoding token (got %d)", resp.Header.Values("Vary"), got)
			}
			if len(raw) >= len(payload) {
				t.Fatalf("wire bytes = %d, expected compressed < %d", len(raw), len(payload))
			}
			zr, err := gzip.NewReader(bytes.NewReader(raw))
			if err != nil {
				t.Fatalf("gzip reader: %v", err)
			}
			decoded, err := io.ReadAll(zr)
			_ = zr.Close()
			if err != nil || !bytes.Equal(decoded, payload) {
				t.Fatalf("decoded mismatch: len=%d err=%v", len(decoded), err)
			}
			if etag := resp.Header.Get("ETag"); strings.HasPrefix(etag, "W/") {
				reval := nativeSocketRequest(t, client, http.MethodGet, server.URL+path, map[string]string{
					"Accept-Encoding": "gzip",
					"If-None-Match":   etag,
				})
				revalBody, _ := io.ReadAll(reval.Body)
				_ = reval.Body.Close()
				if reval.StatusCode != http.StatusNotModified || len(revalBody) != 0 {
					t.Fatalf("revalidation = %d len=%d, want 304 empty", reval.StatusCode, len(revalBody))
				}
				if got := countVaryToken(reval.Header.Values("Vary"), "Accept-Encoding"); got != 1 {
					t.Fatalf("304 Vary = %q, want exactly one Accept-Encoding token (got %d)", reval.Header.Values("Vary"), got)
				}
			}
		})
	}

	head := nativeSocketRequest(t, client, http.MethodHead, server.URL+"/api/v2/stream/s1/subtitles/0.ass", map[string]string{"Accept-Encoding": "gzip"})
	headBody, _ := io.ReadAll(head.Body)
	_ = head.Body.Close()
	if head.StatusCode != http.StatusOK || head.Header.Get("Content-Encoding") != "" || head.ContentLength != int64(len(payload)) || len(headBody) != 0 {
		t.Fatalf("HEAD = %d enc=%q cl=%d len=%d, want 200 identity cl=%d empty", head.StatusCode, head.Header.Get("Content-Encoding"), head.ContentLength, len(headBody), len(payload))
	}
	if got := countVaryToken(head.Header.Values("Vary"), "Accept-Encoding"); got != 1 {
		t.Fatalf("HEAD Vary = %q, want exactly one Accept-Encoding token (got %d)", head.Header.Values("Vary"), got)
	}
}

func countVaryToken(values []string, token string) int {
	n := 0
	for _, v := range values {
		for part := range strings.SplitSeq(v, ",") {
			if strings.EqualFold(strings.TrimSpace(part), token) {
				n++
			}
		}
	}
	return n
}
