package api

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strconv"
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
		{http.MethodGet, "/api/v2/playback/transcode/s1/segment/000.m4s", true},
		{http.MethodGet, "/api/v2/playback/transcode/s1/segment/sub_00001.vtt", false},
		{http.MethodGet, "/api/v2/playback/transcode/s1/master.m3u8", false},
		{http.MethodGet, "/api/v2/playback/transcode/s1/st/reference/segment/000.m4s", true},
		{http.MethodGet, "/api/v2/playback/transcode/s1/st/reference/segment/sub_00001.vtt", false},
		{http.MethodGet, "/api/v2/playback/transcode/s1/st/reference/master.m3u8", false},
		{http.MethodGet, "/api/v3/stream/s1", false},
		{http.MethodGet, "/api/v2/tv/live/s/grant/e/1/seg_000001.ts", true},
		{http.MethodHead, "/api/v2/tv/live/s/grant/e/1/seg_000001.ts", true},
		{http.MethodGet, "/api/v2/tv/live/s/grant/e/1/index.m3u8", true},
		{http.MethodGet, "/api/v2/tv/live/s/grant/master.m3u8", true},
		{http.MethodGet, "/api/v2/tv/live/s", false},
		{http.MethodGet, "/api/v2/tv/channels", false},
		{http.MethodPost, "/api/v2/tv/live/s/grant/master.m3u8", false},
		{http.MethodHead, "/api/v2/playback/transcode/s1/segment/000.ts", true},
		{http.MethodGet, "/api/v2/downloads/d1/file", true},
		{http.MethodGet, "/api/v2/direct-download", true},
		{http.MethodGet, "/api/v2/ebooks/c1/files/f1/read", true},
		{http.MethodGet, "/api/v2/stream/s1/subtitles/1", false},
		{http.MethodGet, "/api/v2/stream/s1/subtitles/1.sup", true},
		{http.MethodPost, "/api/v2/stream/s1", false},
	}
	for _, tt := range tests {
		t.Run(tt.method+" "+tt.path, func(t *testing.T) {
			if got := skipNativeMediaCompression(httptest.NewRequest(tt.method, tt.path, nil)); got != tt.want {
				t.Fatalf("skipNativeMediaCompression = %v, want %v", got, tt.want)
			}
		})
	}
}

// A subtitle the compressor can hold goes out encoded with its encoded
// length, and its 304 carries the Vary the 200 does. One longer than the
// compressor holds would go out encoded without a length, which Infuse and
// AetherEngine's ranged reader can't open, so it stays identity.
func TestNativeCompressionKeepsSubtitleLength(t *testing.T) {
	cfg, err := config.LoadFromDB(map[string]string{})
	if err != nil {
		t.Fatalf("LoadFromDB: %v", err)
	}
	cue := []byte("1\n00:00:01,000 --> 00:00:03,000\nA line of subtitle text\n\n")
	small := bytes.Repeat(cue, 40)
	large := bytes.Repeat(cue, 8<<20/len(cue)+1)
	root := chi.NewRouter()
	useBaseMiddleware(root, Dependencies{Config: cfg})
	root.Get("/api/v2/stream/s1/subtitles/{track}", func(w http.ResponseWriter, r *http.Request) {
		body := small
		if chi.URLParam(r, "track") == "1.srt" {
			body = large
		}
		playback.ServeSubtitle(w, r, body, "srt")
	})
	server := httptest.NewServer(root)
	t.Cleanup(server.Close)
	client := &http.Client{Transport: &http.Transport{DisableCompression: true}}
	t.Cleanup(client.CloseIdleConnections)
	get := func(track string, headers map[string]string) (int, http.Header, []byte) {
		resp := nativeSocketRequest(t, client, http.MethodGet, server.URL+"/api/v2/stream/s1/subtitles/"+track, headers)
		body := readNativeSocketBody(t, resp)
		_ = resp.Body.Close()
		return resp.StatusCode, resp.Header, body
	}

	_, header, wire := get("0.srt", map[string]string{"Accept-Encoding": "gzip"})
	if header.Get("Content-Encoding") != "gzip" || header.Get("Content-Length") != strconv.Itoa(len(wire)) || len(wire) >= len(small) {
		t.Fatalf("small: Content-Encoding=%q Content-Length=%q, read %d of %d bytes",
			header.Get("Content-Encoding"), header.Get("Content-Length"), len(wire), len(small))
	}
	status, revalHeader, _ := get("0.srt", map[string]string{"Accept-Encoding": "gzip", "If-None-Match": header.Get("ETag")})
	if vary := revalHeader.Values("Vary"); status != http.StatusNotModified || len(vary) != 1 || vary[0] != "Accept-Encoding" {
		t.Fatalf("revalidation: status=%d Vary=%q, want 304 with one Vary: Accept-Encoding", status, vary)
	}

	_, header, _ = get("1.srt", map[string]string{"Accept-Encoding": "gzip"})
	if header.Get("Content-Encoding") != "" || header.Get("Content-Length") != strconv.Itoa(len(large)) {
		t.Fatalf("large: Content-Encoding=%q Content-Length=%q, want identity with %d",
			header.Get("Content-Encoding"), header.Get("Content-Length"), len(large))
	}
}
