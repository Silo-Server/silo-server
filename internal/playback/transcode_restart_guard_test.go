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

func TestNonForwardRestartKeepsPreservedRangePrunable(t *testing.T) {
	session, dir := restartRetentionSession(t, []int{3, 40, 64, 65, 70}, time.Now().Add(-time.Minute), 70, 40)

	// A restart position can trail the player's completed-download high-water
	// mark.
	if err := session.Restart(context.Background(), 260, 65); err != nil {
		t.Fatalf("Restart: %v", err)
	}
	session.mu.Lock()
	pruneFloor := session.lastPruneFloor
	pruneBeforeStart := session.pruneBeforeStart
	session.mu.Unlock()
	if pruneFloor != 40 || !pruneBeforeStart {
		t.Fatalf("restart prune state = floor %d, pre-start %t; want floor 40, pre-start true", pruneFloor, pruneBeforeStart)
	}

	session.ReportSegmentDownloaded(70)
	waitForPrunerFileMissing(t, filepath.Join(dir, segmentFilename(64, TranscodeOpts{})))
	for _, segment := range []int{3, 40, 64} {
		path := filepath.Join(dir, segmentFilename(segment, TranscodeOpts{}))
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("expired pre-restart segment %d survived completed-download pruning: %v", segment, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, segmentFilename(65, TranscodeOpts{}))); err != nil {
		t.Fatalf("replacement startup segment was removed: %v", err)
	}
}

// A Jellyfin audio switch changes the session's options, then restarts FFmpeg
// in the same directory. No segment of the old track may stay on disk, on
// either side of the restart point, nor may one a failed switch left behind
// survive its rollback. A seek on the new track keeps that track's segments.
func TestAudioSwitchRestartRemovesTheOldTracksSegments(t *testing.T) {
	session, dir := restartRetentionSession(t, nil, time.Time{}, -1, -1)
	ffmpeg := session.opts.FFmpegPath
	files := []string{"stream.m3u8", segmentFilename(3, session.opts), segmentFilename(65, session.opts), segmentFilename(90, session.opts)}
	write := func() {
		t.Helper()
		for _, name := range files {
			if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	check := func(step string, wantKept bool) {
		t.Helper()
		for _, name := range files {
			if _, err := os.Stat(filepath.Join(dir, name)); (err == nil) != wantKept {
				t.Errorf("%s: %s on disk = %v, want %v", step, name, err == nil, wantKept)
			}
		}
	}
	restart := func(step string) {
		t.Helper()
		if err := session.Restart(context.Background(), 260, 65); err != nil {
			t.Fatalf("%s: %v", step, err)
		}
	}

	restart("first run")
	write()
	restart("seek")
	check("seek", true)

	session.SetAudioTrackIndex(1)
	restart("switch")
	check("switch", false)

	write()
	restart("seek after the switch")
	check("seek after the switch", true)

	setFFmpeg := func(path string) {
		session.mu.Lock()
		defer session.mu.Unlock()
		session.opts.FFmpegPath = path
	}
	session.SetAudioTrackIndex(2)
	setFFmpeg(filepath.Join(dir, "missing-ffmpeg"))
	if err := session.Restart(context.Background(), 260, 65); err == nil {
		t.Fatal("switch with a missing FFmpeg succeeded")
	}
	write()
	session.SetAudioTrackIndex(1)
	setFFmpeg(ffmpeg)
	restart("rollback")
	check("rollback", false)
}

// A segment recovery can be restarting FFmpeg when an audio switch sets its
// options. The switch restarts FFmpeg next, with the options the session holds
// then, so the recovery must not put the old track's back. Until the switch
// restarts FFmpeg, the old track's segments must not be served as the new one's.
func TestRestartKeepsAnAudioSwitchMadeWhileItRuns(t *testing.T) {
	session, _ := restartRetentionSession(t, []int{65}, time.Time{}, -1, -1)
	segment := segmentFilename(65, session.opts)
	done := make(chan struct{})
	session.done = done
	// The restart cancels the old FFmpeg after it has read the options.
	session.cancel = func() {
		session.SetAudioTrackIndex(1)
		session.SetRequireAudioTrack(true)
		session.SetSourceAudioChannels(6)
		close(done)
	}
	if err := session.Restart(context.Background(), 260, 65); err != nil {
		t.Fatalf("Restart: %v", err)
	}
	if opts := session.Opts(); opts.AudioTrackIndex != 1 || !opts.RequireAudioTrack || opts.SourceAudioChannels != 6 {
		t.Fatalf("audio track %d, required %t, %d channels; want the switch's 1, true, 6",
			opts.AudioTrackIndex, opts.RequireAudioTrack, opts.SourceAudioChannels)
	}
	if lease, err := session.OpenSegment(segment); !errors.Is(err, ErrSegmentNotFound) {
		if lease != nil {
			_ = lease.Close()
		}
		t.Fatalf("OpenSegment before the switch restarts = %v, want ErrSegmentNotFound", err)
	}
}

const strandedSegment = "seg_00060.ts"

// startStrandedSession returns a session whose FFmpeg runs from segment 65 with
// strandedSegment on disk. FFmpeg writes the segment it starts at once the
// produce file exists.
func startStrandedSession(t *testing.T) (session *TranscodeSession, dir, produce string) {
	t.Helper()
	session, dir = restartRetentionSession(t, nil, time.Time{}, -1, -1)
	t.Cleanup(func() { _ = session.Close() })
	ffmpeg := filepath.Join(t.TempDir(), "ffmpeg")
	produce = ffmpeg + ".produce"
	script := `#!/bin/sh
for arg; do
	[ "$prev" = -start_number ] && start=$arg
	prev=$arg
done
[ -e "$0.produce" ] && printf x > "$(dirname "$prev")/$(printf 'seg_%05d.ts' "$start")"
exec sleep 60
`
	if err := os.WriteFile(ffmpeg, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	session.opts.FFmpegPath = ffmpeg
	if err := session.Restart(t.Context(), 260, 65); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, strandedSegment), []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	return session, dir, produce
}

func allowOutput(t *testing.T, produce string) {
	t.Helper()
	if err := os.WriteFile(produce, nil, 0o600); err != nil {
		t.Fatal(err)
	}
}

// requestStranded asks for the segment. The first channel reports each restart
// it made, the second its result.
func requestStranded(t *testing.T, session *TranscodeSession) (<-chan struct{}, <-chan error) {
	t.Helper()
	restarted := make(chan struct{}, 4)
	result := make(chan error, 1)
	go func() {
		lease, err := OpenSegmentWithRecovery(t.Context(), session, strandedSegment, SegmentRecoveryOptions{
			Restart: func(ctx context.Context, segNum int, seen time.Time) (SegmentRecoveryTarget, bool, error) {
				target, ok, err := session.RestartSegmentSince(ctx, segNum, seen)
				restarted <- struct{}{}
				return target, ok, err
			},
		})
		if lease != nil {
			_ = lease.Close()
		}
		result <- err
	}()
	return restarted, result
}

func requireServed(t *testing.T, result <-chan error) {
	t.Helper()
	select {
	case err := <-result:
		if err != nil {
			t.Fatalf("request = %v, want the segment", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the request is still stalled after 10 seconds")
	}
}

// An audio switch removes every old segment and starts FFmpeg at the player's
// position. A request for a segment before it that the switch overtook must
// restart FFmpeg there: the switch's run never writes the segment, so waiting
// ends in a 404 after 12 or 30 seconds. So must a request for a segment that
// OpenSegment refuses because a switch and its rollback both failed.
func TestAudioSwitchDoesNotStrandARequest(t *testing.T) {
	t.Run("request during the switch", func(t *testing.T) {
		session, _, produce := startStrandedSession(t)
		allowOutput(t, produce)
		session.SetAudioTrackIndex(1)
		var result <-chan error
		session.mu.Lock()
		cancel := session.cancel
		session.cancel = func() {
			// The request records its segment here once it has decided to wait
			// for this restart.
			session.mu.Lock()
			session.requestFrontier = -1
			session.mu.Unlock()
			_, result = requestStranded(t, session)
			if !waitUntilCondition(t, 10*time.Second, func() bool {
				session.mu.Lock()
				defer session.mu.Unlock()
				return session.requestFrontier == 60
			}) {
				t.Error("the request did not wait for the switch")
			}
			cancel()
		}
		session.mu.Unlock()
		if err := session.Restart(t.Context(), 260, 65); err != nil {
			t.Fatal(err)
		}
		requireServed(t, result)
	})

	t.Run("request ahead of the switch", func(t *testing.T) {
		session, _, produce := startStrandedSession(t)
		session.SetAudioTrackIndex(1)
		restarted, result := requestStranded(t, session)
		<-restarted
		allowOutput(t, produce)
		if err := session.Restart(t.Context(), 260, 65); err != nil {
			t.Fatal(err)
		}
		requireServed(t, result)
	})

	t.Run("switch and rollback failed", func(t *testing.T) {
		session, dir, produce := startStrandedSession(t)
		// A recovery starts the new track, then the switch and its rollback
		// fail before they stop it.
		session.SetAudioTrackIndex(1)
		if err := session.Restart(t.Context(), 260, 65); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, strandedSegment), []byte("new"), 0o600); err != nil {
			t.Fatal(err)
		}
		session.SetAudioTrackIndex(0)
		allowOutput(t, produce)
		_, result := requestStranded(t, session)
		requireServed(t, result)
	})
}

func TestForwardRestartWithoutCompletedDownloadPreservesFreshFiles(t *testing.T) {
	session, dir := restartRetentionSession(t, []int{3, 40, 70}, time.Time{}, -1, -1)

	if err := session.Restart(context.Background(), 400, 100); err != nil {
		t.Fatalf("Restart: %v", err)
	}
	time.Sleep(20 * time.Millisecond)
	for _, segment := range []int{3, 40, 70} {
		if _, err := os.Stat(filepath.Join(dir, segmentFilename(segment, TranscodeOpts{}))); err != nil {
			t.Errorf("fresh segment %d was removed without a completed download: %v", segment, err)
		}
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
