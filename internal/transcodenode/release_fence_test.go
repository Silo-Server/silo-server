package transcodenode

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/Silo-Server/silo-server/internal/nodesessions"
	"github.com/Silo-Server/silo-server/internal/playback"
)

func releaseRequest(id, startID string) *http.Request {
	target := "/transcode/" + id + "?fence=0"
	if startID != "" {
		target += "&start_id=" + startID
	}
	return withNodeRouteParams(httptest.NewRequest(http.MethodDelete, target, nil), map[string]string{"session_id": id})
}

// A move's rollback releases the start it sent. When another API server's
// start for the same transport has replaced that job on this node, the late
// release must leave the newer job running.
func TestHandleStop_ReleaseForAnotherStartLeavesNewerJob(t *testing.T) {
	const transportID = "sess-moved-twice"
	s := newTestServer(t)
	s.tracker = nodesessions.NewLocalTracker()
	ffmpegPath := filepath.Join(t.TempDir(), "looping-ffmpeg.sh")
	if err := os.WriteFile(ffmpegPath, []byte("#!/bin/sh\nwhile :; do sleep 0.1; done\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	s.watcher.Config().Playback.FFmpegPath = ffmpegPath

	rec := postStartRequest(t, s, map[string]any{
		"session_id": transportID, "start_id": "start-newer", "input_path": "/media/movie.mkv",
		"source_grant": "/media/movie.mkv", "target_codec_video": "h264", "target_codec_audio": "aac", "segment_duration": 2,
	})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("start status = %d, want 202 (body %s)", rec.Code, rec.Body.String())
	}
	live := func() *playback.TranscodeSession {
		s.mu.RLock()
		defer s.mu.RUnlock()
		return s.sessions[transportID]
	}
	newer := live()
	if newer == nil {
		t.Fatal("start did not register the session")
	}
	t.Cleanup(func() { _ = newer.CloseProcess() })

	late := httptest.NewRecorder()
	s.handleStop(late, releaseRequest(transportID, "start-older"))
	if late.Code != http.StatusNotFound {
		t.Fatalf("late release status = %d, want 404", late.Code)
	}
	if live() != newer {
		t.Fatal("a release for an older start ended the newer job")
	}

	own := httptest.NewRecorder()
	s.handleStop(own, releaseRequest(transportID, "start-newer"))
	if own.Code != http.StatusNoContent {
		t.Fatalf("release of the job's own start status = %d, want 204", own.Code)
	}
	if live() != nil {
		t.Fatal("a release for the job's own start left it running")
	}
}
