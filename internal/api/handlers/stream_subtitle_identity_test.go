package handlers

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/playback"
)

func TestSubtitleEmbeddedIdentitySurvivesExternalInsertion(t *testing.T) {
	dir := t.TempDir()
	sidecar := filepath.Join(dir, "new.srt")
	if err := os.WriteFile(sidecar, []byte("1\n00:00:01,000 --> 00:00:02,000\nNew external\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "ffmpeg")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nprintf 'WEBVTT\\n\\n'; printf '%s\\n' \"$@\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	file := &models.MediaFile{ID: 42, FilePath: "/synthetic/movie.mkv",
		ExternalSubtitles: []models.ExternalSubtitle{{Path: sidecar, Format: "srt"}},
		SubtitleTracks:    []models.SubtitleTrack{{Index: 4, Codec: "subrip"}, {Index: 7, Codec: "subrip"}},
	}
	manager := playback.NewSessionManager(0, 0)
	session, err := manager.StartSession(1, "profile-1", 42, playback.PlayDirect, false)
	if err != nil {
		t.Fatal(err)
	}
	handler := NewStreamHandler(manager, testPlaybackFileResolver{file: file})
	handler.PlaybackConfig = func() config.PlaybackConfig { return config.PlaybackConfig{FFmpegPath: bin} }
	response := httptest.NewRecorder()
	handler.HandleSubtitle(response, playbackTestRequest(http.MethodGet,
		"/stream/"+session.ID+"/subtitles/1.vtt?file_id=42&embedded_stream_index=7", nil,
		map[string]string{"session_id": session.ID, "track": "1.vtt"}))
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), "0:s:1\n") {
		t.Fatalf("frozen embedded identity selected wrong track: %d %q", response.Code, response.Body.String())
	}
	response = httptest.NewRecorder()
	handler.HandleSubtitle(response, playbackTestRequest(http.MethodGet,
		"/stream/"+session.ID+"/subtitles/1.vtt?file_id=42&embedded_stream_index=99", nil,
		map[string]string{"session_id": session.ID, "track": "1.vtt"}))
	if response.Code != http.StatusNotFound {
		t.Fatalf("missing embedded identity silently rebound: %d %q", response.Code, response.Body.String())
	}
}

// The published .srt?original=1 URL on /api/v2 answers an external SRT with the original
// bytes, which keep {\an8} for a client that parses SubRip. .vtt, and a bare
// .srt as the frozen v1 route has always done, answer with the WebVTT
// conversion.
func TestSubtitleExternalSRTServesOriginalOrConvertedRepresentation(t *testing.T) {
	const srtFile = "1\n00:00:01,000 --> 00:00:02,000\n{\\an8}Top line\n"
	path := filepath.Join(t.TempDir(), "movie.ar.srt")
	if err := os.WriteFile(path, []byte(srtFile), 0o600); err != nil {
		t.Fatal(err)
	}
	file := &models.MediaFile{ID: 42, FilePath: "/synthetic/movie.mkv",
		ExternalSubtitles: []models.ExternalSubtitle{{Path: path, Format: "srt"}},
		SubtitleTracks:    []models.SubtitleTrack{{Index: 2, Codec: "subrip"}},
	}
	manager := playback.NewSessionManager(0, 0)
	session, err := manager.StartSession(1, "profile-1", 42, playback.PlayDirect, false)
	if err != nil {
		t.Fatal(err)
	}
	handler := NewStreamHandler(manager, testPlaybackFileResolver{file: file})
	request := func(method, track, query string) *httptest.ResponseRecorder {
		response := httptest.NewRecorder()
		req := playbackTestRequest(method,
			"/stream/"+session.ID+"/subtitles/"+track+"?file_id=42"+query, nil,
			map[string]string{"session_id": session.ID, "track": track})
		handler.HandleSubtitle(response, req.WithContext(WithNativeAPIV2(req.Context())))
		return response
	}
	const original = "&" + playback.SubtitleOriginalParamV3 + "=1"

	srt := request(http.MethodGet, "0.srt", original)
	if srt.Code != http.StatusOK || srt.Body.String() != srtFile ||
		!strings.HasPrefix(srt.Header().Get("Content-Type"), "application/x-subrip") {
		t.Fatalf(".srt must serve the original file: %d %q %q", srt.Code, srt.Header().Get("Content-Type"), srt.Body.String())
	}

	for _, converted := range []struct{ track, query string }{{"0.vtt", ""}, {"0.srt", ""}, {"0.vtt", original}} {
		vtt := request(http.MethodGet, converted.track, converted.query)
		if vtt.Code != http.StatusOK || !strings.HasPrefix(vtt.Header().Get("Content-Type"), "text/vtt") ||
			!strings.HasPrefix(vtt.Body.String(), "WEBVTT") || !strings.Contains(vtt.Body.String(), "00:00:01.000 --> 00:00:02.000") {
			t.Fatalf("%s%s must serve the WebVTT conversion: %d %q", converted.track, converted.query, vtt.Code, vtt.Body.String())
		}
	}

	for _, tc := range []struct{ track, query, want string }{
		{"0.srt", original, "application/x-subrip"},
		{"0.srt", "", "text/vtt"},
		{"0.vtt", "", "text/vtt"},
		// Embedded text streams as WebVTT whatever the extension.
		{"1.srt", original, "text/vtt"},
	} {
		head := request(http.MethodHead, tc.track, tc.query)
		if head.Code != http.StatusOK || !strings.HasPrefix(head.Header().Get("Content-Type"), tc.want) {
			t.Errorf("HEAD %s%s = %d %q, want %s", tc.track, tc.query, head.Code, head.Header().Get("Content-Type"), tc.want)
		}
	}
}
