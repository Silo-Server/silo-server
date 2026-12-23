package playback

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// fakeFFmpegScript writes a shell script that runs until killed, standing in
// for a long-lived ffmpeg process.
func fakeFFmpegScript(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "ffmpeg")
	script := "#!/bin/sh\nwhile :; do sleep 0.1; done\n"
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

const (
	qsvPairDevA       = "/dev/dri/renderD888"
	qsvPairDevB       = "/dev/dri/renderD889"
	qsvPairConfigured = qsvPairDevA + "," + qsvPairDevB
)

// startQSVPairTranscode clears the device load, makes both render devices
// present, and starts a QSV transcode balanced across them.
func startQSVPairTranscode(t *testing.T, sessionID, ffmpegPath, avoidDevice string) (*TranscodeSession, error) {
	t.Helper()
	resetDeviceLoad(t)
	fakeOpenableDevices(t, qsvPairDevA, qsvPairDevB)
	return StartTranscode(context.Background(), TranscodeOpts{
		InputPath: "/nonexistent/input.mkv", OutputDir: t.TempDir(), SessionID: sessionID,
		TargetCodecVideo: "h264", TargetCodecAudio: "aac", SegmentDuration: 2,
		FFmpegPath: ffmpegPath, HWAccel: "qsv", HWDevice: qsvPairConfigured, AvoidHWDevice: avoidDevice,
	})
}

func TestStartTranscodeReleasesReservationOnSpawnFailure(t *testing.T) {
	_, err := startQSVPairTranscode(t, "hwdevice-spawn-fail", filepath.Join(t.TempDir(), "missing-ffmpeg"), "")
	if err == nil {
		t.Fatal("StartTranscode succeeded with a missing ffmpeg binary")
	}
	if got := hwDeviceActiveCount(qsvPairDevA); got != 0 {
		t.Fatalf("active count after failed spawn = %d, want 0", got)
	}
}

// readFFmpegInvocation returns the newline-separated arguments of the fake
// FFmpeg's n-th invocation, waiting for the process to record them.
func readFFmpegInvocation(t *testing.T, logDir string, n int) string {
	t.Helper()
	path := filepath.Join(logDir, fmt.Sprintf("args-%d", n))
	deadline := time.Now().Add(5 * time.Second)
	for {
		data, err := os.ReadFile(path)
		if err == nil {
			return "\n" + string(data)
		}
		if time.Now().After(deadline) {
			t.Fatalf("fake FFmpeg invocation %d was never recorded: %v", n, err)
		}
		time.Sleep(time.Millisecond) //nolint:forbidigo // Polls observable state: the fake FFmpeg records its arguments from its own process.
	}
}
