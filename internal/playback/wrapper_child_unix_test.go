//go:build unix

package playback

import (
	"context"
	"testing"

	"github.com/Silo-Server/silo-server/internal/procgroup/procgrouptest"
)

// Stopping a stream ends the real ffmpeg under a wrapper script too, not only
// the wrapper, so a stopped transcode does not keep encoding.
func TestTranscodeCloseKillsTheWrappersChild(t *testing.T) {
	t.Parallel()
	wrapper := procgrouptest.WriteWrapper(t, "ffmpeg")
	s, err := StartTranscode(context.Background(), TranscodeOpts{
		InputPath:        "/media/movie.mkv",
		OutputDir:        t.TempDir(),
		SessionID:        "wrapper-child",
		TargetCodecVideo: "h264",
		TargetCodecAudio: "aac",
		SegmentDuration:  2,
		FFmpegPath:       wrapper.Path,
	})
	if err != nil {
		t.Fatalf("StartTranscode: %v", err)
	}
	pid := wrapper.ChildPID(t)
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	procgrouptest.RequireExited(t, pid)
}
