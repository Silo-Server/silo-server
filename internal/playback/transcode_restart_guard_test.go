package playback

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/tonemap"
)

// trueBinaryPath resolves `true`, which starts and exits cleanly and stands
// in for ffmpeg. It lives in /bin on Linux but /usr/bin on macOS.
func trueBinaryPath(t *testing.T) string {
	t.Helper()
	truePath, err := exec.LookPath("true")
	if err != nil {
		t.Skipf("`true` not found in PATH: %v", err)
	}
	return truePath
}

// restartRetentionSession writes the given segments into a fresh output dir
// (stamped with modTime unless it is zero) and returns an h264 session with a
// 20s retention window whose player has requested segment 70.
func restartRetentionSession(t *testing.T, segments []int, modTime time.Time, lastCompleted, pruneFloor int) (*TranscodeSession, string) {
	t.Helper()
	truePath := trueBinaryPath(t)
	dir := t.TempDir()
	for _, segment := range segments {
		name := filepath.Join(dir, segmentFilename(segment, TranscodeOpts{}))
		if err := os.WriteFile(name, []byte("segment"), 0o600); err != nil {
			t.Fatal(err)
		}
		if !modTime.IsZero() {
			if err := os.Chtimes(name, modTime, modTime); err != nil {
				t.Fatal(err)
			}
		}
	}
	return &TranscodeSession{
		outputDir:            dir,
		lastRequestedSegment: 70,
		lastCompletedSegment: lastCompleted,
		lastPruneFloor:       pruneFloor,
		opts: TranscodeOpts{
			OutputDir:               dir,
			TargetCodecVideo:        "h264",
			SegmentDuration:         4,
			SegmentRetentionSeconds: 20,
			StartSegmentNumber:      0,
			FFmpegPath:              truePath,
		},
	}, dir
}

func TestForwardRestartPreservesConfiguredBackBuffer(t *testing.T) {
	session, dir := restartRetentionSession(t, []int{3, 40, 64, 65, 69, 70, 100}, time.Now().Add(-time.Minute), 70, -1)

	if err := session.Restart(context.Background(), 400, 100); err != nil {
		t.Fatalf("Restart: %v", err)
	}
	// Restart itself has no downstream-completion proof for the replacement
	// generation, so it must not unlink even old files synchronously.
	for _, segment := range []int{3, 40, 64, 65, 69, 70, 100} {
		path := filepath.Join(dir, segmentFilename(segment, TranscodeOpts{}))
		if _, err := os.Stat(path); err != nil {
			t.Errorf("segment %d was removed during restart: %v", segment, err)
		}
	}

	// Once the replacement generation has produced a complete back buffer,
	// the preserved range must become eligible again rather than leaking one
	// full window after every forward seek.
	session.ReportSegmentDownloaded(105)
	waitForPrunerFileMissing(t, filepath.Join(dir, segmentFilename(70, TranscodeOpts{})))
	for _, segment := range []int{3, 40, 64, 65, 69, 70} {
		path := filepath.Join(dir, segmentFilename(segment, TranscodeOpts{}))
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("expired pre-restart segment %d survived completed-download pruning: %v", segment, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, segmentFilename(100, TranscodeOpts{}))); err != nil {
		t.Fatalf("replacement startup segment was removed: %v", err)
	}
}

// TestRestartWaiterReceivesInFlightOutcome covers the single-flight outcome:
// a caller arriving while a restart is in progress must not perform its own
// restart, and it must receive the in-flight restart's result instead of
// assuming success. The first caller here fails validation; the waiter must
// surface that failure rather than returning nil.
func TestRestartWaiterReceivesInFlightOutcome(t *testing.T) {
	session := &TranscodeSession{
		outputDir:  t.TempDir(),
		restarting: &restartFlight{done: make(chan struct{})},
		opts: TranscodeOpts{
			TargetCodecVideo:   "h264",
			SegmentDuration:    2,
			StartSegmentNumber: 0,
			// Nonexistent binary: if the waiter were to start its own restart
			// instead of joining the flight, exec fails and the call returns an
			// error, failing the assertions below.
			FFmpegPath: "/nonexistent/ffmpeg-single-flight-test",
		},
	}
	flight := session.restarting

	// The in-flight leader completes its restart with a validation failure.
	go func() {
		session.mu.Lock()
		flight.err = tonemap.ErrSourceRevisionChanged
		session.mu.Unlock()
		close(flight.done)
	}()

	err := session.Restart(context.Background(), 20, 10)
	if !errors.Is(err, tonemap.ErrSourceRevisionChanged) {
		t.Fatalf("Restart during in-flight restart = %v, want the in-flight validation outcome", err)
	}

	session.mu.Lock()
	restartCount := session.restartCount
	session.mu.Unlock()
	if restartCount != 0 {
		t.Errorf("restartCount = %d, want 0 (waiter must not perform a restart)", restartCount)
	}
}
