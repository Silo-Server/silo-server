package playback

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// Copied segments are as long as the source's keyframes make them, so the
// throttle must measure the lead from their durations, not from the requested
// segment length.
func TestTranscodeThrottlerCountsCopiedSegmentDurations(t *testing.T) {
	const threshold = 300
	tests := []struct {
		name      string
		durations []float64
		// want is the commands sent while the client has segment 0, then 1,
		// then 4: a held FFmpeg waits for the lead to fall a tenth short.
		want string
	}{
		{name: "long segments pause at the threshold", durations: slices.Repeat([]float64{10}, 31), want: "pu"},
		{name: "short segments run on to it", durations: slices.Repeat([]float64{1}, 201), want: ""},
		// A timestamp gap in the source, not media the client can play.
		{name: "one huge duration is not a full buffer", durations: []float64{2, 2, 90000, 2}, want: ""},
	}
	for _, tt := range tests {
		for _, planned := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/planned=%t", tt.name, planned), func(t *testing.T) {
				session := copySessionWithOutput(t, tt.durations, planned)
				writer := &recordingWriteCloser{}
				throttler := NewTranscodeThrottler(session, writer, threshold, 2)

				throttler.CheckOnce()
				session.lastRequestedSegment = 1
				throttler.CheckOnce()
				if held := tt.want[:min(len(tt.want), 1)]; writer.writes != held {
					t.Fatalf("commands after one segment = %q, want %q", writer.writes, held)
				}
				session.lastRequestedSegment = 4
				throttler.CheckOnce()
				if writer.writes != tt.want {
					t.Fatalf("commands = %q, want %q", writer.writes, tt.want)
				}
			})
		}
	}
}

// A GPU encode covers minutes of media in five seconds and a copy far more, so
// the throttle has to look much sooner than that. A held FFmpeg is checked
// less often, but still soon after the lead has closed.
func TestTranscodeThrottlerHoldsFFmpegWithinASecond(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		session := copySessionWithOutput(t, slices.Repeat([]float64{10}, 31), true)
		writer := &recordingWriteCloser{}
		throttler := NewTranscodeThrottler(session, writer, 300, 2)
		throttler.Start()
		defer throttler.Stop()
		commandsAfter := func(d time.Duration) string {
			time.Sleep(d) //nolint:forbidigo // synctest advances its fake clock; nothing waits in real time.
			synctest.Wait()
			return writer.writes
		}
		if got := commandsAfter(time.Second); got != "p" {
			t.Fatalf("commands a second after reaching the threshold = %q, want %q", got, "p")
		}
		session.mu.Lock()
		session.lastRequestedSegment = 4
		session.mu.Unlock()
		if got := commandsAfter(pausedCheckInterval); got != "pu" {
			t.Fatalf("commands once the lead closed = %q, want %q", got, "pu")
		}
	})
}

// A copy rebuilt after its node was lost starts over from its first segment
// while the player asks for one further on, which can't be placed in the source
// until FFmpeg lists it. FFmpeg must run on to it, but only while the player
// keeps asking.
func TestTranscodeThrottlerRunsRebuiltCopyOnToRequestedSegment(t *testing.T) {
	session := copySessionWithOutput(t, slices.Repeat([]float64{10}, 31), false)
	writer := &recordingWriteCloser{}
	throttler := NewTranscodeThrottler(session, writer, 60, 2)
	throttler.CheckOnce()

	// The player fetches in parallel, and its requests arrive out of order.
	for _, segNum := range []int{45, 40} {
		_, err := OpenSegmentWithRecovery(t.Context(), session, segmentFilename(segNum, session.opts), SegmentRecoveryOptions{
			Restart: func(ctx context.Context, segNum int, _ time.Time) (SegmentRecoveryTarget, bool, error) {
				return session.ResolveSegmentRecoveryTarget(ctx, segNum)
			},
		})
		if !errors.Is(err, ErrSegmentNotFound) {
			t.Fatalf("open segment %d: %v, want ErrSegmentNotFound", segNum, err)
		}
	}
	throttler.CheckOnce()
	if writer.writes != "pu" {
		t.Fatalf("commands after the requests = %q, want %q", writer.writes, "pu")
	}
	if awaited := session.awaitedCopySegment(time.Now()); awaited != 45 {
		t.Fatalf("awaited segment = %d, want 45", awaited)
	}

	session.unplacedSegmentAt = time.Now().Add(-unplacedSegmentHold)
	throttler.CheckOnce()
	if writer.writes != "pup" {
		t.Fatalf("commands once the player stopped asking = %q, want %q", writer.writes, "pup")
	}
}

// A request that joins a restart another request started waits for the new run
// without moving the player's position, so the throttle must see the wait.
func TestTranscodeThrottlerRunsPlannedCopyOnToWaitingRequest(t *testing.T) {
	session := copySessionWithOutput(t, slices.Repeat([]float64{10}, 40), true)
	clear(session.copyGroups.assembled[31:])
	writer := &recordingWriteCloser{}
	throttler := NewTranscodeThrottler(session, writer, 300, 2)

	stopAwaiting := session.awaitSegment(35)
	throttler.CheckOnce()
	if writer.writes != "" {
		t.Fatalf("commands while a request waits = %q, want none", writer.writes)
	}
	stopAwaiting()
	throttler.CheckOnce()
	if writer.writes != "p" {
		t.Fatalf("commands once it ended = %q, want %q", writer.writes, "p")
	}
}

// copySessionWithOutput is a running copy session whose FFmpeg has produced a
// segment of each duration, from a keyframe plan or as its own playlist.
func copySessionWithOutput(t *testing.T, durations []float64, planned bool) *TranscodeSession {
	t.Helper()
	dir := t.TempDir()
	now := time.Now()
	session := &TranscodeSession{outputDir: dir, running: true, opts: plannedOpts(), generationStartedAt: now.Add(-time.Minute)}
	if planned {
		session.copyPlan = &copySegmentPlan{durations: durations}
		session.copyGroups = newCopyGroupAssembler(dir, session.copyPlan)
		session.copyGroups.startRun(0, "audio", 0)
		session.copyGroups.run.lastProducedAt = now
		for n := range durations {
			session.copyGroups.assembled[n] = true
		}
		return session
	}
	var playlist strings.Builder
	playlist.WriteString("#EXTM3U\n#EXT-X-MEDIA-SEQUENCE:0\n")
	for n, d := range durations {
		fmt.Fprintf(&playlist, "#EXTINF:%.6f,\n%s\n", d, segmentFilename(n, session.opts))
	}
	if err := os.WriteFile(filepath.Join(dir, "stream.m3u8"), []byte(playlist.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	writeSegmentFile(t, dir, segmentFilename(len(durations)-1, session.opts), []byte("x"), now)
	return session
}
